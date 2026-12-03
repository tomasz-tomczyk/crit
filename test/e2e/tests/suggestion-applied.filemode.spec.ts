import { test, expect } from '@playwright/test';
import * as fs from 'fs';
import * as path from 'path';
import { addComment, clearAllComments, loadPage, mdSection, roundComplete, sessionCwd } from './helpers';

// After the agent applies a suggestion, the file holds the suggested text.
// The card must still show the text the comment was made on as the removed
// side, not the current file (#1258).
test.describe('Suggestion diff after the suggestion is applied', () => {
  let planPath: string;
  let originalPlan: string;

  test.beforeAll(async ({ request }) => {
    planPath = path.join(await sessionCwd(request), 'plan.md');
    originalPlan = fs.readFileSync(planPath, 'utf-8');
  });

  test.afterAll(async ({ request }) => {
    fs.writeFileSync(planPath, originalPlan);
    await roundComplete(request);
  });

  test.beforeEach(async ({ request }) => {
    await clearAllComments(request);
  });

  test('keeps the original line on the removed side', async ({ page, request }) => {
    const lines = originalPlan.split('\n');
    const original = lines[0];
    const suggested = 'Applied suggestion heading';
    await addComment(request, 'plan.md', 1, '```suggestion\n# ' + suggested + '\n```');
    await loadPage(page);

    // Finish the review, then the agent applies the suggestion and starts
    // the next round.
    const finished = page.waitForResponse(r =>
      new URL(r.url()).pathname === '/api/finish' && r.request().method() === 'POST');
    await page.locator('#finishBtn').click();
    expect((await finished).ok()).toBe(true);
    await expect(page.locator('#waitingOverlay')).toHaveClass(/active/);
    lines[0] = '# ' + suggested;
    fs.writeFileSync(planPath, lines.join('\n'));
    await expect(page.locator('#waitingEdits')).toContainText('edit');
    await expect(await request.post('/api/round-complete')).toBeOK();
    await expect(page.locator('#waitingOverlay')).not.toHaveClass(/active/);

    const section = await mdSection(page);
    const diff = section.locator('.comment-card .suggestion-diff');
    await expect(diff).toBeVisible();
    await expect(diff.locator('.suggestion-line-del .suggestion-line-content')).toHaveText(original);
    await expect(diff.locator('.suggestion-line-add .suggestion-line-content')).toHaveText('# ' + suggested);
  });
});
