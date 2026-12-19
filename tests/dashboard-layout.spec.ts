import { test, expect, type Page } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';

// Dashboard tile packing and phone rows (#920), against the mocked daemon with
// the default layout (no saved layout in localStorage).
type Box = { id: string; x: number; y: number; width: number; height: number };

const LONG_RUNS = Array.from({ length: 6 }, (_, i) => ({
  id: 700 + i,
  job_id: 1,
  job_name: i % 2 ? 'Daily Containers' : 'Home Assistant',
  status: 'completed',
  backup_type: 'full',
  started_at: new Date(Date.now() - i * 3_600_000).toISOString(),
  completed_at: new Date(Date.now() - i * 3_600_000 + 600_000).toISOString(),
  bytes_written: 1024,
  duration_seconds: 600,
  log: JSON.stringify(Array.from({ length: 12 }, (_, n) => ({ name: `container-${n}`, status: 'ok' }))),
}));

async function tileBoxes(page: Page): Promise<Box[]> {
  return page.locator('.dash-tile').evaluateAll((els) => els.map((el) => {
    const r = el.getBoundingClientRect();
    return { id: (el as HTMLElement).dataset.tile ?? '', x: r.x, y: r.y, width: r.width, height: r.height };
  }));
}

/** Longest stretch of [top, bottom] in the column at `x` that no tile covers. */
function longestEmpty(boxes: Box[], x: number, top: number, bottom: number): number {
  const covering = boxes
    .filter((b) => b.x <= x && x <= b.x + b.width && b.y < bottom && b.y + b.height > top)
    .map((b) => [Math.max(top, b.y), Math.min(bottom, b.y + b.height)])
    .sort((a, b) => a[0] - b[0]);
  let longest = 0;
  let cursor = top;
  for (const [start, end] of covering) {
    longest = Math.max(longest, start - cursor);
    cursor = Math.max(cursor, end);
  }
  return Math.max(longest, bottom - cursor);
}

test.describe('Dashboard tile packing (#920)', () => {
  test('at 1440×900 the default layout leaves no empty strip beside Recent Activity or Backup jobs', async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 });
    await setupVaultMockApi(page, { historyRuns: LONG_RUNS });
    await page.goto('/#/');
    const activity = page.locator('.dash-tile[data-tile="activity"]');
    const jobs = page.locator('.dash-tile[data-tile="jobs"]');
    await expect(activity).toBeVisible();
    await expect(jobs).toBeVisible();
    await expect(activity).toHaveAttribute('style', /--col: 1;/);
    await expect(jobs).toHaveAttribute('style', /--col: 7;/);

    const grid = await page.locator('.dash-tile-grid').boundingBox();
    if (!grid) throw new Error('no grid');
    const boxes = await tileBoxes(page);
    const colWidth = (grid.width - 11 * 12) / 12;
    const centres = Array.from({ length: 12 }, (_, c) => grid.x + c * (colWidth + 12) + colWidth / 2);
    for (const id of ['activity', 'jobs']) {
      const tile = boxes.find((b) => b.id === id);
      if (!tile) throw new Error(`no ${id} tile`);
      for (const x of centres.filter((cx) => cx < tile.x || cx > tile.x + tile.width)) {
        expect(longestEmpty(boxes, x, tile.y, tile.y + tile.height), `${id}: column at x=${Math.round(x)}`).toBeLessThanOrEqual(32);
      }
    }
  });

  test('narrowing to 390px clears the packed positions so the tiles stack', async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 });
    await setupVaultMockApi(page);
    await page.goto('/#/');
    await expect(page.locator('.dash-tile[data-tile="activity"]')).toHaveAttribute('style', /--col: 1;/);
    await page.setViewportSize({ width: 390, height: 844 });
    await expect(page.locator('.dash-tile[data-tile="activity"]')).toHaveAttribute('style', /--col: auto;/);
    for (const style of await page.locator('.dash-tile').evaluateAll((els) => els.map((el) => el.getAttribute('style')))) {
      expect(style).toContain('--col: auto;');
    }
  });

  test('at 390px job names keep their width: time in the meta line, buttons under the name', async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 });
    await setupVaultMockApi(page, { historyRuns: LONG_RUNS });
    await page.goto('/#/');
    const activity = page.locator('.dash-tile[data-tile="activity"]');
    await expect(activity.locator('[data-run-name]').first()).toBeVisible();
    const clipped = (sel: string) => page.locator(sel).evaluateAll((els) =>
      els.filter((el) => el.scrollWidth > el.clientWidth + 1).map((el) => el.textContent));
    expect(await clipped('[data-run-name]')).toEqual([]);
    expect(await clipped('[data-job-name]')).toEqual([]);
    await expect(activity.locator('[data-run-meta] time').first()).toHaveAttribute('title', /20\d\d/);
  });
});
