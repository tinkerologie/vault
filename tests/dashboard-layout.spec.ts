import { test, expect, type Page } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';
import { ALL_ITEM_KEYS, summary } from './helpers/backup-status';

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

  // #947: a tile's content can grow or shrink inside its packed rows (a
  // disclosure opening, data arriving); the grid must re-pack around it.
  const EXTRA = Array.from({ length: 24 }, (_, i) => `app-${String(i + 1).padStart(2, '0')}`);
  const MANY_PROTECTED = {
    extraContainers: EXTRA,
    // postgres stays unprotected, so the panel shows Needs protection and the
    // protected items sit behind their disclosure.
    healthSummary: summary([...ALL_ITEM_KEYS.filter((k) => k !== 'container:postgres'), ...EXTRA.map((n) => `container:${n}`)]),
  };

  /** Pairs of tiles whose boxes overlap by more than a pixel. */
  function overlaps(boxes: Box[]): string[] {
    const out: string[] = [];
    for (let i = 0; i < boxes.length; i++) {
      for (let j = i + 1; j < boxes.length; j++) {
        const a = boxes[i];
        const b = boxes[j];
        const w = Math.min(a.x + a.width, b.x + b.width) - Math.max(a.x, b.x);
        const h = Math.min(a.y + a.height, b.y + b.height) - Math.max(a.y, b.y);
        if (w > 1 && h > 1) out.push(`${a.id}×${b.id}`);
      }
    }
    return out;
  }

  /** The visible content of the tile overflows its packed box by this much. */
  const overflow = (page: Page, id: string) => page.locator(`.dash-tile[data-tile="${id}"]`).evaluate((el) => {
    const tile = el.getBoundingClientRect();
    const body = el.querySelector('.dash-tile-body')?.firstElementChild;
    return body ? Math.max(0, body.getBoundingClientRect().bottom - tile.bottom) : 0;
  });

  /** Waits until two reads of the tile boxes 150ms apart agree. */
  async function settled(page: Page) {
    let last = '';
    await expect.poll(async () => {
      const now = JSON.stringify(await tileBoxes(page));
      const same = now === last;
      last = now;
      return same;
    }, { intervals: [150] }).toBe(true);
  }

  /** Re-packs (measuring passes) the grid runs during `ms` of no interaction. */
  const repacksWhileIdle = (page: Page, ms: number) => page.locator('.dash-tile-grid').evaluate((grid, wait) => new Promise<number>((resolve) => {
    let passes = 0;
    const obs = new MutationObserver((records) => {
      // compact() adds and removes the class in one task: count the removals.
      passes += records.filter((r) => r.oldValue?.split(' ').includes('is-measuring')).length;
    });
    obs.observe(grid, { attributes: true, attributeFilter: ['class'], attributeOldValue: true });
    setTimeout(() => { obs.disconnect(); resolve(passes); }, wait);
  }), ms);

  for (const width of [1440, 1100]) {
    test(`at ${width}×900 expanding and collapsing Protected items re-packs the tiles below (#947)`, async ({ page }) => {
      await page.setViewportSize({ width, height: 900 });
      // Protection status above Recent activity and Backup jobs, as reported.
      await page.addInitScript(() => localStorage.setItem('vault:dash:layout:v1', JSON.stringify(
        ['health', 'protected', 'nextrun', 'lastbackup', 'protection', 'activity', 'jobs'])));
      await setupVaultMockApi(page, MANY_PROTECTED);
      await page.goto('/#/');
      const toggle = page.getByRole('button', { name: `Protected items (${ALL_ITEM_KEYS.length - 1 + EXTRA.length})` });
      await expect(toggle).toBeVisible();
      await expect(page.locator('.dash-tile[data-tile="protection"]')).not.toHaveAttribute('style', /--col: auto;/);
      await settled(page);

      const before = await tileBoxes(page);
      expect(overlaps(before)).toEqual([]);
      const prot = before.find((b) => b.id === 'protection');
      if (!prot) throw new Error('no protection tile');
      const below = before
        .filter((b) => b.y >= prot.y + prot.height - 1)
        .sort((a, b) => a.y - b.y)[0];
      if (!below) throw new Error('no tile below Protection status');

      await toggle.click();
      await expect(toggle).toHaveAttribute('aria-expanded', 'true');
      await expect(page.getByText('app-24')).toBeVisible();
      await expect.poll(async () => (await tileBoxes(page)).find((b) => b.id === below.id)!.y).toBeGreaterThan(below.y + 100);
      expect(overlaps(await tileBoxes(page))).toEqual([]);
      expect(await overflow(page, 'protection')).toBeLessThanOrEqual(1);
      await settled(page);
      expect(await repacksWhileIdle(page, 500), 'the re-pack settles').toBe(0);

      await toggle.click();
      await expect(toggle).toHaveAttribute('aria-expanded', 'false');
      await expect(page.getByText('app-24')).toHaveCount(0);
      await expect.poll(async () => Math.round((await tileBoxes(page)).find((b) => b.id === below.id)!.y)).toBe(Math.round(below.y));
      expect(overlaps(await tileBoxes(page))).toEqual([]);
      await settled(page);
      expect(await repacksWhileIdle(page, 500), 'the re-pack settles').toBe(0);
    });
  }
});
