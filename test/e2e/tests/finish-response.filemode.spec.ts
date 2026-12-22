import { test, expect, type APIRequestContext } from '@playwright/test';
import { addComment, clearAllComments, loadPage } from './helpers';

async function firstFilePath(request: APIRequestContext): Promise<string> {
  const session = await (await request.get('/api/session')).json();
  const files = session.files as Array<{ path: string; status: string }>;
  return (files.find(f => f.status !== 'deleted') || files[0]).path;
}

async function responseCount(request: APIRequestContext): Promise<number> {
  return (await (await request.get('/api/responses')).json()).length;
}

test.describe('Finish review — split control and dialog', () => {
  test.beforeEach(async ({ request }) => {
    await clearAllComments(request);
  });

  test('caret opens the dialog on Approve with no open comments; Escape closes and refocuses the caret', async ({ page }) => {
    await loadPage(page);
    const toggle = page.locator('#responseToggle');
    const dialog = page.locator('#responseDialog');
    await expect(toggle).toHaveAttribute('aria-label', 'Choose a verdict');

    await toggle.focus();
    await page.keyboard.press('Enter');
    await expect(dialog).toBeVisible();
    await expect(toggle).toHaveAttribute('aria-expanded', 'true');
    const approve = dialog.getByRole('radio', { name: /^Approve/ });
    await expect(approve).toBeChecked();
    await expect(approve).toBeFocused();
    await expect(dialog.locator('.crit-response-state-label')).toHaveText(['Approve', 'Request changes', 'Comment']);
    await expect(dialog.locator('.crit-response-submit')).toContainText('Finish review');

    await page.keyboard.press('Escape');
    await expect(dialog).toBeHidden();
    await expect(toggle).toHaveAttribute('aria-expanded', 'false');
    await expect(toggle).toBeFocused();
  });

  test('A/R/C keys pick a verdict; the pick and summary survive a close', async ({ page }) => {
    await loadPage(page);
    const dialog = page.locator('#responseDialog');
    await page.locator('#responseToggle').click();

    await page.keyboard.press('r');
    await expect(dialog.getByRole('radio', { name: /^Request changes/ })).toBeChecked();
    await expect(dialog.getByRole('radio', { name: /^Request changes/ })).toBeFocused();
    await page.keyboard.press('c');
    await expect(dialog.getByRole('radio', { name: /^Comment/ })).toBeChecked();

    // Letters typed in the summary stay text.
    await page.locator('#responseSummary').fill('');
    await page.locator('#responseSummary').press('a');
    await expect(page.locator('#responseSummary')).toHaveValue('a');
    await expect(dialog.getByRole('radio', { name: /^Comment/ })).toBeChecked();

    await dialog.locator('[data-response-close]').click();
    await expect(dialog).toBeHidden();
    await page.locator('#responseToggle').click();
    await expect(dialog.getByRole('radio', { name: /^Comment/ })).toBeChecked();
    await expect(page.locator('#responseSummary')).toHaveValue('a');
  });

  test('Comment with nothing to send shows the error instead of finishing', async ({ page }) => {
    await loadPage(page);
    let finishes = 0;
    page.on('request', (r) => {
      if (new URL(r.url()).pathname === '/api/finish' && r.method() === 'POST') finishes++;
    });
    const dialog = page.locator('#responseDialog');
    const summary = page.locator('#responseSummary');
    const error = page.locator('#responseError');

    await page.locator('#responseToggle').click();
    await page.keyboard.press('c');
    await page.keyboard.press('Enter');
    await expect(error).toBeVisible();
    await expect(error).toHaveText('Nothing to send yet. Write a summary or add comments first.');
    await expect(summary).toHaveAttribute('aria-invalid', 'true');
    await expect(summary).toHaveAttribute('aria-describedby', 'responseError');
    await expect(summary).toBeFocused();
    await expect(dialog).toBeVisible();

    await summary.press('x');
    await expect(error).toBeHidden();
    await expect(summary).not.toHaveAttribute('aria-invalid');
    expect(finishes).toBe(0);
  });

  test('Request changes with a summary sends the state and lists the response', async ({ page, request }) => {
    await addComment(request, await firstFilePath(request), 1, 'Needs a test');
    const before = await responseCount(request);
    await loadPage(page);
    const finishBtn = page.locator('#finishBtn');
    await expect(finishBtn).toHaveAttribute('title', 'Finish as Comment');
    await expect(finishBtn.locator('.crit-response-counter')).toHaveText('1');

    await page.locator('#responseToggle').click();
    const dialog = page.locator('#responseDialog');
    await expect(dialog.getByRole('radio', { name: /^Comment/ })).toBeChecked();
    await page.locator('#responseSummary').fill('Add tests first');
    await dialog.locator('.crit-response-state--changes_requested').click();
    await expect(dialog.getByRole('radio', { name: /^Request changes/ })).toBeChecked();

    const finish = page.waitForRequest(r => r.url().endsWith('/api/finish') && r.method() === 'POST');
    await page.locator('#responseSubmit').click();
    expect((await finish).postDataJSON()).toEqual({ state: 'changes_requested', body: 'Add tests first' });

    await expect(page.locator('#waitingOverlay')).toHaveClass(/active/);
    await expect(page.locator('#waitingHeading')).toHaveText('Changes requested');
    await expect(page.locator('#waitingPrompt')).toContainText('Reviewer summary: Add tests first');
    await expect(finishBtn).toContainText('Waiting for agent');
    await expect(finishBtn).toHaveAttribute('aria-disabled', 'true');
    expect(await responseCount(request)).toBe(before + 1);

    await page.locator('#backToEditing').click();
    await page.keyboard.press('Shift+C');
    const history = page.locator('#responseHistory');
    await expect(history).toBeVisible();
    const latest = history.locator('.crit-response-item').first();
    await expect(latest).toHaveClass(/crit-response-item--changes_requested/);
    await expect(latest.locator('.crit-response-verb--changes_requested')).toHaveText('requested changes');
    await expect(latest.locator('.crit-response-round')).toHaveText(/^round \d+$/);
    await expect(latest.locator('.crit-response-body')).toHaveText('Add tests first');

    // A finished draft starts over: summary cleared, default verdict again.
    await page.locator('#responseToggle').click();
    await expect(page.locator('#responseSummary')).toHaveValue('');
    await expect(dialog.getByRole('radio', { name: /^Comment/ })).toBeChecked();
  });

  test('a failed finish shows its error in the dialog, keeps the draft and can be sent again', async ({ page, request }) => {
    await addComment(request, await firstFilePath(request), 1, 'Check this');
    await loadPage(page);
    const finishBtn = page.locator('#finishBtn');
    const toggle = page.locator('#responseToggle');
    const dialog = page.locator('#responseDialog');
    const summary = page.locator('#responseSummary');
    const error = page.locator('#responseError');

    // Hold the first finish so the pending state can be seen, then fail it.
    let release!: () => void;
    const held = new Promise<void>((r) => { release = r; });
    await page.route('**/api/finish', async (route) => {
      await held;
      await route.fulfill({ status: 500, contentType: 'text/plain', body: 'writing review file: disk full\n' });
    }, { times: 1 });

    await toggle.click();
    await page.keyboard.press('r');
    await summary.fill('Keep me');
    await page.locator('#responseSubmit').click();
    await expect(finishBtn).toHaveAttribute('aria-busy', 'true');
    // A re-render during the send (what a panel refresh does) keeps the lock.
    await page.evaluate(() => {
      const w = window as unknown as { crit: { response: { setFinishButton(el: Element | null, o: object): void } } };
      w.crit.response.setFinishButton(document.getElementById('finishBtn'), { pending: 1 });
    });
    await expect(finishBtn).toBeDisabled();
    await expect(toggle).toBeDisabled();
    release();

    await expect(dialog).toBeVisible();
    await expect(error).toHaveText('writing review file: disk full');
    await expect(summary).toHaveAttribute('aria-invalid', 'true');
    await expect(summary).toHaveValue('Keep me');
    await expect(dialog.getByRole('radio', { name: /^Request changes/ })).toBeChecked();
    await expect(finishBtn).not.toHaveAttribute('aria-busy');
    await expect(finishBtn).toBeEnabled();
    await expect(toggle).toBeEnabled();
    await expect(page.locator('#waitingOverlay')).not.toHaveClass(/active/);

    const finish = page.waitForRequest(r => r.url().endsWith('/api/finish') && r.method() === 'POST');
    await page.locator('#responseSubmit').click();
    expect((await finish).postDataJSON()).toEqual({ state: 'changes_requested', body: 'Keep me' });
    await expect(page.locator('#waitingOverlay')).toHaveClass(/active/);
    await expect(finishBtn).toContainText('Waiting for agent');
  });

  test('page shortcuts do not run under the dialog; Shift+letter picks no verdict', async ({ page, request }) => {
    await request.post('/api/file/comments?path=plan.md', {
      data: { start_line: 1, end_line: 1, body: 'Keep me' },
    });
    await loadPage(page);
    await page.keyboard.press('j');
    await expect(page.locator('.line-block.kb-nav.focused')).toHaveCount(1);

    await page.locator('#responseToggle').click();
    const dialog = page.locator('#responseDialog');
    await expect(dialog.getByRole('radio', { name: /^Comment/ })).toBeChecked();
    await dialog.locator('[data-response-close]').focus();
    await page.keyboard.press('d');
    await page.keyboard.press('e');
    await page.keyboard.press('Shift+A');
    await expect(dialog.getByRole('radio', { name: /^Comment/ })).toBeChecked();
    await page.keyboard.press('Escape');
    await expect(dialog).toBeHidden();

    await expect(page.locator('.comment-form')).toHaveCount(0);
    const comments = await (await request.get('/api/file/comments?path=plan.md')).json();
    expect(comments).toHaveLength(1);
  });

  test('Approve with an open comment via the A key and Cmd/Ctrl+Enter', async ({ page, request }) => {
    await addComment(request, await firstFilePath(request), 1, 'Rename this');
    await loadPage(page);

    await page.locator('#responseToggle').click();
    await page.keyboard.press('a');
    await expect(page.locator('#responseDialog').getByRole('radio', { name: /^Approve/ })).toBeChecked();
    await page.locator('#responseSummary').press('ControlOrMeta+Enter');

    await expect(page.locator('#waitingDialog')).toHaveClass(/approved/, { timeout: 10_000 });
    await expect(page.locator('#waitingHeading')).toHaveText('Approved');
    await expect(page.locator('#waitingPrompt')).toContainText('Approved with comments');
    await expect(page.locator('#waitingPrompt')).toContainText('Rename this');
  });
});
