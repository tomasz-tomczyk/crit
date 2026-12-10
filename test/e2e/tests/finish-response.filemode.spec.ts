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

test.describe('Finish dialog — response states', () => {
  test.beforeEach(async ({ request }) => {
    await clearAllComments(request);
  });

  test('opens from the keyboard, preselects Approve with no open comments, and Escape closes it', async ({ page }) => {
    await loadPage(page);
    const toggle = page.locator('#responseToggle');
    const dialog = page.locator('#responseDialog');

    await toggle.focus();
    await page.keyboard.press('Enter');
    await expect(dialog).toBeVisible();
    await expect(toggle).toHaveAttribute('aria-expanded', 'true');
    await expect(page.locator('#responseSummary')).toBeFocused();
    await expect(dialog.getByRole('radio', { name: /^Approve/ })).toBeChecked();

    await page.keyboard.press('Escape');
    await expect(dialog).toBeHidden();
    await expect(toggle).toHaveAttribute('aria-expanded', 'false');
  });

  test('Request changes with a summary sends the state and lists the response', async ({ page, request }) => {
    await addComment(request, await firstFilePath(request), 1, 'Needs a test');
    const before = await responseCount(request);
    await loadPage(page);

    await page.locator('#responseToggle').click();
    const dialog = page.locator('#responseDialog');
    await expect(dialog.getByRole('radio', { name: /^Comment/ })).toBeChecked();
    await page.locator('#responseSummary').fill('Add tests first');
    await dialog.getByRole('radio', { name: /^Request changes/ }).check();

    const finish = page.waitForRequest(r => r.url().endsWith('/api/finish') && r.method() === 'POST');
    await page.locator('#responseSubmit').click();
    expect((await finish).postDataJSON()).toEqual({ state: 'changes_requested', body: 'Add tests first' });

    await expect(page.locator('#waitingOverlay')).toHaveClass(/active/);
    await expect(page.locator('#waitingHeading')).toHaveText('Changes requested');
    await expect(page.locator('#waitingPrompt')).toContainText('Reviewer summary: Add tests first');
    expect(await responseCount(request)).toBe(before + 1);

    await page.locator('#backToEditing').click();
    await page.keyboard.press('Shift+C');
    const history = page.locator('#responseHistory');
    await expect(history).toBeVisible();
    const latest = history.locator('.crit-response-item').first();
    await expect(latest).toHaveClass(/crit-response-item--changes_requested/);
    await expect(latest).toContainText('Request changes');
    await expect(latest).toContainText('Add tests first');
  });

  test('Approve with an open comment approves and asks for last changes', async ({ page, request }) => {
    await addComment(request, await firstFilePath(request), 1, 'Rename this');
    await loadPage(page);

    await page.locator('#responseToggle').click();
    await page.locator('#responseDialog').getByRole('radio', { name: /^Approve/ }).check();
    await page.locator('#responseSummary').press('ControlOrMeta+Enter');

    await expect(page.locator('#waitingDialog')).toHaveClass(/approved/, { timeout: 10_000 });
    await expect(page.locator('#waitingHeading')).toHaveText('Approved');
    await expect(page.locator('#waitingPrompt')).toContainText('Approved with comments');
    await expect(page.locator('#waitingPrompt')).toContainText('Rename this');
  });
});
