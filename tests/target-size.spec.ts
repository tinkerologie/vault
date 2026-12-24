import { test, expect, type Page } from '@playwright/test';
import { setupVaultMockApi, type VaultMockOptions } from './mocks/vault-api';
import { ALL_ITEM_KEYS, run, summary } from './helpers/backup-status';
import { settleMotion } from './helpers/contrast';
import { smallTargets } from './helpers/target-size';

// Target-size sweep (WCAG 2.5.8, #530, #891): on a phone with touch, every
// visible interactive control on the main pages has an effective target of at
// least 24 × 24 px. axe's target-size rule (tests/mobile-nav.spec.ts) accepts a
// small control with enough space around it; this sweep does not, so a new
// control has to use .hit-target (or .hit-target-touch) from web/src/app.css.
// The measurement and its two exemptions are documented in helpers/target-size.ts.

test.use({ viewport: { width: 390, height: 844 }, hasTouch: true });

const json = (body: unknown) => ({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });
const h1 = (page: Page, name: string) => page.getByRole('heading', { level: 1, name, exact: true });

// postgres is ignored and ubuntu-vm is in no job, so the Dashboard shows both
// disclosures and Disaster Recovery lists an unprotected item.
const IGNORED = summary(ALL_ITEM_KEYS.filter((k) => !['container:postgres', 'vm:ubuntu-vm'].includes(k)), {
  ignored_keys: ['container:postgres'],
  total_items: 6,
});

const AT_RISK = {
  ...IGNORED,
  server_key_at_risk: true,
  no_offsite_copy: true,
  offsite_copy: { acknowledged: false, no_offsite_copy: true, offsite_restore_points: 0, read_only: false, retained_restore_points: 4 },
  drills_passing: 1,
  drills_failing: 0,
  last_drill_at: '2026-10-06T03:00:00Z',
};

const OFFSITE_ACKNOWLEDGED = {
  ...IGNORED,
  offsite_copy: { acknowledged: true, no_offsite_copy: false, offsite_restore_points: 0, read_only: false, retained_restore_points: 4 },
};

const PLAN = {
  can_recover: true,
  server_info: { vault_version: '2026.09.01' },
  steps: [
    { step: 1, title: 'Install Vault Plugin', description: 'Install Vault.', status: 'ready' },
    {
      step: 2, title: 'Restore Containers (2)', description: 'Restore all Docker container appdata from backup.', status: 'ready',
      items: [
        { name: 'plex', type: 'container', last_backup: '2026-10-06T02:15:00Z', storage_name: 'Local', size_bytes: 1024 ** 3, has_restore_point: true, out_of_date: false },
        { name: 'nextcloud', type: 'container', last_backup: '2026-10-06T02:15:00Z', storage_name: 'Local', size_bytes: 1024 ** 3, has_restore_point: true, out_of_date: false },
      ],
    },
  ],
  warnings: [],
};

interface Scenario {
  name: string;
  hash: string;
  heading: string;
  options?: VaultMockOptions;
  plan?: boolean;
  /** Opens disclosures so the controls inside them are swept too. */
  expand?: string[];
  /** Opens a dialog or wizard step so its controls are swept too. */
  prepare?: (page: Page) => Promise<void>;
  /** Controls from the #891 table, so the sweep is known to have reached them. */
  expected: { role: 'button' | 'link' | 'checkbox' | 'switch'; name: string | RegExp }[];
}

const SCENARIOS: Scenario[] = [
  {
    name: 'Dashboard',
    hash: '#/',
    heading: 'Dashboard',
    options: { healthSummary: IGNORED, historyRuns: [run(1, 'completed')] },
    expand: ['Protected items (5)', 'Ignored (1)'],
    expected: [
      { role: 'button', name: 'Hide 3-2-1 Backup Rule' },
      { role: 'link', name: 'View all →' },
      { role: 'link', name: '+ Add to Backup' },
      { role: 'button', name: 'Protected items (5)' },
      { role: 'button', name: 'Ignored (1)' },
    ],
  },
  {
    name: 'Jobs',
    hash: '#/jobs',
    heading: 'Backup Jobs',
    expected: [
      { role: 'checkbox', name: /^Select all/ },
      { role: 'checkbox', name: 'Select Docker & Appdata' },
      { role: 'button', name: 'Rename Docker & Appdata' },
    ],
  },
  {
    name: 'Storage',
    hash: '#/storage',
    heading: 'Storage Destinations',
    expected: [{ role: 'switch', name: 'Toggle database backup fan-out' }],
  },
  {
    name: 'Disaster Recovery, key and offsite warnings',
    hash: '#/recovery',
    heading: 'Disaster Recovery',
    options: { healthSummary: AT_RISK, historyRuns: [run(1, 'completed')] },
    plan: true,
    expand: ['Restore Containers (2)'],
    expected: [
      { role: 'link', name: 'Overview' },
      { role: 'link', name: 'Restore Drills' },
      { role: 'link', name: 'Drill settings' },
      { role: 'link', name: 'Download vault.key in Settings →' },
      { role: 'button', name: 'I keep a copy elsewhere' },
      { role: 'link', name: 'Configure backup jobs →' },
      { role: 'button', name: 'Restore Containers (2)' },
      { role: 'switch', name: 'Restore Drills' },
    ],
  },
  {
    name: 'Disaster Recovery, offsite warning acknowledged',
    hash: '#/recovery',
    heading: 'Disaster Recovery',
    options: { healthSummary: OFFSITE_ACKNOWLEDGED, historyRuns: [run(1, 'completed')] },
    expected: [{ role: 'button', name: 'Show the warning again' }],
  },
  {
    name: 'History',
    hash: '#/history',
    heading: 'Backup & Restore History',
    options: { historyRuns: [run(1, 'completed'), run(2, 'failed'), run(3, 'failed', 2)] },
    // Needs review lives behind "Filters & trends" (#919).
    prepare: async (page) => {
      await page.getByRole('button', { name: /^Filters & trends/ }).click();
    },
    expected: [
      { role: 'button', name: /^Filters & trends/ },
      { role: 'checkbox', name: 'Needs review' },
      { role: 'button', name: /^Select all needing review/ },
      { role: 'checkbox', name: 'Select run 2 for acknowledgement' },
    ],
  },
  {
    // The wizard's sticky footer and the Step 3 summary rows (#883, #886).
    name: 'Create Backup Job, Step 3',
    hash: '#/jobs',
    heading: 'Backup Jobs',
    prepare: async (page) => {
      await page.addInitScript(() => localStorage.setItem('vault.jobForm', 'steps'));
      await page.reload();
      await page.getByRole('button', { name: /new job/i }).click();
      const dialog = page.getByRole('dialog', { name: 'Create Backup Job' });
      await dialog.getByRole('button', { name: /Containers/i }).first().click();
      await dialog.getByRole('button', { name: /plex/i }).first().click();
      await dialog.getByRole('button', { name: 'Next', exact: true }).click();
      await dialog.locator('#storage').selectOption({ label: 'Local Array Backup (local)' });
      await dialog.getByRole('button', { name: 'Next', exact: true }).click();
      await expect(dialog.getByText('Step 3 of 4')).toBeVisible();
      // <summary> has no button role, so check the rows the sweep reaches here.
      for (const title of ['Retention Policy', 'Adaptive Backup']) await expect(dialog.locator('summary', { hasText: title })).toBeVisible();
      // Only an incremental or differential Job offers a scheduled full backup (#1019).
      await dialog.getByLabel('Backup Type').selectOption('incremental');
      await dialog.locator('summary', { hasText: 'Scheduled full backup' }).click();
      await expect(dialog.getByRole('checkbox', { name: 'Run a full backup on a schedule' })).toBeVisible();
    },
    expected: [
      { role: 'button', name: 'Back' },
      { role: 'button', name: 'Next' },
    ],
  },
  {
    // The Add Storage dialog's sticky footer (#883).
    name: 'Add Storage dialog',
    hash: '#/storage',
    heading: 'Storage Destinations',
    prepare: async (page) => {
      await page.getByRole('button', { name: /add storage/i }).click();
      await expect(page.getByRole('dialog', { name: 'Add Storage' })).toBeVisible();
    },
    expected: [
      { role: 'button', name: 'Test connection' },
      { role: 'button', name: 'Cancel' },
      { role: 'button', name: 'Add Storage' },
    ],
  },
  {
    // The header view toggles (#888), with short labels on a phone (#923).
    name: 'Logs',
    hash: '#/logs',
    heading: 'Logs',
    expected: [
      { role: 'button', name: 'Wrap' },
      { role: 'button', name: 'Collapse' },
      { role: 'button', name: 'Details' },
      { role: 'button', name: 'More log actions' },
    ],
  },
  {
    // An open anomaly's row and its actions (#884).
    name: 'Anomalies',
    hash: '#/anomalies',
    heading: 'Anomalies',
    expected: [
      { role: 'checkbox', name: 'Select all anomalies' },
      { role: 'button', name: /Unusual Backup Size Spike|size spike/i },
      { role: 'button', name: /^Dismiss: / },
      { role: 'button', name: /^Expected: / },
    ],
  },
  {
    name: 'Settings',
    hash: '#/settings',
    heading: 'Settings',
    expected: [{ role: 'link', name: 'Open Drill settings in Disaster Recovery' }],
  },
];

test.describe('target size at 390 px with touch (#891)', () => {
  test('touch emulation reports a coarse pointer', async ({ page }) => {
    await page.goto('/');
    expect(await page.evaluate(() => matchMedia('(pointer: coarse)').matches)).toBe(true);
  });

  for (const s of SCENARIOS) {
    test(`every control is at least 24 px: ${s.name}`, async ({ page }) => {
      await settleMotion(page);
      await setupVaultMockApi(page, s.options);
      if (s.plan) await page.route('**/api/v1/recovery/plan', (route) => route.fulfill(json(PLAN)));
      await page.goto(`/${s.hash}`);
      await expect(h1(page, s.heading)).toBeVisible();
      await page.waitForLoadState('networkidle');
      await s.prepare?.(page);
      for (const name of s.expand ?? []) {
        const toggle = page.getByRole('button', { name, exact: true });
        await toggle.click();
        await expect(toggle).toHaveAttribute('aria-expanded', 'true');
      }
      for (const { role, name } of s.expected) {
        await expect(page.getByRole(role, { name, exact: typeof name === 'string' }).first(), `${s.name}: ${name}`).toBeVisible();
      }
      expect(await smallTargets(page), `${s.name}: controls under 24 px`).toEqual([]);
    });
  }
});

// .hit-target-touch only grows a control on a coarse pointer, so a mouse
// user can still meet a tiny one. The Job wizard runs the sweep at desktop
// size with a fine pointer as well (Greptile on #903).
test.describe('target size at 1280 px with a mouse', () => {
  test.use({ viewport: { width: 1280, height: 800 }, hasTouch: false });

  test('mouse emulation reports a fine pointer', async ({ page }) => {
    await page.goto('/');
    expect(await page.evaluate(() => matchMedia('(pointer: fine)').matches)).toBe(true);
  });

  for (const s of SCENARIOS.filter((x) => x.name === 'Create Backup Job, Step 3')) {
    test(`every control is at least 24 px: ${s.name}`, async ({ page }) => {
      await settleMotion(page);
      await setupVaultMockApi(page, s.options);
      await page.goto(`/${s.hash}`);
      await expect(h1(page, s.heading)).toBeVisible();
      await page.waitForLoadState('networkidle');
      await s.prepare?.(page);
      await expect(page.getByRole('button', { name: 'Switch to full form' })).toBeVisible();
      expect(await smallTargets(page), `${s.name}: controls under 24 px`).toEqual([]);
    });
  }
});

test.describe('the sweep itself (#891)', () => {
  // A fixture page, so each rule is shown to catch, or let through, one control.
  async function fixture(page: Page, html: string) {
    await setupVaultMockApi(page);
    await page.goto('/');
    await expect(h1(page, 'Dashboard')).toBeVisible();
    await page.evaluate((markup) => {
      document.body.innerHTML = `<main>${markup}</main>`;
    }, html);
    return smallTargets(page);
  }

  test('a 20 px button fails, and .hit-target or .hit-target-touch fixes it', async ({ page }) => {
    expect(await fixture(page, '<button style="width:20px;height:20px;padding:0">x</button>')).toEqual([{ name: 'x', width: 20, height: 20 }]);
    expect(await fixture(page, '<button class="hit-target" style="padding:0">x</button>')).toEqual([]);
    expect(await fixture(page, '<button class="hit-target-touch" style="width:20px;height:20px;padding:0">x</button>')).toEqual([]);
  });

  test('a small checkbox counts its label', async ({ page }) => {
    expect(await fixture(page, '<input type="checkbox" aria-label="Pick" style="width:14px;height:14px;margin:0">')).toEqual([{ name: 'Pick', width: 14, height: 14 }]);
    expect(await fixture(page, '<label style="display:flex;min-height:44px"><input type="checkbox" style="width:14px;height:14px">Pick</label>')).toEqual([]);
  });

  test('a stretched ::after counts toward the control', async ({ page }) => {
    const row = (stretch: string) => `<div style="position:relative;height:60px"><button style="padding:0;height:16px" class="${stretch}">Row</button></div>`;
    expect(await fixture(page, row(''))).toHaveLength(1);
    expect(await fixture(page, row("after:absolute after:inset-0 after:content-['']"))).toEqual([]);
  });

  test('only a link inside a sentence and the hidden skip link are exempt', async ({ page }) => {
    expect(await fixture(page, '<p style="font-size:12px;line-height:16px">Read the <a href="#/x">guide</a> first.</p>')).toEqual([]);
    expect(await fixture(page, '<a href="#main-content" class="sr-only">Skip to main content</a>')).toEqual([]);
    expect(await fixture(page, '<p style="font-size:12px;line-height:16px"><a href="#/x">View all →</a></p>')).toMatchObject([{ name: 'View all →' }]);
    expect(await fixture(page, '<a href="#/x" class="sr-only">Hidden elsewhere</a>')).toHaveLength(1);
  });
});
