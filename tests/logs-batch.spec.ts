// The Logs page's network cost (#915): run logs in one request per activity
// page, the loaded history kept between visits, and requests cancelled on leave.
import { test, expect, type Page, type Request } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';

const RUNS = 220; // more than 200 runs, about 1,800 activity rows

type Seen = { activity: URL[]; batch: URL[]; perRun: URL[] };

function watch(page: Page): Seen {
  const seen: Seen = { activity: [], batch: [], perRun: [] };
  page.on('request', (r: Request) => {
    const url = new URL(r.url());
    if (/\/api\/v1\/activity$/.test(url.pathname) && r.method() === 'GET') seen.activity.push(url);
    else if (/\/api\/v1\/runs\/logs$/.test(url.pathname)) seen.batch.push(url);
    else if (/\/api\/v1\/runs\/\d+\/logs$/.test(url.pathname)) seen.perRun.push(url);
  });
  return seen;
}

async function activityRows(page: Page): Promise<number> {
  return page.evaluate(async () => (await (await fetch('/api/v1/activity/count')).json()).count as number);
}

const historyLoading = (page: Page) => page.locator('[data-history-loading]');
const oldest = (page: Page) => page.getByRole('button', { name: 'Jump to oldest log' });
const go = (page: Page, hash: string) => page.evaluate((h) => { window.location.hash = h; }, hash);

test.describe('Logs run-log requests (#915)', () => {
  test.beforeEach(async ({ page }) => {
    await setupVaultMockApi(page, { activityHistory: { runs: RUNS, linesPerRun: 20 } });
  });

  test('asks for run logs once per activity page, not once per run', async ({ page }) => {
    test.setTimeout(60_000);
    await page.goto('/#/');
    const rows = await activityRows(page);
    expect(rows).toBeGreaterThan(1000);
    const seen = watch(page);

    await go(page, '#/logs');
    await expect(historyLoading(page)).toHaveText('Loading older history…');
    await expect(oldest(page)).toBeDisabled();
    await expect(historyLoading(page)).toHaveText('', { timeout: 30_000 });
    await expect(oldest(page)).toBeEnabled();

    expect(seen.perRun).toEqual([]);
    // One run-log request per activity page: the 30-row first page, then
    // 1,000-row pages. The first page is the one beyond ceil(rows / 1000).
    expect(seen.batch.length).toBeLessThanOrEqual(seen.activity.length);
    expect(seen.batch.length).toBeLessThanOrEqual(1 + Math.ceil(rows / 1000));
    const asked = seen.batch.flatMap((u) => (u.searchParams.get('ids') ?? '').split(','));
    expect(new Set(asked).size).toBe(RUNS);
    expect(asked).toHaveLength(RUNS); // no run asked for twice
    for (const u of seen.batch) expect(u.searchParams.get('tail')).toBe('true');

    // Search still reaches the oldest run (#328).
    await page.getByPlaceholder(/filter logs/i).fill('plex-1001.tar');
    const box = page.getByRole('region', { name: 'Log console' });
    // The oldest run's upload row; its file name is in the row's metadata tail.
    await expect(box.locator('[data-entry-id]')).toHaveCount(1);
    await expect(box.locator('[data-entry-id]')).toContainText('Uploaded plex');
  });

  test('a return visit keeps the history: one newest-page request, no run logs', async ({ page }) => {
    test.setTimeout(60_000);
    await page.goto('/#/logs');
    await expect(historyLoading(page)).toHaveText('Loading older history…');
    await expect(historyLoading(page)).toHaveText('', { timeout: 30_000 });
    const firstVisitRows = await page.locator('[data-log-console] [data-entry-id]').count();

    await go(page, '#/');
    await expect(page.getByRole('region', { name: 'Log console' })).toHaveCount(0);
    const seen = watch(page);
    await go(page, '#/logs');
    await expect(page.getByRole('region', { name: 'Log console' })).toBeVisible();
    await expect(oldest(page)).toBeEnabled();
    await page.waitForTimeout(1_500); // anything the page was going to ask for

    expect(seen.activity.map((u) => u.search)).toEqual(['?limit=30']);
    expect(seen.batch).toEqual([]);
    expect(seen.perRun).toEqual([]);
    await expect(historyLoading(page)).toHaveText('');
    expect(await page.locator('[data-log-console] [data-entry-id]').count()).toBe(firstVisitRows);
  });

  test('leaving mid-load cancels the history load', async ({ page }) => {
    // Hold every older-history page, so the load is in flight when we leave.
    const held: (() => void)[] = [];
    await page.route('**/api/v1/activity?**', (route) => {
      if (!new URL(route.request().url()).searchParams.get('before_id')) return route.fallback();
      return new Promise<void>((resolve) => held.push(() => { route.fallback().catch(() => {}).finally(resolve); }));
    });
    const aborted: string[] = [];
    page.on('requestfailed', (r) => aborted.push(new URL(r.url()).search));

    await page.goto('/#/logs');
    await expect.poll(() => held.length).toBe(1);
    await expect(historyLoading(page)).toHaveText('Loading older history…');

    const seen = watch(page);
    await go(page, '#/');
    await expect(page.getByRole('region', { name: 'Log console' })).toHaveCount(0);
    await expect.poll(() => aborted.some((s) => s.includes('before_id'))).toBe(true);
    for (const release of held.splice(0)) release();
    await page.waitForTimeout(1_000);

    expect(seen.activity.filter((u) => u.searchParams.get('before_id'))).toEqual([]);
    expect(seen.batch).toEqual([]);
  });
});
