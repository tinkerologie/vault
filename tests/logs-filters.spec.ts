import { test, expect, type Page } from '@playwright/test';
import { mockActivityEntry, setupVaultMockApi } from './mocks/vault-api';

// Logs filter polish (#931): one Problems control, current and deleted Jobs
// grouped, and a filter row that does not move once the history arrives.

const CURRENT = ['Docker & Appdata', 'VM Backups']; // createInitialMockJobs(), ids 1 and 2
const DELETED = ['Archive', 'Legacy appdata and VM images to the offsite NAS (retired 2025)', 'Old Flash'];
// The Job filter groups by Job id (#931): current names carry their Job's id,
// deleted names ids no current Job has.
const JOB_IDS: Record<string, number> = {
  'Docker & Appdata': 1, 'VM Backups': 2,
  Archive: 901, 'Legacy appdata and VM images to the offsite NAS (retired 2025)': 902, 'Old Flash': 903,
};

// 240 rows, oldest first. The first page (newest 30) names only current Jobs;
// the deleted Jobs, with the long name, arrive with the background history
// load, which is what used to widen the Job dropdown after the page settled.
function history() {
  const t0 = Date.UTC(2026, 9, 20, 12);
  return Array.from({ length: 240 }, (_, i) => {
    const id = i + 1;
    const names = id > 210 ? CURRENT : DELETED;
    const job_name = names[id % names.length];
    return mockActivityEntry({
      id, created_at: new Date(t0 + id * 1000).toISOString(),
      level: id % 7 === 0 ? 'warn' : 'info', category: 'backup',
      message: `Backup finished, job="${job_name}"`, details: { job_id: JOB_IDS[job_name], job_name },
    });
  });
}

type ShiftWindow = { __filterShifts: { value: number; nodes: string[] }[]; __sentinelShifts: number };

/** Record every layout shift that moved something inside the filter row, and
 * count those of the sentinel block (see sentinelShift). */
async function watchFilterRowShifts(page: Page) {
  await page.addInitScript(() => {
    const w = window as unknown as ShiftWindow;
    w.__filterShifts = [];
    w.__sentinelShifts = 0;
    new PerformanceObserver((list) => {
      for (const entry of list.getEntries() as unknown as { value: number; hadRecentInput: boolean; sources?: { node?: Node | null }[] }[]) {
        if (entry.hadRecentInput) continue;
        const nodes = (entry.sources ?? [])
          .map((s) => (s.node instanceof Element ? s.node : s.node?.parentElement) ?? null)
          .filter((el): el is Element => !!el);
        if (nodes.some((el) => el.id === 'shift-sentinel')) w.__sentinelShifts++;
        const inRow = nodes.filter((el) => el.closest('[data-log-filters]'));
        if (inRow.length) w.__filterShifts.push({ value: entry.value, nodes: inRow.map((el) => el.outerHTML.slice(0, 80)) });
      }
    }).observe({ type: 'layout-shift', buffered: true });
  });
}

/**
 * Move a block outside the filter row and wait until the observer reports
 * it. A reported sentinel proves the observer is live and delivering, and
 * since shifts are reported in order, that every shift before it is in. It
 * moves again until reported, because Chrome reports no shift until the page
 * has painted for a while.
 */
async function sentinelShift(page: Page) {
  const seen = await page.evaluate(() => (window as unknown as ShiftWindow).__sentinelShifts);
  await expect.poll(async () => {
    await page.evaluate(() => {
      let el = document.getElementById('shift-sentinel');
      if (!el) {
        el = document.createElement('div');
        el.id = 'shift-sentinel';
        el.style.cssText = 'position:absolute;left:0;top:0;width:48px;height:48px;background:gray;z-index:9999';
        document.body.appendChild(el);
      }
      el.style.top = el.style.top === '0px' ? '64px' : '0px';
    });
    await nextFrames(page);
    return page.evaluate(() => (window as unknown as ShiftWindow).__sentinelShifts);
  }, { intervals: [100], timeout: 10_000 }).toBeGreaterThan(seen);
}

/** Position and size of each control in the filter row. */
async function filterBoxes(page: Page) {
  return page.locator('[data-log-filters]').evaluate((row) =>
    [...row.querySelectorAll('button, select, input')].map((el) => {
      const r = el.getBoundingClientRect();
      return { name: el.getAttribute('aria-label') || el.closest('label')?.textContent?.trim().split(/\s/)[0] || el.textContent?.trim(), x: Math.round(r.x), y: Math.round(r.y), w: Math.round(r.width) };
    }));
}

/** Wait two frames, so a shift from the last update has been reported. */
async function nextFrames(page: Page) {
  await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
}

async function openLogs(page: Page) {
  await setupVaultMockApi(page, { activity: history() });
  await page.goto('/#/logs');
  const box = page.getByRole('region', { name: 'Log console' });
  await expect(box.locator('[data-entry-id]').first()).toBeVisible();
  // The whole history is in: the deleted Jobs have joined the Job filter.
  await expect(box.locator('[data-end-marker]')).toBeAttached();
  return box;
}

test.describe('Logs filters (#931)', () => {
  test('the filter row does not shift after the history loads', async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 });
    await watchFilterRowShifts(page);
    // Hold the older history until the first page has painted, so it lands
    // on a settled row, as it does on a real server.
    let release: () => void = () => {};
    const released = new Promise<void>((r) => { release = r; });
    let held = 0;
    // After the mock, so this route runs first.
    await setupVaultMockApi(page, { activity: history() });
    await page.route('**/api/v1/activity?**', async (route) => {
      if (!new URL(route.request().url()).searchParams.get('before_id')) return route.fallback();
      held++;
      await released;
      return route.fallback();
    });
    await page.goto('/#/logs');
    const box = page.getByRole('region', { name: 'Log console' });
    await expect(box.locator('[data-entry-id]').first()).toBeVisible();
    const job = page.getByRole('combobox', { name: 'Job' });
    await expect(job.locator('optgroup[label="Current Jobs"] option')).toHaveCount(CURRENT.length);
    await expect.poll(() => held).toBe(1);
    // The observer is live and reporting before the history is released.
    await sentinelShift(page);
    const before = await filterBoxes(page);
    release();
    await expect(box.locator('[data-end-marker]')).toBeAttached();
    await expect(job.locator('optgroup[label="Deleted Jobs"] option')).toHaveCount(DELETED.length);
    // A shift reported after the history landed: any shift it caused is in.
    await sentinelShift(page);
    const shifts = await page.evaluate(() => (window as unknown as ShiftWindow).__filterShifts);
    expect(shifts).toEqual([]);
    // The same, by geometry, which holds even when Chrome leaves a shift
    // unreported: every control is where it was.
    expect(await filterBoxes(page)).toEqual(before);
  });

  test('groups current and deleted Jobs, and a deleted Job still filters', async ({ page }) => {
    await openLogs(page);
    const job = page.getByRole('combobox', { name: 'Job' });
    await expect(job.locator('optgroup[label="Current Jobs"] option')).toHaveText([...CURRENT].sort());
    await expect(job.locator('optgroup[label="Deleted Jobs"] option')).toHaveText([...DELETED].sort());
    await job.selectOption('Old Flash');
    await expect(page).toHaveURL(/job=Old\+Flash/);
    const box = page.getByRole('region', { name: 'Log console' });
    // Only Old Flash rows (ids 2, 5, … 209) are left.
    await expect(box.locator('[data-entry-id]').first()).toHaveAttribute('data-entry-id', '209');
    const ids = await box.locator('[data-entry-id]').evaluateAll((rows) => rows.map((r) => Number(r.getAttribute('data-entry-id'))));
    expect(ids.length).toBeGreaterThan(0);
    expect(ids.every((id) => id <= 210 && id % 3 === 2)).toBe(true);
  });

  test('Problems is a button only, and an old level=problems link still filters', async ({ page }) => {
    await setupVaultMockApi(page, { activity: history() });
    await page.goto('/#/logs?level=problems');
    const box = page.getByRole('region', { name: 'Log console' });
    await expect(box.locator('[data-entry-id]').first()).toBeVisible();
    await expect(page.getByRole('combobox', { name: 'Level' }).locator('option')).toHaveText(['All', 'Error', 'Warn', 'Info']);
    await expect(page.getByRole('combobox', { name: 'Level' })).toHaveValue('');
    await expect(page.getByRole('button', { name: 'Problems' })).toHaveAttribute('aria-pressed', 'true');
    await expect(box.locator('[data-entry-id] [title="info"]')).toHaveCount(0);
    await expect(box.locator('[data-entry-id] [title="warn"]').first()).toBeVisible();
  });
});
