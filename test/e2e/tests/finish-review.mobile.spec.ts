import { test, expect, type Locator } from '@playwright/test';
import { clearAllComments, loadPage } from './helpers';

async function box(locator: Locator) {
  return locator.evaluate((el) => {
    const r = el.getBoundingClientRect();
    return { top: r.top, bottom: r.bottom, left: r.left, right: r.right, width: r.width, height: r.height };
  });
}

test.describe('Finish review on a phone', () => {
  test.beforeEach(async ({ request }) => {
    await clearAllComments(request);
  });

  // With comments the comment nav buttons join the header and it was
  // already wider than 375px before the split control; this guards the
  // no-comment case, which fits.
  test('split control fits 375px with touch-size halves', async ({ page }) => {
    await loadPage(page);
    const finishBtn = page.locator('#finishBtn');
    await expect(finishBtn.locator('.crit-response-counter')).toBeHidden();
    expect((await box(finishBtn.locator('.crit-response-button-label'))).width).toBeGreaterThan(0);

    const scroll = await page.evaluate(() => ({
      scroll: document.documentElement.scrollWidth,
      client: document.documentElement.clientWidth,
    }));
    expect(scroll.scroll).toBeLessThanOrEqual(scroll.client);

    const main = await box(finishBtn);
    const caret = await box(page.locator('#responseToggle'));
    expect(main.height).toBeGreaterThanOrEqual(44);
    expect(caret.height).toBeGreaterThanOrEqual(44);
    expect(caret.width).toBeGreaterThanOrEqual(44);
    expect(caret.right).toBeLessThanOrEqual(scroll.client);
  });

  test('the header with comments fits 375px (#1245)', async ({ page, request }) => {
    await request.post('/api/comments', { data: { body: 'Review-level note' } });
    await loadPage(page);
    await expect(page.locator('#responseToggle')).toBeVisible();

    await expect(async () => {
      const overflow = await page.evaluate(() => ({
        page: document.documentElement.scrollWidth - document.documentElement.clientWidth,
        finish: document.getElementById('responseToggle')!.getBoundingClientRect().right
          - document.documentElement.clientWidth,
      }));
      expect(overflow.page).toBeLessThanOrEqual(0);
      expect(overflow.finish).toBeLessThanOrEqual(0);
    }).toPass();
  });

  test('dialog is a bottom sheet with touch rows and no key hints', async ({ page }) => {
    await loadPage(page);
    await page.locator('#responseToggle').click();
    const dialog = page.locator('#responseDialog');
    await expect(dialog).toBeVisible();

    const view = await page.evaluate(() => ({
      width: document.documentElement.clientWidth,
      height: document.documentElement.clientHeight,
    }));
    // The open animation scales the sheet for 160ms; measure after it ends.
    await dialog.evaluate((el) => Promise.all(el.getAnimations().map((a) => a.finished)));
    expect(Math.round((await box(dialog)).bottom)).toBe(view.height);
    expect(Math.round((await box(dialog)).width)).toBe(view.width);

    for (const row of await dialog.locator('.crit-response-state').all()) {
      expect((await box(row)).height).toBeGreaterThanOrEqual(48);
    }
    const close = await box(dialog.locator('.crit-response-close'));
    expect(close.width).toBeGreaterThanOrEqual(44);
    expect(close.height).toBeGreaterThanOrEqual(44);
    expect((await box(dialog.locator('.crit-response-submit'))).height).toBeGreaterThanOrEqual(44);
    await expect(dialog.locator('.crit-response-kbd').first()).toBeHidden();
    await expect.poll(() => page.locator('#responseSummary').evaluate(el => parseFloat(getComputedStyle(el).fontSize)))
      .toBeGreaterThanOrEqual(16);
  });
});
