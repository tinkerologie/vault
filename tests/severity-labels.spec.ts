import { test, expect } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';

// Severity and ratings never rely on colour or dots alone (#884).

const anomaly = (id: number, severity: string) => ({
  id, scope_kind: 'job', scope_id: 1, summary: `Backup size spike ${id}`, detector: 'size', severity, state: 'open',
  metric: 'size_bytes', observed: 2, expected: 1, deviation: 3, details: '{}', first_seen_at: '2026-10-05T02:00:00Z',
});

for (const viewport of [{ width: 1280, height: 800 }, { width: 375, height: 812 }]) {
  test(`each Anomalies row names its severity in visible text at ${viewport.width}px`, async ({ page }) => {
    await page.setViewportSize(viewport);
    await setupVaultMockApi(page, { anomalies: [anomaly(3, 'critical'), anomaly(2, 'warning'), anomaly(1, 'info')] });
    await page.goto('/#/anomalies');
    const main = page.getByRole('main');
    for (const [id, label] of [[3, 'Critical'], [2, 'Warning'], [1, 'Info']] as const) {
      const row = main.getByRole('checkbox', { name: `Select anomaly ${id}` }).locator('xpath=ancestor::div[1]');
      const badge = row.locator('[data-severity]').filter({ visible: true });
      await expect(badge).toHaveCount(1);
      await expect(badge).toHaveText(label);
    }
    // No row shows the old "⚠ 1" count pill.
    await expect(main.getByText(/^\s*1\s*$/)).toHaveCount(0);
  });
}

test('Compression Guide Speed and Ratio cells read "X out of 5"', async ({ page }) => {
  await setupVaultMockApi(page);
  await page.goto('/#/settings/reference');
  const table = page.getByRole('table').filter({ has: page.getByRole('columnheader', { name: 'Ratio' }) });
  const rows = table.getByRole('row');
  await expect(rows).toHaveCount(4);
  for (const row of (await rows.all()).slice(1)) {
    const cells = row.getByRole('cell');
    for (const i of [1, 2]) {
      await expect(cells.nth(i)).toHaveAccessibleName(/^[0-5] out of 5$/);
    }
  }
});
