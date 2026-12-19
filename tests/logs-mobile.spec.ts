import { test, expect, type Page } from '@playwright/test';
import { createMockActivity, mockRunLogEntries, setupVaultMockApi } from './mocks/vault-api';

// Logs on a phone (#923): Wrap defaults from the screen width, the choice is
// remembered, and Copy and Export fold into the ⋮ menu so the actions take
// one row and the console starts higher.

// The longest lines are the ones that name the item, so the fixture adds a
// run whose lines are as long as the daemon's phase lines.
function phoneFixture() {
  const base = createMockActivity();
  base.runLogs[901] = [
    ...base.runLogs[901],
    ...mockRunLogEntries(901, 100, '2026-10-06T12:05:00Z', [
      { message: 'Phase verify completed for windows-11-workstation in 12.4s (4 file(s) checked, 0 mismatches)' },
      { message: 'Verified windows-11-workstation (vm): 4 file(s) checked against the manifest, all match' },
      { message: 'Phase stage completed for windows-11-workstation in 41.9s, 18.2 GiB staged to the destination' },
    ]),
  ];
  return base;
}

/** Message spans in the render window whose text is cut off. */
async function truncatedMessages(page: Page) {
  return page.locator('[data-entry-id] [data-log-message]').evaluateAll((spans) =>
    spans.filter((s) => s.scrollWidth > s.clientWidth + 1).map((s) => s.getAttribute('title')));
}

async function openLogs(page: Page) {
  await setupVaultMockApi(page, phoneFixture());
  await page.goto('/#/logs');
  await expect(page.getByRole('heading', { name: 'Logs' })).toBeVisible();
  await expect(page.locator('[data-entry-id]').first()).toBeVisible();
  await expect(page.getByText(/Phase stage completed/).first()).toBeVisible();
}

test.describe('Logs at 390 px (#923)', () => {
  test.use({ viewport: { width: 390, height: 844 } });

  test('wraps by default, so no message in the render window is cut off', async ({ page }) => {
    await openLogs(page);
    const wrap = page.getByRole('button', { name: /^Wrap/ });
    await expect(wrap).toHaveAttribute('aria-pressed', 'true');
    expect(await truncatedMessages(page)).toEqual([]);

    // The check means something: with Wrap off the long lines are cut.
    await wrap.click();
    await expect(wrap).toHaveAttribute('aria-pressed', 'false');
    expect((await truncatedMessages(page)).length).toBeGreaterThan(0);
  });

  test('remembers Wrap off across a reload and a new visit', async ({ page }) => {
    await openLogs(page);
    const wrap = page.getByRole('button', { name: /^Wrap/ });
    await wrap.click();
    await expect(wrap).toHaveAttribute('aria-pressed', 'false');

    await page.reload();
    await expect(page.getByRole('button', { name: /^Wrap/ })).toHaveAttribute('aria-pressed', 'false');

    await page.goto('/#/');
    await page.goto('/#/logs');
    await expect(page.getByRole('button', { name: /^Wrap/ })).toHaveAttribute('aria-pressed', 'false');
  });

  test('puts the actions on one row and starts the console at least 40 px higher', async ({ page }) => {
    await openLogs(page);
    const group = page.getByRole('group', { name: 'Log actions' });
    const toggles = await group.getByRole('button').evaluateAll((els) =>
      els.filter((el) => el.getClientRects().length > 0).map((el) => {
        const r = el.getBoundingClientRect();
        return { top: r.top, bottom: r.bottom, right: r.right };
      }));
    expect(toggles.length).toBe(4); // Wrap, Collapse, Details, ⋮
    // One row: every button overlaps every other vertically.
    expect(Math.max(...toggles.map((t) => t.top))).toBeLessThan(Math.min(...toggles.map((t) => t.bottom)));
    for (const t of toggles) expect(t.right).toBeLessThanOrEqual(390);

    await expect(page.getByTitle('Copy all filtered logs')).toHaveCount(0);
    await expect(page.getByTitle('Export logs')).toHaveCount(0);

    // Measured on the live daemon before #923: the first log row at y = 345.
    const first = await page.locator('[data-entry-id]').first().boundingBox();
    expect(first!.y).toBeLessThanOrEqual(345 - 40);
  });

  test('copies and exports the filtered lines from the ⋮ menu', async ({ page, context }) => {
    await context.grantPermissions(['clipboard-read', 'clipboard-write']);
    await openLogs(page);
    const more = page.getByRole('button', { name: 'More log actions' });

    await more.click();
    await page.getByRole('menuitem', { name: 'Copy all' }).click();
    await expect(page.getByRole('menu')).toHaveCount(0);
    await expect(page.getByText(/^Copied \d+ lines?$/)).toBeVisible();
    const copied = await page.evaluate(() => navigator.clipboard.readText());
    expect(copied).toContain('Phase stage completed for windows-11-workstation');

    await more.click();
    const download = page.waitForEvent('download');
    await page.getByRole('menuitem', { name: 'Export' }).click();
    expect((await download).suggestedFilename()).toMatch(/^vault-logs-\d{4}-\d{2}-\d{2}\.log$/);

    // Nothing to copy or export once a search matches no line.
    await page.getByRole('button', { name: /^Filters/ }).click();
    await page.getByPlaceholder(/filter logs/i).fill('no line says this');
    await more.click();
    await expect(page.getByRole('menuitem', { name: 'Copy all' })).toBeDisabled();
    await expect(page.getByRole('menuitem', { name: 'Export' })).toBeDisabled();
  });
});

test.describe('Logs at 1440 px (#923)', () => {
  test.use({ viewport: { width: 1440, height: 900 } });

  test('leaves Wrap off and keeps Copy and Export as buttons', async ({ page }) => {
    await openLogs(page);
    await expect(page.getByRole('button', { name: 'Wrap: off' })).toHaveAttribute('aria-pressed', 'false');
    await expect(page.getByTitle('Copy all filtered logs')).toBeVisible();
    await expect(page.getByTitle('Export logs')).toBeVisible();
    await page.getByRole('button', { name: 'More log actions' }).click();
    await expect(page.getByRole('menuitem')).toHaveText([/Purge all logs/]);
  });

  test('remembers Wrap on across a reload', async ({ page }) => {
    await openLogs(page);
    await page.getByRole('button', { name: 'Wrap: off' }).click();
    await page.reload();
    await expect(page.getByRole('button', { name: 'Wrap: on' })).toHaveAttribute('aria-pressed', 'true');
  });
});
