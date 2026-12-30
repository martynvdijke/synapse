import { test, expect, Page } from '@playwright/test';
import { setupBaseMocks } from './helpers';

async function waitForDashboard(page: Page) {
  await page.waitForFunction(() => {
    const el = document.getElementById('stat-docker');
    return el && el.textContent !== '' && !el.querySelector('.skeleton');
  }, { timeout: 10000 });
}

test.describe('Mobile navigation — small screens', () => {
  test.use({ viewport: { width: 390, height: 844 } });

  test.beforeEach(async ({ page }) => {
    await setupBaseMocks(page);
    await page.goto('/');
    await waitForDashboard(page);
  });

  test('shows hamburger and sticky current-tab bar, hides desktop strip and actions', async ({ page }) => {
    await expect(page.locator('#btn-mobile-menu')).toBeVisible();
    await expect(page.locator('#mobile-tab-bar')).toBeVisible();
    await expect(page.locator('#btn-mobile-tabs')).toBeVisible();
    await expect(page.locator('#mobile-tab-current-label')).toHaveText('Docker Compose');
    await expect(page.locator('.app-tabs')).toBeHidden();
    await expect(page.locator('#btn-logout')).toBeHidden();
    await expect(page.locator('#btn-notifications')).toBeHidden();
    await expect(page.locator('#btn-global-refresh')).toBeHidden();
  });

  test('drawer lists all tabs and actions, and selecting a tab switches and closes it', async ({ page }) => {
    await page.click('#btn-mobile-tabs');
    const drawer = page.locator('#mobile-nav-drawer');
    await expect(drawer).toHaveClass(/is-open/);
    await expect(page.locator('#btn-mobile-menu')).toHaveAttribute('aria-expanded', 'true');
    await expect(page.locator('#btn-mobile-tabs')).toHaveAttribute('aria-expanded', 'true');

    // Every dashboard tab and every header action is reachable.
    for (const id of ['docker', 'kuma', 'npm', 'history', 'events', 'authelia', 'alerts', 'logs', 'audit', 'settings']) {
      await expect(page.locator('#drawer-tab-' + id)).toBeVisible();
    }
    for (const id of ['drawer-btn-notifications', 'drawer-btn-refresh', 'drawer-btn-eink', 'drawer-btn-logout']) {
      await expect(page.locator('#' + id)).toBeVisible();
    }
    await expect(page.locator('.mobile-nav-action--board')).toBeVisible();

    await page.click('#drawer-tab-settings');
    await expect(drawer).not.toHaveClass(/is-open/);
    await expect(page.locator('#tab-settings')).toHaveClass(/active/);
    await expect(page.locator('#tab-settings')).toHaveClass(/show/);
    await expect(page.locator('#mobile-tab-current-label')).toHaveText('Settings');
    await expect(page.locator('#drawer-tab-settings')).toHaveClass(/is-active/);
    await expect(page.locator('#drawer-tab-settings')).toHaveAttribute('aria-current', 'page');
    await expect(page.locator('#btn-mobile-tabs')).toHaveAttribute('aria-expanded', 'false');
    await expect(page).toHaveURL(/#tab-settings$/);
  });

  test('Escape and backdrop close the drawer and restore focus', async ({ page }) => {
    const drawer = page.locator('#mobile-nav-drawer');
    await page.click('#btn-mobile-menu');
    await expect(drawer).toHaveClass(/is-open/);
    await expect(drawer).toBeFocused();
    await page.keyboard.press('Tab');
    await expect(page.locator('#btn-mobile-nav-close')).toBeFocused();
    await page.keyboard.press('Escape');
    await expect(drawer).not.toHaveClass(/is-open/);
    await expect(page.locator('#btn-mobile-menu')).toBeFocused();
    await expect(page.locator('#btn-mobile-menu')).toHaveAttribute('aria-expanded', 'false');

    await page.click('#btn-mobile-menu');
    await expect(drawer).toHaveClass(/is-open/);
    await page.locator('#mobile-nav-backdrop').click({ position: { x: 5, y: 300 } });
    await expect(drawer).not.toHaveClass(/is-open/);
  });

  test('drawer actions trigger the existing navbar controls', async ({ page }) => {
    await page.click('#btn-mobile-menu');
    await page.click('#drawer-btn-eink');
    await expect(page.locator('#mobile-nav-drawer')).not.toHaveClass(/is-open/);
    await expect(page.locator('html')).toHaveClass(/eink-mode/);
    await expect(page.locator('#btn-eink')).toHaveText('E-ink: On');
    await expect(page.locator('[data-eink-state]')).toHaveText('On');

    await page.click('#btn-mobile-menu');
    await page.click('#drawer-btn-notifications');
    await expect(page.locator('#notifications-modal')).toBeVisible();
  });

  test('drawer respects hidden tabs from tab visibility settings', async ({ page }) => {
    await page.evaluate(() => localStorage.setItem('synapse_hidden_tabs', JSON.stringify(['kuma'])));
    await page.reload();
    await waitForDashboard(page);
    await page.click('#btn-mobile-menu');
    await expect(page.locator('#drawer-tab-kuma')).toBeHidden();
    await expect(page.locator('#drawer-tab-docker')).toBeVisible();
  });
});

test.describe('Navigation — desktop unchanged', () => {
  test.beforeEach(async ({ page }) => {
    await setupBaseMocks(page);
    await page.goto('/');
    await waitForDashboard(page);
  });

  test('keeps the desktop pill tab strip and hides mobile-only controls', async ({ page }) => {
    await expect(page.locator('.app-tabs')).toBeVisible();
    await expect(page.locator('#tab-btn-docker')).toBeVisible();
    await expect(page.locator('#btn-logout')).toBeVisible();
    await expect(page.locator('#btn-notifications')).toBeVisible();
    await expect(page.locator('#btn-global-refresh')).toBeVisible();
    await expect(page.locator('#btn-eink')).toBeVisible();
    await expect(page.locator('#btn-mobile-menu')).toBeHidden();
    await expect(page.locator('#mobile-tab-bar')).toBeHidden();
    await expect(page.locator('#mobile-nav-drawer')).toBeHidden();
  });
});
