// Malformed capacity and trend payloads (#882). The daemon never sends these
// (tests/contracts/daemon-shapes.json pins what it does send); they are opt-in
// mock options so a regression degrades to clear copy, not NaN% or Invalid Date.
import { test, expect } from '@playwright/test';
import { createInitialMockStorage, mockCapacity, setupVaultMockApi, type MockCapacity } from './mocks/vault-api';

const TB = 1024 ** 4;

function storageWith(capacity: Record<string, unknown>) {
  const [local] = createInitialMockStorage();
  return [{ ...local, capacity: { ...mockCapacity(4 * TB, 1 * TB), ...capacity } as unknown as MockCapacity }];
}

const capacityBlock = (page: import('@playwright/test').Page) =>
  page.locator('div.rounded-xl', { has: page.getByRole('heading', { name: 'Local Array Backup' }) }).locator('[data-capacity]');

test('Storage derives used space when used_bytes is missing', async ({ page }) => {
  await setupVaultMockApi(page, { storage: storageWith({ used_bytes: undefined }) });
  await page.goto('/#/storage');
  const block = capacityBlock(page);
  await expect(block).toContainText('3 TB / 4 TB');
  await expect(block).toContainText('75.0% used');
  await expect(block).not.toContainText('NaN');
});

test('Storage says used space is unavailable instead of NaN%', async ({ page }) => {
  await setupVaultMockApi(page, { storage: storageWith({ used_bytes: null, free_bytes: null }) });
  await page.goto('/#/storage');
  const block = capacityBlock(page);
  await expect(block).toContainText('Used space unavailable');
  await expect(block).not.toContainText('NaN');
  await expect(block).not.toContainText('% used');
});

test('History collapses a trend with unparseable timestamps and keeps Job Runs in view', async ({ page }) => {
  await setupVaultMockApi(page, {
    historyTrend: (period, metric) => ({ period, bucket: 'day', metric, points: [{ date: '2026-10-01', value: 1 }, { start: 'not-a-date', total_bytes: 1 }] }),
  });
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.goto('/#/history');
  await page.getByRole('button', { name: /^Filters & trends/ }).click();
  const chart = page.locator('[data-chart="size"]');
  await expect(chart).toHaveAttribute('data-chart-state', 'empty');
  await expect(chart).toContainText('Not enough data for this period');
  await expect(page.locator('body')).not.toContainText('Invalid Date');
  const box = await chart.boundingBox();
  expect(box?.height ?? 0).toBeLessThan(100);
});
