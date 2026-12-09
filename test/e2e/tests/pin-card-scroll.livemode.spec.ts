// Regression coverage for #958: opening a live pin from its panel card must
// use the same deferred activation path as a #pin= deep-link. In particular,
// cross-route activation must wait for the new iframe agent before asking it
// to scroll to and highlight the anchored element.
import { test, expect, type Page } from '@playwright/test';
import {
  clearAllLivePins,
  getIframe,
  seedLivePin,
  waitForAgentReady,
} from './livemode-helpers';

async function makeRootTargetRequireScroll(page: Page): Promise<void> {
  const iframe = getIframe(page);
  await iframe.locator('#primary-btn').evaluate((target) => {
    const spacer = document.createElement('div');
    spacer.id = '__crit_pin_card_scroll_spacer';
    spacer.style.height = '1600px';
    target.parentElement?.insertBefore(spacer, target);
    window.scrollTo(0, 0);
  });
  await expect.poll(
    () => iframe.locator('#primary-btn').evaluate((target) => {
      return target.getBoundingClientRect().top > window.innerHeight;
    }),
  ).toBe(true);
}

test.describe('live-mode panel pin-card activation', () => {
  test.beforeEach(async ({ request }) => {
    await clearAllLivePins(request);
  });

  test('clicking a pin card on the current route scrolls to and highlights its target', async ({ page, request }) => {
    const pin = await seedLivePin(request, 'Root button pin', {
      pathname: '/',
      css_selector: '#primary-btn',
      tag_chain: ['BUTTON'],
      accessible_name: 'Primary',
      role: 'button',
      outer_html: '<button id="primary-btn">Primary</button>',
    });
    await waitForAgentReady(page);
    await makeRootTargetRequireScroll(page);

    const card = page.locator(`.comment-card[data-id="${pin.id}"]`);
    await expect(card).toBeVisible();
    await card.click();

    const target = getIframe(page).locator('#primary-btn');
    await expect(target).toHaveClass(/crit-live-pending-highlight/);
    await expect.poll(
      () => target.evaluate((element) => {
        const rect = element.getBoundingClientRect();
        return rect.top >= 0 && rect.bottom <= window.innerHeight;
      }),
    ).toBe(true);
    await expect.poll(
      () => getIframe(page).locator('body').evaluate(() => window.scrollY),
    ).toBeGreaterThan(0);
    // The marker stylesheet loaded even though the app answered its relative
    // URL with HTML, so the highlight is actually drawn.
    await expect.poll(
      () => target.evaluate((element) => getComputedStyle(element).outlineStyle),
    ).toBe('solid');
    // The highlight stays so the reviewer can see what the comment is about,
    // and ends when they click in the page.
    await page.waitForTimeout(1_500);
    await expect(target).toHaveClass(/crit-live-pending-highlight/);
    await getIframe(page).locator('body').click({ position: { x: 5, y: 5 } });
    await expect(target).not.toHaveClass(/crit-live-pending-highlight/);
  });

  test('Esc ends a pin card highlight', async ({ page, request }) => {
    const pin = await seedLivePin(request, 'Esc root pin', {
      pathname: '/',
      css_selector: '#primary-btn',
      tag_chain: ['BUTTON'],
      accessible_name: 'Primary',
      role: 'button',
      outer_html: '<button id="primary-btn">Primary</button>',
    });
    await waitForAgentReady(page);

    const card = page.locator(`.comment-card[data-id="${pin.id}"]`);
    await card.click();
    const target = getIframe(page).locator('#primary-btn');
    await expect(target).toHaveClass(/crit-live-pending-highlight/);
    await page.keyboard.press('Escape');
    await expect(target).not.toHaveClass(/crit-live-pending-highlight/);
  });

  test('a pin card waits for a target that renders after the page loads', async ({ page, request }) => {
    const pin = await seedLivePin(request, 'Late target pin', {
      pathname: '/',
      css_selector: '#late-target',
      tag_chain: ['BUTTON'],
      accessible_name: 'Late',
      role: 'button',
      outer_html: '<button id="late-target">Late</button>',
    });
    await waitForAgentReady(page);

    const card = page.locator(`.comment-card[data-id="${pin.id}"]`);
    await card.click();
    // Render the target after the click, like an app that fetches data first.
    await getIframe(page).locator('body').evaluate((body) => {
      setTimeout(() => {
        const late = document.createElement('button');
        late.id = 'late-target';
        late.textContent = 'Late';
        body.appendChild(late);
      }, 1_500);
    });
    await expect(getIframe(page).locator('#late-target')).toHaveClass(/crit-live-pending-highlight/, { timeout: 5_000 });
  });

  test('scrolling the page while a pin card waits stops the wait', async ({ page, request }) => {
    const pin = await seedLivePin(request, 'Abandoned late pin', {
      pathname: '/',
      css_selector: '#abandoned-target',
      tag_chain: ['BUTTON'],
      accessible_name: 'Abandoned',
      role: 'button',
      outer_html: '<button id="abandoned-target">Abandoned</button>',
    });
    await waitForAgentReady(page);

    await page.locator(`.comment-card[data-id="${pin.id}"]`).click();
    // The reviewer scrolls on: a target that renders later must not pull the
    // page back to it.
    const box = await page.locator('#critLiveIframe').boundingBox();
    if (!box) throw new Error('no iframe');
    await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
    await page.mouse.wheel(0, 50);
    await getIframe(page).locator('body').evaluate((body) => {
      const late = document.createElement('button');
      late.id = 'abandoned-target';
      late.textContent = 'Abandoned';
      body.appendChild(late);
    });
    const target = getIframe(page).locator('#abandoned-target');
    await expect(target).toBeAttached();
    // A negative check: give the agent several of its 200ms retries.
    await page.waitForTimeout(1_000);
    await expect(target).not.toHaveClass(/crit-live-pending-highlight/);
  });

  test('clicking another pin card moves the highlight to its target', async ({ page, request }) => {
    const first = await seedLivePin(request, 'First card pin', {
      pathname: '/', css_selector: '#primary-btn', tag_chain: ['BUTTON'],
      accessible_name: 'Primary', role: 'button', outer_html: '<button id="primary-btn">Primary</button>',
    });
    const second = await seedLivePin(request, 'Second card pin', {
      pathname: '/', css_selector: '#secondary-btn', tag_chain: ['BUTTON'],
      accessible_name: 'Secondary', role: 'button', outer_html: '<button id="secondary-btn">Secondary</button>',
    });
    await waitForAgentReady(page);

    await page.locator(`.comment-card[data-id="${first.id}"]`).click();
    await expect(getIframe(page).locator('#primary-btn')).toHaveClass(/crit-live-pending-highlight/);
    await page.locator(`.comment-card[data-id="${second.id}"]`).click();
    await expect(getIframe(page).locator('#secondary-btn')).toHaveClass(/crit-live-pending-highlight/);
    await expect(getIframe(page).locator('.crit-live-pending-highlight')).toHaveCount(1);
  });

  test('clicking another pin card cancels the wait for a late target', async ({ page, request }) => {
    const late = await seedLivePin(request, 'Stale late pin', {
      pathname: '/', css_selector: '#stale-target', tag_chain: ['BUTTON'],
      accessible_name: 'Stale', role: 'button', outer_html: '<button id="stale-target">Stale</button>',
    });
    const other = await seedLivePin(request, 'Present pin', {
      pathname: '/', css_selector: '#secondary-btn', tag_chain: ['BUTTON'],
      accessible_name: 'Secondary', role: 'button', outer_html: '<button id="secondary-btn">Secondary</button>',
    });
    await waitForAgentReady(page);

    await page.locator(`.comment-card[data-id="${late.id}"]`).click();
    await page.locator(`.comment-card[data-id="${other.id}"]`).click();
    await expect(getIframe(page).locator('#secondary-btn')).toHaveClass(/crit-live-pending-highlight/);
    // The first card's target renders now; its wait was cancelled, so the
    // highlight stays on the second card's target.
    await getIframe(page).locator('body').evaluate((body) => {
      const el = document.createElement('button');
      el.id = 'stale-target';
      el.textContent = 'Stale';
      body.appendChild(el);
    });
    const stale = getIframe(page).locator('#stale-target');
    await expect(stale).toBeAttached();
    // A negative check: give the agent several of its 200ms retries.
    await page.waitForTimeout(1_000);
    await expect(stale).not.toHaveClass(/crit-live-pending-highlight/);
    await expect(getIframe(page).locator('#secondary-btn')).toHaveClass(/crit-live-pending-highlight/);
  });

  test('clicking a pin card on another route waits for load, then highlights its target', async ({ page, request }) => {
    const pin = await seedLivePin(request, 'Dashboard bottom action pin', {
      pathname: '/dashboard',
      css_selector: '#dash-bottom-action',
      tag_chain: ['BUTTON'],
      accessible_name: 'Bottom action',
      role: 'button',
      outer_html: '<button id="dash-bottom-action">Bottom action</button>',
    });
    await waitForAgentReady(page);

    const card = page.locator(`.comment-card[data-id="${pin.id}"]`);
    await expect(card).toBeVisible();
    await card.click();

    await expect(page.locator('#liveRouteName')).toHaveText('/dashboard');
    const target = getIframe(page).locator('#dash-bottom-action');
    await expect(target).toHaveClass(/crit-live-pending-highlight/);
    await expect.poll(
      () => target.evaluate((element) => {
        const rect = element.getBoundingClientRect();
        return rect.top >= 0 && rect.bottom <= window.innerHeight;
      }),
    ).toBe(true);
    await expect.poll(
      () => getIframe(page).locator('body').evaluate(() => window.scrollY),
    ).toBeGreaterThan(0);
    await expect(page).toHaveURL(new RegExp(`#pin=${pin.id}$`));
  });

  test('repeated clicks while another route loads keep pin focus pending', async ({ page, request }) => {
    const pin = await seedLivePin(request, 'Repeated dashboard pin', {
      pathname: '/dashboard',
      css_selector: '#dash-title',
      tag_chain: ['H1'],
      accessible_name: 'Dashboard',
      role: 'heading',
      outer_html: '<h1 id="dash-title">Dashboard</h1>',
    });
    await waitForAgentReady(page);

    const card = page.locator(`.comment-card[data-id="${pin.id}"]`);
    await card.dblclick();

    await expect(page.locator('#liveRouteName')).toHaveText('/dashboard');
    await expect(getIframe(page).locator('#dash-title')).toHaveClass(/crit-live-pending-highlight/);
  });

  test('pressing Enter on a pin card activates it like a click', async ({ page, request }) => {
    const pin = await seedLivePin(request, 'Keyboard dashboard pin', {
      pathname: '/dashboard',
      css_selector: '#dash-title',
      tag_chain: ['H1'],
      accessible_name: 'Dashboard',
      role: 'heading',
      outer_html: '<h1 id="dash-title">Dashboard</h1>',
    });
    await waitForAgentReady(page);

    const card = page.locator(`.comment-card[data-id="${pin.id}"]`);
    await expect(card).toHaveAttribute('tabindex', '0');
    await card.focus();
    await expect(card).toBeFocused();
    await card.press('Enter');

    await expect(page.locator('#liveRouteName')).toHaveText('/dashboard');
    await expect(getIframe(page).locator('#dash-title')).toHaveClass(/crit-live-pending-highlight/);
  });
});
