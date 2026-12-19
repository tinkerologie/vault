import { test, expect } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';

// Each Anomaly says why it got its severity, the panel shows labelled fields,
// and the Dismiss / Mark expected legend is visible before any row is
// selected, on desktop and phone widths (#921).
const ANOMALIES = [
  {
    id: 2, scope_kind: 'job', scope_id: 1, detector: 'duration_drift', metric: 'duration_seconds',
    summary: '"Docker & Appdata" backup duration increased by 33%.', severity: 'critical', state: 'open',
    observed: 265, expected: 199, deviation: 4.42,
    details: '{"growth_factor":1.33,"k":3.5,"peak_k":3.5,"peak_rule":"mad_z","peak_z":7.42,"rule":"mad_z","sensitivity":"balanced","window_size":20,"z_score":4.42}',
    first_seen_at: '2026-10-05T02:00:00Z', last_seen_at: '2026-10-06T02:00:00Z',
  },
  {
    id: 14, scope_kind: 'job', scope_id: 1, detector: 'size_drift', metric: 'total_bytes',
    summary: '"Docker & Appdata" backup size increased by 916%.', severity: 'warning', state: 'open',
    observed: 10905190400, expected: 1073741824, deviation: 6.97,
    details: '{"growth_factor":10.16,"k":3.5,"rule":"mad_z","sensitivity":"balanced","window_size":20,"z_score":6.97}',
    first_seen_at: '2026-10-04T02:00:00Z', last_seen_at: '2026-10-04T02:00:00Z',
  },
];

const SHOTS = process.env.ANOMALY_SHOTS_DIR;

for (const viewport of [{ name: '1440', width: 1440, height: 900 }, { name: '390', width: 390, height: 844 }]) {
  test(`Anomalies explain severity and row actions at ${viewport.name}px`, async ({ page }) => {
    await page.setViewportSize({ width: viewport.width, height: viewport.height });
    await setupVaultMockApi(page, { anomalies: ANOMALIES });
    await page.goto('/#/anomalies');
    const main = page.getByRole('main');

    const legend = main.getByTestId('anomaly-actions-legend');
    await expect(legend).toBeVisible();
    await expect(legend).toContainText('Dismiss clears this alert once.');
    await expect(legend).toContainText("Mark expected teaches Vault this level is normal, so similar runs aren't flagged.");

    await expect(main.getByText('Critical: an earlier run reached 7.42× the usual variation for this job (Critical starts at 7×). Latest run: 4.42×.')).toBeVisible();
    await expect(main.getByText('Warning: 6.97× the usual variation for this job (Warning starts above 3.5×, Critical at 7×).')).toBeVisible();
    await expect(main.getByText('duration_drift')).toHaveCount(0);

    const dismiss = main.getByRole('button', { name: /^Dismiss: .*backup duration/ });
    await expect(dismiss).toHaveAttribute('title', 'Dismiss: clear this alert once');

    if (SHOTS) await page.screenshot({ path: `${SHOTS}/anomalies-${viewport.name}.png`, fullPage: true });

    await main.getByRole('button', { name: /^"Docker & Appdata" backup duration/ }).click();
    const panel = page.locator('#anomaly-detail-2');
    await expect(panel.getByText('Variation score', { exact: true })).toBeVisible();
    await expect(panel.getByText('4.42 (Warning above 3.5, Critical at 7)')).toBeVisible();
    await expect(panel.getByText('7.42 (an earlier run)')).toBeVisible();
    if (SHOTS) await page.screenshot({ path: `${SHOTS}/anomalies-detail-${viewport.name}.png`, fullPage: true });
  });
}
