import { test, expect } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';
import { ALL_ITEM_KEYS, run, summary } from './helpers/backup-status';

// Ignored Item counts agree between pages (#929): postgres is ignored and on
// this server; old-removed is ignored but discovery no longer lists it.
const IGNORED_KEYS = ['container:postgres', 'container:old-removed'];
const SUMMARY = summary(ALL_ITEM_KEYS.filter((k) => k !== 'container:postgres'), {
  ignored_keys: IGNORED_KEYS,
  total_items: 6,
});
const ROWS = IGNORED_KEYS.map((key) => {
  const [item_type, item_name] = key.split(':');
  return { item_type, item_name, created_at: '2026-12-01T10:00:00Z' };
});

test.describe('Ignored Items not on this server (#929)', () => {
  test.beforeEach(async ({ page }) => {
    await setupVaultMockApi(page, { healthSummary: SUMMARY, historyRuns: [run(1, 'completed')] });
    await page.route('**/api/v1/ignored-items', (route) =>
      route.request().method() === 'GET'
        ? route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(ROWS) })
        : route.fallback(),
    );
  });

  test('Settings lists both and marks the absent one', async ({ page }) => {
    await page.goto('/#/settings/general');
    const card = page.locator('[data-ignored-items-settings]');
    await expect(card.getByRole('heading', { name: /Ignored Items\s*\(2\)/ })).toBeVisible();
    await expect(card.locator('li', { hasText: 'old-removed' })).toContainText('Not found on this server');
    await expect(card.locator('li', { hasText: 'postgres' })).not.toContainText('Not found');
  });

  test('Dashboard names the difference and links to Settings', async ({ page }) => {
    await page.goto('/#/');
    await expect(page.getByText('1 ignored on this server · 1 more not found')).toBeVisible();
    // Every tracked item is protected, so the panel starts collapsed.
    await page.getByRole('button', { name: /Show items/ }).click();
    const section = page.locator('[data-ignored-section]');
    await expect(section).toContainText('1 more Ignored Item is not found on this server.');
    await section.getByRole('link', { name: /Settings → Ignored Items/ }).click();
    await expect(page.locator('[data-ignored-items-settings]')).toBeVisible();
  });

  test('Disaster Recovery names the difference', async ({ page }) => {
    await page.goto('/#/recovery');
    const section = page.locator('[data-ignored-section]');
    await expect(section.getByRole('button', { name: /Ignored \(1\)/ })).toBeVisible();
    await expect(section).toContainText('1 more Ignored Item is not found on this server.');
    await section.getByRole('link', { name: /Settings → Ignored Items/ }).click();
    await expect(page).toHaveURL(/#\/settings\/general$/);
  });
});
