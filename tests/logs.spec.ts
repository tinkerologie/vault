import { test, expect } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';

test.describe('Activity Logs & Run Log Viewer', () => {
  test.beforeEach(async ({ page }) => {
    await setupVaultMockApi(page);
  });

  // The console used bg-surface-1, which is not a Vault token, so it had no fill (#881).
  test('gives the log console a sunken fill', async ({ page }) => {
    await page.goto('/#/logs');
    const consoleBox = page.locator('.console-scroll');
    await expect(consoleBox).toBeVisible();
    expect(await consoleBox.evaluate((el) => getComputedStyle(el).backgroundColor)).not.toBe('rgba(0, 0, 0, 0)');
  });

  test('renders log entries and applies level and search filters', async ({ page }) => {
    await page.goto('/#/logs');

    await expect(page.getByRole('heading', { name: 'Logs' })).toBeVisible();

    // Verify initial log messages from mock are rendered
    await expect(page.getByText('Docker & Appdata').first()).toBeVisible();
    await expect(page.getByText('Storage capacity above 75%').first()).toBeVisible();

    // Filter by Level: Error
    const levelSelect = page.locator('label', { hasText: 'Level' }).locator('select');
    await expect(levelSelect).toBeVisible();
    await levelSelect.selectOption({ label: 'Error' });

    // Error entry visible, info/warn hidden
    await expect(page.getByText('Failed to reach remote endpoint')).toBeVisible();
    await expect(page.getByText('Storage capacity above 75%')).toHaveCount(0);

    // Reset Level to All
    await levelSelect.selectOption({ label: 'All' });
    await expect(page.getByText('Storage capacity above 75%')).toBeVisible();

    // Search filter
    const searchInput = page.getByPlaceholder(/filter logs/i);
    await searchInput.fill('remote endpoint');
    await expect(page.getByText('Failed to reach remote endpoint')).toBeVisible();
    await expect(page.getByText('Docker & Appdata')).toHaveCount(0);

    await searchInput.fill('');
    await expect(page.getByText('Docker & Appdata').first()).toBeVisible();
  });

  test('toggles line wrapping and metadata details', async ({ page }) => {
    await page.goto('/#/logs');

    // Toggle Wrap
    const wrapBtn = page.getByRole('button', { name: /wrap:/i });
    await expect(wrapBtn).toBeVisible();
    await wrapBtn.click();
    await expect(page.getByRole('button', { name: 'Wrap: on' })).toBeVisible();

    // Toggle Details
    const detailsBtn = page.getByRole('button', { name: /details:/i });
    await expect(detailsBtn).toBeVisible();
    await detailsBtn.click();
    await expect(page.getByRole('button', { name: 'Details: on' })).toBeVisible();
  });

  test('active view toggles are a quiet tint, not a solid amber fill (#888)', async ({ page }) => {
    await page.goto('/#/logs');
    const solidVault = await page.evaluate(() => {
      const probe = document.createElement('div');
      probe.style.backgroundColor = 'var(--color-vault)';
      document.body.append(probe);
      const bg = getComputedStyle(probe).backgroundColor;
      probe.remove();
      return bg;
    });
    expect(solidVault).toBe('rgb(184, 92, 0)');

    for (const name of ['Wrap', 'Collapse', 'Details']) {
      const toggle = page.getByRole('button', { name: new RegExp(`^${name}:`) });
      if (await toggle.getAttribute('aria-pressed') !== 'true') await toggle.click();
      const on = page.getByRole('button', { name: `${name}: on` });
      await expect(on).toHaveAttribute('aria-pressed', 'true');
      const bg = await on.evaluate((el) => getComputedStyle(el).backgroundColor);
      expect(bg, `${name} active background`).not.toBe(solidVault);
      await on.click();
      await expect(page.getByRole('button', { name: `${name}: off` })).toHaveAttribute('aria-pressed', 'false');
    }
  });

  test('supports purging logs with confirmation dialog', async ({ page }) => {
    await page.goto('/#/logs');

    await page.getByRole('button', { name: 'More log actions' }).click();
    const purgeBtn = page.getByRole('menuitem', { name: /purge/i });
    await expect(purgeBtn).toBeVisible();
    // The count is one GET /activity/count, not a page-through of the log (#888).
    const activityReads: string[] = [];
    page.on('request', (r) => {
      if (r.method() === 'GET' && /\/activity(\/count)?(\?|$)/.test(r.url())) activityReads.push(new URL(r.url()).pathname + new URL(r.url()).search);
    });
    await purgeBtn.click();

    // Confirm dialog appears
    const confirmModal = page.getByRole('dialog');
    await expect(confirmModal).toBeVisible();

    // Typed confirmation with the entry count (#888)
    await expect(confirmModal).toContainText('All 5 activity log entries are permanently deleted.');
    expect(activityReads).toEqual(['/api/v1/activity/count']);
    const confirmBtn = confirmModal.getByRole('button', { name: /purge all/i });
    await expect(confirmBtn).toBeDisabled();
    await confirmModal.getByLabel('Type PURGE to confirm').fill('PURGE');
    await confirmBtn.click();

    // Logs are cleared
    await expect(page.getByText('No logs', { exact: true })).toBeVisible();
  });

  test('renders initial rows and remains responsive while older page is pending (#454)', async ({ page }) => {
    // Generate 60 activity rows to exercise pagination (default batch is 30)
    const rows = Array.from({ length: 60 }, (_, i) => {
      const id = 60 - i;
      return {
        id,
        level: 'info',
        category: 'backup',
        message: `Activity entry #${id}`,
        details: null,
        created_at: new Date(Date.UTC(2026, 7, 21, 15, 0, 0) + id * 1000).toISOString(),
      };
    });

    let releaseGate: () => void = () => {};
    const gateHeld = new Promise<void>(resolve => { releaseGate = resolve; });
    let olderCalls = 0;
    let gateReleased = false;

    // Route-specific override registered after shared mock
    await page.route('**/api/v1/activity*', async route => {
      if (route.request().method() !== 'GET') {
        return route.fallback();
      }
      const url = new URL(route.request().url());
      const beforeIdStr = url.searchParams.get('before_id');
      const beforeId = beforeIdStr ? parseInt(beforeIdStr, 10) : 0;
      const limit = parseInt(url.searchParams.get('limit') || '30', 10);
      const category = url.searchParams.get('category') || '';

      if (beforeId > 0) {
        olderCalls++;
        if (!gateReleased) {
          await gateHeld;
        }
      }

      let filtered = rows;
      if (category) filtered = filtered.filter(r => r.category === category);
      if (beforeId > 0) filtered = filtered.filter(r => r.id < beforeId);
      filtered.sort((a, b) => new Date(b.created_at).getTime() - new Date(a.created_at).getTime() || b.id - a.id);
      const pageRows = filtered.slice(0, limit);

      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(pageRows),
      });
    });

    await page.goto('/#/logs');

    // Initial rows render in the Log console region
    const logConsole = page.getByRole('region', { name: 'Log console' });
    await expect(logConsole.locator('[data-entry-id="60"]')).toBeVisible();

    // "Loading logs..." spinner disappears
    await expect(page.getByText('Loading logs...')).toHaveCount(0);

    // Search input remains interactive while older-page request is held
    const searchInput = page.getByPlaceholder(/filter logs/i);
    await expect(searchInput).toBeVisible();
    await searchInput.fill('Entry #60');
    await expect(searchInput).toHaveValue('Entry #60');
    await searchInput.fill('');

    // Release the gate
    gateReleased = true;
    releaseGate();

    // Older rows load and older entries become visible
    await expect(logConsole.locator('[data-entry-id="1"]')).toBeVisible();

    // Request count remains bounded
    expect(olderCalls).toBeGreaterThanOrEqual(1);
    expect(olderCalls).toBeLessThanOrEqual(5);
  });
});

test.describe('Logs render window (#507)', () => {
  test.beforeEach(async ({ page }) => {
    await setupVaultMockApi(page);
  });

  test('renders only the newest rows and grows the window on scroll', async ({ page }) => {
    // 1,500 distinct lines, so nothing collapses into one row.
    const all = Array.from({ length: 1500 }, (_, i) => {
      const id = 1500 - i;
      return {
        id,
        level: 'info',
        category: 'backup',
        message: `Window entry ${id}`,
        details: null,
        created_at: new Date(Date.UTC(2026, 7, 21, 15, 0, 0) + id * 1000).toISOString(),
      };
    });
    await page.route('**/api/v1/activity*', async (route) => {
      if (route.request().method() !== 'GET') return route.fallback();
      const url = new URL(route.request().url());
      const beforeId = parseInt(url.searchParams.get('before_id') || '0', 10);
      const limit = parseInt(url.searchParams.get('limit') || '30', 10);
      const rows = all.filter((r) => !beforeId || r.id < beforeId).slice(0, limit);
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(rows) });
    });

    await page.goto('/#/logs');
    const consoleBox = page.getByRole('region', { name: 'Log console' });
    await expect(consoleBox.locator('[data-entry-id="1500"]')).toBeVisible();
    const rendered = () => consoleBox.locator('[data-entry-id]').count();
    // The background full-history load fills the store; the window stays at
    // the newest 200 rows however much is loaded. All lines fall on one day,
    // so that is one date separator plus 199 log lines.
    await expect.poll(rendered, { timeout: 15000 }).toBe(199);
    await expect(page.getByText('— End of logs —')).toHaveCount(0);

    // Scrolling to the bottom of the rendered rows renders the next slice.
    await consoleBox.evaluate((el) => { el.scrollTop = el.scrollHeight; el.dispatchEvent(new Event('scroll')); });
    await expect.poll(rendered).toBe(399);

    // Further down, the window slides instead of growing: it stays capped at
    // 600 rows, drops the newest rows above the viewport, and keeps the line
    // being read in place while it does.
    for (let i = 0; i < 3; i++) {
      const before = await consoleBox.evaluate((el) => {
        el.scrollTop = el.scrollHeight;
        const box = el.getBoundingClientRect();
        const row = [...el.querySelectorAll('[data-entry-id]')].find((r) => r.getBoundingClientRect().top >= box.top) as HTMLElement;
        const top = row.getBoundingClientRect().top - box.top;
        el.dispatchEvent(new Event('scroll'));
        return { id: row.dataset.entryId, top };
      });
      // Poll until the slide and its compensation settle, then hold the
      // reading position to within 2 px.
      await expect.poll(async () => {
        const after = await consoleBox.evaluate((el, id) => {
          const row = el.querySelector(`[data-entry-id="${id}"]`) as HTMLElement;
          return row ? row.getBoundingClientRect().top - el.getBoundingClientRect().top : null;
        }, before.id);
        return after === null ? Infinity : Math.abs(after - before.top);
      }).toBeLessThan(2);
      expect(await rendered()).toBeLessThanOrEqual(600);
    }
    await expect(consoleBox.locator('[data-entry-id="1500"]')).toHaveCount(0);

    // "Jump to oldest" renders only the oldest rows, ending at the marker.
    await page.getByRole('button', { name: 'Jump to oldest log' }).click();
    await expect(consoleBox.locator('[data-entry-id="1"]')).toBeAttached();
    await expect(page.getByText('— End of logs —')).toBeVisible();
    expect(await rendered()).toBe(200);
    await expect(consoleBox.locator('[data-entry-id="1500"]')).toHaveCount(0);

    // Scrolling up from there renders newer rows above, keeping the reader's
    // line in place, and does not count as reaching the live edge.
    // Note the topmost rendered row and its position at the top of the
    // console, then trigger the upward growth.
    const before = await consoleBox.evaluate((el) => {
      el.scrollTop = 0;
      const row = el.querySelector('[data-entry-id]') as HTMLElement;
      const top = row.getBoundingClientRect().top - el.getBoundingClientRect().top;
      el.dispatchEvent(new Event('scroll'));
      return { id: row.dataset.entryId, top };
    });
    await expect.poll(rendered).toBe(400);
    const after = await consoleBox.evaluate((el, id) => {
      const row = el.querySelector(`[data-entry-id="${id}"]`) as HTMLElement;
      return row.getBoundingClientRect().top - el.getBoundingClientRect().top;
    }, before.id);
    expect(Math.abs(after - before.top)).toBeLessThan(2);
    await expect(page.getByRole('button', { name: 'Jump to present' })).toBeVisible();

    // "Jump to present" returns to the newest 200 rows.
    await page.getByRole('button', { name: 'Jump to present' }).click();
    await expect(consoleBox.locator('[data-entry-id="1500"]')).toBeVisible();
    await expect.poll(rendered).toBe(199);

    // Searching from deep in the history lands on the newest matches with a
    // fresh window, not at the old scroll depth.
    for (let i = 0; i < 2; i++) {
      await consoleBox.evaluate((el) => { el.scrollTop = el.scrollHeight; el.dispatchEvent(new Event('scroll')); });
      await page.waitForTimeout(150);
    }
    expect(await consoleBox.evaluate((el) => el.scrollTop)).toBeGreaterThan(0);
    await expect.poll(rendered).toBeGreaterThan(200); // the window really grew
    await page.getByPlaceholder(/filter logs/i).fill('Window entry');
    await expect.poll(() => consoleBox.evaluate((el) => el.scrollTop)).toBe(0);
    await expect(consoleBox.locator('[data-entry-id="1500"]')).toBeVisible();
    expect(await rendered()).toBeLessThanOrEqual(200);
  });

  test('short history: Jump to oldest only scrolls, and the top returns to the live edge', async ({ page }) => {
    const all = Array.from({ length: 120 }, (_, i) => {
      const id = 120 - i;
      return { id, level: 'info', category: 'backup', message: `Short entry ${id}`, details: null,
        created_at: new Date(Date.UTC(2026, 7, 21, 15, 0, 0) + id * 1000).toISOString() };
    });
    await page.route('**/api/v1/activity*', async (route) => {
      if (route.request().method() !== 'GET') return route.fallback();
      const url = new URL(route.request().url());
      const beforeId = parseInt(url.searchParams.get('before_id') || '0', 10);
      const limit = parseInt(url.searchParams.get('limit') || '30', 10);
      const rows = all.filter((r) => !beforeId || r.id < beforeId).slice(0, limit);
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(rows) });
    });
    await page.goto('/#/logs');
    const consoleBox = page.getByRole('region', { name: 'Log console' });
    const rendered = () => consoleBox.locator('[data-entry-id]').count();
    await expect.poll(rendered, { timeout: 15000 }).toBe(120); // all fit in the window

    // Everything is rendered, so Jump to oldest just scrolls to the end.
    await page.getByRole('button', { name: 'Jump to oldest log' }).click();
    await expect.poll(() => consoleBox.evaluate((el) => el.scrollTop + el.clientHeight >= el.scrollHeight - 2)).toBe(true);
    await expect(page.getByText('— End of logs —')).toBeVisible();
    await expect(page.getByRole('button', { name: 'Jump to present' })).toBeVisible();
    expect(await rendered()).toBe(120);

    // Scrolling back to the top is the live edge again: follow resumes.
    await consoleBox.evaluate((el) => { el.scrollTop = 0; el.dispatchEvent(new Event('scroll')); });
    await expect(page.getByRole('button', { name: 'Jump to present' })).toHaveCount(0);
    expect(await rendered()).toBe(120);
  });

  test('grows over loaded rows while an older page is still loading', async ({ page }) => {
    const all = Array.from({ length: 3000 }, (_, i) => {
      const id = 3000 - i;
      return { id, level: 'info', category: 'backup', message: `Held entry ${id}`, details: null,
        created_at: new Date(Date.UTC(2026, 7, 21, 15, 0, 0) + id * 1000).toISOString() };
    });
    // The first background history page (a full 1,000 lines, so the store
    // knows there is more) is served; the next one is held open, keeping
    // store.loadingOlder set while ~1,000 loaded lines sit outside the window.
    let release: () => void = () => {};
    const held = new Promise<void>((resolve) => { release = resolve; });
    let backgroundPages = 0;
    await page.route('**/api/v1/activity*', async (route) => {
      if (route.request().method() !== 'GET') return route.fallback();
      const url = new URL(route.request().url());
      const beforeId = parseInt(url.searchParams.get('before_id') || '0', 10);
      const limit = parseInt(url.searchParams.get('limit') || '30', 10);
      if (limit >= 1000 && ++backgroundPages > 1) await held;
      const rows = all.filter((r) => !beforeId || r.id < beforeId).slice(0, limit);
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(rows) });
    });
    await page.goto('/#/logs');
    const consoleBox = page.getByRole('region', { name: 'Log console' });
    const rendered = () => consoleBox.locator('[data-entry-id]').count();
    await expect.poll(rendered, { timeout: 15000 }).toBe(199);

    await consoleBox.evaluate((el) => { el.scrollTop = el.scrollHeight; el.dispatchEvent(new Event('scroll')); });
    // Grew over the loaded rows although the next page is still pending.
    await expect.poll(() => backgroundPages).toBe(2);
    await expect.poll(rendered).toBe(399);

    // Upwards too: Jump to oldest (of what is loaded), then the top of that
    // window renders newer rows while the page is still pending.
    await page.getByRole('button', { name: 'Jump to oldest log' }).click();
    await expect.poll(rendered).toBe(200);
    await consoleBox.evaluate((el) => { el.scrollTop = 0; el.dispatchEvent(new Event('scroll')); });
    await expect.poll(rendered).toBe(400);
    expect(backgroundPages).toBe(2); // still held
    release();
  });
});

test.describe('Logs with history whose runs are gone', () => {
  const finished = (id: number, runId: number, extra: Record<string, unknown> = {}) => ({
    id, level: 'info', category: 'backup', message: `Backup finished ${runId}`,
    details: JSON.stringify({ run_id: runId, run_log: true, job_id: 1, job_name: 'Nightly' }),
    created_at: new Date(Date.UTC(2026, 9, 20, 12, 0, id)).toISOString(), ...extra,
  });

  test('loads with no failed requests and keeps their summary rows', async ({ page }) => {
    await setupVaultMockApi(page);
    await page.route('**/api/v1/activity*', (route) => route.fulfill({
      status: 200, contentType: 'application/json',
      body: JSON.stringify([finished(3, 30, { run_gone: true }), finished(2, 20, { run_gone: true }), finished(1, 10)]),
    }));
    const asked: string[] = [];
    await page.route(/\/api\/v1\/runs\/\d+\/logs/, (route) => {
      asked.push(new URL(route.request().url()).pathname);
      const live = route.request().url().includes('/runs/10/');
      return route.fulfill({
        status: live ? 200 : 404, contentType: 'application/json',
        body: JSON.stringify(live ? { run_id: 10, entries: [{ id: 1, run_id: 10, level: 'info', message: 'Live run line', ts: '2026-10-20T12:00:01Z' }], last_id: 1 } : { error: 'run not found' }),
      });
    });
    const failed: string[] = [];
    page.on('response', (r) => { if (r.status() >= 400) failed.push(`${r.status()} ${r.url()}`); });
    const consoleErrors: string[] = [];
    page.on('console', (m) => { if (m.type() === 'error') consoleErrors.push(m.text()); });

    await page.goto('/#/logs');
    const box = page.getByRole('region', { name: 'Log console' });
    await expect(box.getByText('Backup finished 30')).toBeVisible();
    await expect(box.getByText('Backup finished 20')).toBeVisible();
    await expect(box.getByText('Live run line')).toBeVisible();
    await expect(box.locator('[data-end-marker]')).toBeAttached();

    expect(failed).toEqual([]);
    expect(consoleErrors).toEqual([]);
    expect(asked).toEqual(['/api/v1/runs/10/logs']);
  });
});
