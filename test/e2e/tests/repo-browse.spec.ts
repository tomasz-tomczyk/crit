import { test, expect, type Page } from '@playwright/test';
import AxeBuilder from '@axe-core/playwright';
import {
  clearAllComments,
  loadPage,
  fileItem,
  fileHeader,
  diffLine,
  openLineComment,
} from './helpers';

function attachRuntimeErrorGuard(page: Page) {
  const errors: string[] = [];
  page.on('pageerror', err => errors.push(`pageerror: ${err.message}`));
  page.on('console', msg => {
    if (msg.type() === 'error') errors.push(`console.error: ${msg.text()}`);
  });
  return errors;
}

async function switchToAllFiles(page: Page) {
  const allBtn = page.locator('#fileTreeModeToggle [data-tree-mode="all"]');
  await expect(allBtn).toBeVisible();
  await allBtn.click();
  await expect(allBtn).toHaveAttribute('aria-checked', 'true');
  // Wait for tracked files to finish loading
  await expect(page.locator('#fileTreeBody .tree-repo-status')).toHaveCount(0);
}

test.describe('Repository File Browsing (All files + Quick Open)', () => {
  test.beforeEach(async ({ request }) => {
    await clearAllComments(request);
  });

  test('All files toggle lists tracked files, handles Object.prototype dir names, and opens unchanged code files', async ({ page }) => {
    const errors = attachRuntimeErrorGuard(page);
    await loadPage(page);

    const toggle = page.locator('#fileTreeModeToggle');
    await expect(toggle).toBeVisible();
    const changedBtn = toggle.locator('[data-tree-mode="changed"]');
    const allBtn = toggle.locator('[data-tree-mode="all"]');
    await expect(changedBtn).toHaveAttribute('aria-checked', 'true');

    await switchToAllFiles(page);

    // Top-level tracked files and folders are present, including src/constructor (Object.prototype key).
    const helperRow = page.locator('.tree-file[data-tree-path="pkg/unchanged/helper.go"]');
    const protoRow = page.locator('.tree-file[data-tree-path="src/constructor/proto.js"]');
    const changedRow = page.locator('.tree-file[data-tree-path="server.go"]');
    await expect(helperRow).toBeVisible();
    await expect(protoRow).toBeVisible();
    await expect(changedRow).toBeVisible();
    await expect(helperRow).toHaveClass(/tree-file--unchanged/);
    await expect(changedRow).toHaveClass(/tree-file--changed/);

    // Click an unchanged file under src/constructor to open it in the viewer.
    await protoRow.click();
    const protoHeader = fileHeader(page, 'src/constructor/proto.js');
    await expect(protoHeader).toBeVisible();
    await expect(protoHeader.locator('.file-header-badge.unchanged')).toHaveText('Unchanged');
    const protoItem = fileItem(page, 'src/constructor/proto.js');
    await expect(diffLine(protoItem, 1)).toContainText('makeWidget');

    // Keyboard ArrowLeft on the radiogroup switches back to Changed.
    await allBtn.focus();
    await page.keyboard.press('ArrowLeft');
    await expect(changedBtn).toHaveAttribute('aria-checked', 'true');
    await expect(page.locator('.tree-file[data-tree-path="pkg/unchanged/helper.go"]')).toHaveCount(0);

    expect(errors).toEqual([]);
  });

  test('Cmd/Ctrl+P Quick Open fuzzy-filters tracked files, supports keyboard navigation, and opens files', async ({ page }) => {
    const errors = attachRuntimeErrorGuard(page);
    await loadPage(page);

    const mod = process.platform === 'darwin' ? 'Meta' : 'Control';
    await page.keyboard.press(`${mod}+p`);

    const overlay = page.locator('#quickOpenOverlay');
    const input = page.locator('#quickOpenInput');
    await expect(overlay).toBeVisible();
    await expect(input).toBeFocused();

    // Wait for results to populate
    const items = page.locator('#quickOpenList .quick-open-item');
    await expect(items.first()).toBeVisible();

    // Fuzzy search for helper.go
    await input.fill('helper');
    await expect(items).toHaveCount(1);
    await expect(items.first()).toContainText('helper.go');
    await expect(items.first().locator('mark.quick-open-match').first()).toBeVisible();

    // Press Enter to open pkg/unchanged/helper.go
    await input.press('Enter');
    await expect(overlay).toBeHidden();

    const header = fileHeader(page, 'pkg/unchanged/helper.go');
    await expect(header).toBeVisible();
    await expect(header.locator('.file-header-badge.unchanged')).toHaveText('Unchanged');
    await expect(diffLine(fileItem(page, 'pkg/unchanged/helper.go'), 6)).toContainText('FormatGreeting');

    // Re-open and verify ArrowDown/ArrowUp + Escape close
    await page.keyboard.press(`${mod}+p`);
    await expect(overlay).toBeVisible();
    await expect(items.first()).toHaveClass(/active/);
    await input.press('ArrowDown');
    await expect(items.nth(1)).toHaveClass(/active/);
    await input.press('ArrowUp');
    await expect(items.first()).toHaveClass(/active/);
    await input.press('Escape');
    await expect(overlay).toBeHidden();

    expect(errors).toEqual([]);
  });

  test('commenting on an unchanged file persists across reload and scope=all switch without becoming orphaned', async ({ page }) => {
    const errors = attachRuntimeErrorGuard(page);
    await loadPage(page);

    await switchToAllFiles(page);
    await page.locator('.tree-file[data-tree-path="pkg/unchanged/helper.go"]').click();

    const item = fileItem(page, 'pkg/unchanged/helper.go');
    await expect(fileHeader(page, 'pkg/unchanged/helper.go')).toBeVisible();

    // Add an inline comment on line 6
    const form = await openLineComment(page, item, 6);
    await form.locator('textarea').fill('Handle whitespace-only names here too');
    await form.locator('.btn-submit, button:has-text("Comment")').first().click();

    const card = item.locator('.comment-card', { hasText: 'Handle whitespace-only names here too' });
    await expect(card).toBeVisible();

    // Reload the page (loads via /api/session) and verify the file stays live, not orphaned
    await loadPage(page);
    const reloadedHeader = fileHeader(page, 'pkg/unchanged/helper.go');
    await expect(reloadedHeader).toBeVisible();
    await expect(reloadedHeader.locator('.file-header-badge.unchanged')).toHaveText('Unchanged');
    const reloadedItem = fileItem(page, 'pkg/unchanged/helper.go');
    await expect(reloadedItem).not.toContainText('This file is no longer part of the review');
    await expect(diffLine(reloadedItem, 6)).toContainText('FormatGreeting');
    await expect(reloadedItem.locator('.comment-card', { hasText: 'Handle whitespace-only names here too' })).toBeVisible();

    // Switch scope to Branch then back to All (exercises GetSessionInfoScoped("all", ""))
    const scopeToggle = page.locator('#scopeToggle');
    if (await scopeToggle.isVisible()) {
      await scopeToggle.locator('[data-scope="branch"]').click();
      await expect(fileHeader(page, 'pkg/unchanged/helper.go')).toHaveCount(0);
      await scopeToggle.locator('[data-scope="all"]').click();
      await expect(fileHeader(page, 'pkg/unchanged/helper.go')).toBeVisible();
      await expect(fileItem(page, 'pkg/unchanged/helper.go')).not.toContainText('This file is no longer part of the review');
      await expect(fileItem(page, 'pkg/unchanged/helper.go').locator('.comment-card', { hasText: 'Handle whitespace-only names here too' })).toBeVisible();
    }

    expect(errors).toEqual([]);
  });

  test('unchanged markdown, mermaid renderer, and binary files render their expected views and toggles', async ({ page }) => {
    const errors = attachRuntimeErrorGuard(page);
    await loadPage(page);
    await switchToAllFiles(page);

    // 1. Unchanged markdown: Document view + Source toggle
    await page.locator('.tree-file[data-tree-path="docs/unchanged.md"]').click();
    const mdHeader = fileHeader(page, 'docs/unchanged.md');
    const mdItem = fileItem(page, 'docs/unchanged.md');
    await expect(mdHeader).toBeVisible();
    await expect(mdItem).toContainText('Unchanged Guide');
    await mdHeader.locator('.toggle-btn[data-mode="source"]').click();
    await expect(diffLine(mdItem, 1)).toContainText('# Unchanged Guide');

    // 2. Unchanged mermaid diagram: Source toggle must show source code (not an empty diff)
    await page.locator('.tree-file[data-tree-path="diagrams/flow.mmd"]').click();
    const mmdHeader = fileHeader(page, 'diagrams/flow.mmd');
    const mmdItem = fileItem(page, 'diagrams/flow.mmd');
    await expect(mmdHeader).toBeVisible();
    const mmdSourceBtn = mmdHeader.locator('.toggle-btn', { hasText: 'Source' });
    await expect(mmdSourceBtn).toBeVisible();
    await mmdSourceBtn.click();
    await expect(diffLine(mmdItem, 1)).toContainText('graph LR');

    // 3. Unchanged binary file: displays binary placeholder instead of crashing
    await page.locator('.tree-file[data-tree-path="assets/logo.bin"]').click();
    const binHeader = fileHeader(page, 'assets/logo.bin');
    const binItem = fileItem(page, 'assets/logo.bin');
    await expect(binHeader).toBeVisible();
    await expect(binItem).toContainText('Binary file: cannot display inline.');

    expect(errors).toEqual([]);
  });

  test('All files toggle and Quick Open modal have zero serious/critical accessibility violations', async ({ page }) => {
    const pageErrors: string[] = [];
    page.on('pageerror', err => pageErrors.push(err.message));
    await loadPage(page);
    await page.addStyleTag({ content: '* { transition: none !important; }' });

    await switchToAllFiles(page);
    const treeAudit = await new AxeBuilder({ page })
      .include('#fileTreePanel')
      .analyze();
    const treeSevere = treeAudit.violations.filter(v => v.impact === 'serious' || v.impact === 'critical');
    expect(treeSevere).toEqual([]);

    const mod = process.platform === 'darwin' ? 'Meta' : 'Control';
    await page.keyboard.press(`${mod}+p`);
    await expect(page.locator('#quickOpenOverlay')).toBeVisible();
    await expect(page.locator('#quickOpenList .quick-open-item').first()).toBeVisible();

    const modalAudit = await new AxeBuilder({ page })
      .include('#quickOpenOverlay')
      .analyze();
    const modalSevere = modalAudit.violations.filter(v => v.impact === 'serious' || v.impact === 'critical');
    expect(modalSevere).toEqual([]);

    expect(pageErrors).toEqual([]);
  });
});
