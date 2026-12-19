import { test, expect, type Page } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';

// #916: opening Logs on a daemon with weeks of history froze the UI for
// 1–6 s while the console loaded the whole history. This serves a history the
// size of the live one (212 runs, ~25,000 run-log lines, ~2,100 activity rows)
// and fails if any single main-thread task runs long.

const RUNS = 212;
const LINES_PER_RUN = 120;
const PLAIN_ROWS = 1885;
const T0 = Date.UTC(2026, 10, 1);
const iso = (ms: number) => new Date(ms).toISOString();

function largeHistory() {
  const activity: Record<string, unknown>[] = [];
  const runLogs: Record<number, Record<string, unknown>[]> = {};
  let id = 1;
  for (let r = 1; r <= RUNS; r++) {
    const start = T0 + r * 3_600_000;
    for (let p = 0; p < PLAIN_ROWS / RUNS; p++) {
      activity.push({
        id: id++, level: 'info', category: 'health', message: `Health check, container=c${p}, status=ok`,
        details: JSON.stringify({ container_name: `c${p}` }), created_at: iso(start - 60_000 + p * 1000),
      });
    }
    runLogs[r] = Array.from({ length: LINES_PER_RUN }, (_, i) => ({
      id: r * 1000 + i, run_id: r, level: i % 40 === 0 ? 'warn' : 'info',
      message: `Uploaded item ${i}, file=/mnt/user/appdata/item${i}.tar.zst, size=${i * 1024}`,
      data: '', ts: iso(start + i * 1000),
    }));
    activity.push({
      id: id++, level: 'info', category: 'backup', message: `Backup completed: job ${r % 7}`,
      details: JSON.stringify({ run_id: r, run_log: true, job_id: r % 7, job_name: `Job ${r % 7}` }),
      created_at: iso(start + LINES_PER_RUN * 1000),
    });
  }
  activity.reverse(); // newest first, like the daemon
  return { activity, runLogs };
}

async function serveHistory(page: Page) {
  const { activity, runLogs } = largeHistory();
  const served = { end: false };
  await page.route('**/api/v1/activity?**', (route) => {
    const url = new URL(route.request().url());
    const limit = Number(url.searchParams.get('limit') || 100);
    const before = Number(url.searchParams.get('before_id') || 0);
    const rows = (before ? activity.filter((a) => (a.id as number) < before) : activity).slice(0, limit);
    if (before && rows.length < limit) served.end = true;
    return route.fulfill({ json: rows });
  });
  // The page asks for each activity page's run logs in one request (#915).
  await page.route('**/api/v1/runs/logs?**', (route) => {
    const ids = (new URL(route.request().url()).searchParams.get('ids') || '').split(',').map(Number);
    const runs = Object.fromEntries(ids.map((id) => [id, { entries: runLogs[id] || [], last_id: 0 }]));
    return route.fulfill({ json: { runs } });
  });
  return served;
}

async function openLogsAndCollectLongTasks(page: Page, cpuThrottle = 1) {
  await setupVaultMockApi(page);
  const served = await serveHistory(page);
  await page.addInitScript(() => {
    const w = window as unknown as { __longTasks: number[] };
    w.__longTasks = [];
    new PerformanceObserver((list) => {
      for (const e of list.getEntries()) w.__longTasks.push(e.duration);
    }).observe({ type: 'longtask', buffered: true });
  });
  await page.goto('/#/');
  await expect(page.locator('main')).toBeVisible();
  if (cpuThrottle > 1) {
    const cdp = await page.context().newCDPSession(page);
    await cdp.send('Emulation.setCPUThrottlingRate', { rate: cpuThrottle });
  }
  await page.evaluate(() => {
    (window as unknown as { __longTasks: number[] }).__longTasks = [];
    location.hash = '#/logs';
  });
  // The last activity page has been served; then give the console time to
  // fold in the deferred run-log lines, as the live check in #916 does.
  await expect.poll(() => served.end, { timeout: 30_000 }).toBe(true);
  await page.waitForTimeout(8000);
  const tasks = await page.evaluate(() => (window as unknown as { __longTasks: number[] }).__longTasks);
  const longest = Math.max(0, ...tasks);
  console.log(`${cpuThrottle}x: long tasks count=${tasks.length} max=${Math.round(longest)}ms total=${Math.round(tasks.reduce((a, b) => a + b, 0))}ms`);

  // And the whole history did load: the oldest row sits above the end marker.
  await page.getByRole('button', { name: 'Jump to oldest log' }).first().click();
  await expect(page.getByText('— End of logs —')).toBeVisible();
  return longest;
}

test('opening Logs with a large history never blocks the main thread for long', async ({ page }) => {
  expect(await openLogsAndCollectLongTasks(page)).toBeLessThan(200);
});

test('a slower CPU stays responsive while Logs loads a large history', async ({ page }) => {
  // A throttled shared CI runner measures the runner more than the page, so
  // this bound is checked locally (the 1x bound above runs everywhere).
  test.skip(!!process.env.CI, 'CPU-throttled timing is checked locally');
  test.slow();
  expect(await openLogsAndCollectLongTasks(page, 4)).toBeLessThan(500);
});
