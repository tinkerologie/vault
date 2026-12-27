import AxeBuilder from '@axe-core/playwright';
import { test, expect } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';
import { seedTheme, settleMotion } from './helpers/contrast';

test.describe('Cold Disaster Recovery Wizard (#/recover)', () => {
  // First-time recovery: an empty Vault gets the light confirmation (#525).
  test.beforeEach(async ({ page }) => {
    await setupVaultMockApi(page, { jobs: [], storage: [] });
  });

  test('an empty Vault whose lists come back null still gets the light confirmation', async ({ page }) => {
    await page.route(/\/api\/v1\/(jobs|storage)(\?|$)/, (route) => (
      route.request().method() === 'GET' ? route.fulfill({ json: null }) : route.fallback()
    ));
    await page.goto('/#/recover');
    await page.locator('#sname').fill('Disaster Recovery Storage');
    await page.getByRole('textbox', { name: 'Path' }).fill('/mnt/user/backups');
    await page.getByRole('button', { name: 'Connect', exact: true }).click();
    await page.getByRole('button', { name: /Restore this backup/i }).click();
    await expect(page.getByRole('button', { name: /Yes, restore my settings/i })).toBeVisible();
    await expect(page.getByLabel('Type REPLACE to confirm')).toHaveCount(0);
  });

  test('Step 1 connects storage without the write-time destination options (#887)', async ({ page }) => {
    const created: Record<string, unknown>[] = [];
    await page.route('**/api/v1/storage', (route) => {
      if (route.request().method() === 'POST') created.push(route.request().postDataJSON());
      return route.fallback();
    });
    await page.goto('/#/recover');
    const main = page.getByRole('main');
    await expect(main.getByRole('heading', { name: /Connect the storage that holds your backups/i })).toBeVisible();

    // No empty-path warning before any input (F15).
    await expect(main.getByText('Choose a directory for this destination.')).toHaveCount(0);

    for (const type of ['Local Path', 'SFTP', 'SMB / CIFS', 'NFS', 'WebDAV', 'S3 / S3-Compatible', 'Google Drive']) {
      await main.getByRole('button', { name: type, exact: true }).click();
      await expect(main.getByText('Stage temporary backups beside this destination')).toHaveCount(0);
      await expect(main.getByLabel(/Disk write speed limit|Bandwidth limit/)).toHaveCount(0);
      await expect(main.getByRole('checkbox', { name: 'Enable deduplication' })).toHaveCount(0);
      await expect(main.getByRole('combobox', { name: 'Counts as offsite copy' })).toHaveCount(0);
      await expect(main.getByRole('button', { name: 'Test connection' })).toBeVisible();
    }
    await main.getByRole('button', { name: 'SFTP', exact: true }).click();
    await expect(main.getByLabel('Host', { exact: true })).toBeVisible();
    await expect(main.getByLabel('Password', { exact: true })).toBeVisible();

    await main.getByRole('button', { name: 'Local Path', exact: true }).click();
    await page.locator('#sname').fill('Disaster Recovery Storage');
    await page.getByRole('textbox', { name: 'Path' }).fill('/mnt/user/backups');
    await page.getByRole('button', { name: 'Connect', exact: true }).click();
    await expect(page.getByRole('heading', { name: /Choose which backup to restore/i })).toBeVisible();
    expect(created).toHaveLength(1);
    expect(created[0]).toMatchObject({ dedup_enabled: false, stage_beside_destination: false, counts_as_offsite: null });
    expect(JSON.parse(created[0].config as string)).toMatchObject({ path: '/mnt/user/backups', bandwidth_limit_mbps: 0 });
  });

  test('guides administrator through 5-step disaster recovery from remote storage', async ({ page }) => {
    await page.goto('/#/recover');

    // Step 1: Connect storage
    await expect(page.getByText('Connect storage')).toBeVisible();
    await expect(page.getByRole('heading', { name: /Connect the storage that holds your backups/i })).toBeVisible();

    // Fill storage destination connection form
    const snameInput = page.locator('#sname');
    await snameInput.fill('Disaster Recovery Storage');

    const pathInput = page.getByRole('textbox', { name: 'Path' });
    await expect(pathInput).toBeVisible();
    await pathInput.fill('/mnt/user/backups');

    // Submit step 1
    const connectBtn = page.getByRole('button', { name: 'Connect', exact: true });
    await expect(connectBtn).toBeEnabled();
    await connectBtn.click();

    // Step 3: Choose which backup to restore
    await expect(page.getByRole('heading', { name: /Choose which backup to restore/i })).toBeVisible();
    await expect(page.getByText('Most recent backup', { exact: true })).toBeVisible();
    await expect(page.getByText('vault.db.20261005.gz')).toBeVisible();

    // Start restore
    const startRestoreBtn = page.getByRole('button', { name: /Restore this backup/i });
    await expect(startRestoreBtn).toBeVisible();
    await startRestoreBtn.click();

    // Confirm dialog
    const confirmBtn = page.getByRole('button', { name: /Yes, restore my settings/i });
    await expect(confirmBtn).toBeVisible();
    await expect(page.getByRole('dialog')).toHaveCount(0);
    await confirmBtn.click();

    // Step 4: Check folder paths
    await expect(page.getByRole('heading', { name: /Check your folder paths/i })).toBeVisible();
    const continueBtn = page.getByRole('button', { name: 'Continue', exact: true });
    await expect(continueBtn).toBeVisible();
    await continueBtn.click();

    // Step 5: Vault is back
    await expect(page.getByRole('heading', { name: /Vault is back/i })).toBeVisible();
    // Leaving the wizard is navigation, so both ways out are links (#529).
    await expect(page.getByRole('link', { name: 'Go to Restore' })).toHaveAttribute('href', '#/restore');
    const dashboardBtn = page.getByRole('link', { name: /Go to Dashboard/i });
    await expect(dashboardBtn).toHaveAttribute('href', '#/');
    await dashboardBtn.click();

    // Navigates back to dashboard
    await expect(page.getByRole('heading', { name: 'Dashboard' })).toBeVisible();
  });

  test('unlocks deduplicated backups with the Backup Passphrase after the restore (#451)', async ({ page }) => {
    const passphrases: string[] = [];
    await page.route('**/storage/dedup-keys/rewrap', async (route) => {
      const pass = route.request().postDataJSON()?.passphrase ?? '';
      passphrases.push(pass);
      const status = pass === 'correct horse' ? 'rewrapped' : pass ? 'locked_wrong_passphrase' : 'locked_needs_passphrase';
      const error = status === 'rewrapped' ? '' : status === 'locked_wrong_passphrase'
        ? 'the backup passphrase does not open this destination\'s escrow'
        : 'enter the backup passphrase to unlock this destination';
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ destinations: [{ storage_id: 2, name: 'Dedup Backups', status, error }] }),
      });
    });

    await page.goto('/#/recover');
    await page.locator('#sname').fill('Disaster Recovery Storage');
    await page.getByRole('textbox', { name: 'Path' }).fill('/mnt/user/backups');
    await page.getByRole('button', { name: 'Connect', exact: true }).click();
    await page.getByRole('button', { name: /Restore this backup/i }).click();
    await page.getByRole('button', { name: /Yes, restore my settings/i }).click();

    // The restore asks which dedup destinations are still locked.
    await expect(page.getByRole('heading', { name: 'Deduplicated backups' })).toBeVisible();
    await expect(page.getByText('enter the backup passphrase to unlock this destination')).toBeVisible();
    expect(passphrases).toEqual(['']);

    const unlock = page.getByRole('button', { name: 'Unlock' });
    await expect(unlock).toBeDisabled();
    await page.getByLabel('Backup Passphrase').fill('wrong');
    await unlock.click();
    await expect(page.getByText(/does not open this destination/)).toBeVisible();

    await page.getByLabel('Backup Passphrase').fill('correct horse');
    await unlock.click();
    await expect(page.getByText('✓ Dedup Backups: unlocked with your Backup Passphrase.')).toBeVisible();
    await expect(page.getByLabel('Backup Passphrase')).toHaveCount(0);
    expect(passphrases).toEqual(['', 'wrong', 'correct horse']);

    // The rest of the wizard still works.
    await page.getByRole('button', { name: 'Continue', exact: true }).click();
    await expect(page.getByRole('heading', { name: /Vault is back/i })).toBeVisible();
  });

  // Step 1 detects the deduplicated repository and saves its connection with
  // dedup_enabled: true (#900). restore-db then replaces the whole database,
  // so the restored destination brings its own dedup_enabled and key escrow.
  // The wizard never tries to change dedup_enabled on its connection (which
  // the daemon rejects with 400).
  test('restores from storage that holds deduplicated backups (#887)', async ({ page }) => {
    await page.route('**/api/v1/storage/detect-dedup', (route) => route.fulfill({ json: { dedup_repository: true } }));
    let restored = false;
    const storageWrites: string[] = [];
    const created: Record<string, unknown>[] = [];
    const restoreCalls: { path: string; body: Record<string, unknown> }[] = [];
    const rewrapPassphrases: string[] = [];
    const restoredRows = [{ id: 3, name: 'Dedup Backups', type: 'local', config: '{"path":"/mnt/user/backups"}', dedup_enabled: true }];
    await page.route(/\/api\/v1\/storage(\/\d+)?$/, (route) => {
      const method = route.request().method();
      if (method === 'GET' && route.request().url().endsWith('/api/v1/storage') && restored) {
        return route.fulfill({ json: restoredRows });
      }
      if (method === 'POST') created.push(route.request().postDataJSON());
      if (method !== 'GET') storageWrites.push(`${method} ${new URL(route.request().url()).pathname}`);
      return route.fallback();
    });
    await page.route(/\/api\/v1\/jobs$/, (route) => (
      route.request().method() === 'GET' && restored ? route.fulfill({ json: [{ id: 1, name: 'Appdata' }] }) : route.fallback()
    ));
    await page.route(/\/storage\/\d+\/db-backups$/, (route) => route.fulfill({
      json: [{ path: '_vault/vault.db.latest.age', name: 'vault.db.latest.age', size: 1048576, encrypted: true, timestamp: '2026-10-05T00:00:00Z', is_latest: true }],
    }));
    await page.route(/\/storage\/\d+\/restore-db$/, (route) => {
      const body = route.request().postDataJSON();
      restoreCalls.push({ path: new URL(route.request().url()).pathname, body });
      if (!body.verify_only) restored = true;
      return route.fulfill({ json: body.verify_only ? { valid: true } : { message: 'Database restored successfully.', resealed: true, locked_credentials: 0 } });
    });
    await page.route('**/storage/dedup-keys/rewrap', (route) => {
      const pass = route.request().postDataJSON()?.passphrase ?? '';
      rewrapPassphrases.push(pass);
      // The daemon walks the restored destinations, not the wizard's connection.
      return route.fulfill({ json: { destinations: [{ storage_id: 3, name: 'Dedup Backups', status: pass === 'correct horse' ? 'rewrapped' : 'locked_wrong_passphrase' }] } });
    });

    await page.goto('/#/recover');
    await page.locator('#sname').fill('Disaster Recovery Storage');
    await page.getByRole('textbox', { name: 'Path' }).fill('/mnt/user/backups');
    await page.getByRole('button', { name: 'Connect', exact: true }).click();

    await page.getByLabel('Your Backup Passphrase').fill('correct horse');
    await page.getByRole('button', { name: 'Continue', exact: true }).click();
    await page.getByRole('button', { name: /Restore this backup/i }).click();
    await page.getByRole('button', { name: /Yes, restore my settings/i }).click();

    await expect(page.getByText('✓ Dedup Backups: unlocked with your Backup Passphrase.')).toBeVisible();
    expect(created).toHaveLength(1);
    expect(created[0]).toMatchObject({ dedup_enabled: true });
    const connectionID = restoreCalls[0].path.match(/\/storage\/(\d+)\//)?.[1];
    expect(restoreCalls.map((c) => c.path)).toEqual([`/api/v1/storage/${connectionID}/restore-db`, `/api/v1/storage/${connectionID}/restore-db`]);
    expect(restoreCalls.map((c) => c.body)).toEqual([
      { storage_path: '_vault/vault.db.latest.age', passphrase: 'correct horse', verify_only: true },
      { storage_path: '_vault/vault.db.latest.age', passphrase: 'correct horse', verify_only: false },
    ]);
    expect(rewrapPassphrases).toEqual(['correct horse']);
    // Only the one create: nothing tried to change dedup_enabled afterwards.
    expect(storageWrites).toEqual(['POST /api/v1/storage']);

    await page.getByRole('button', { name: 'Continue', exact: true }).click();
    await expect(page.getByText('Recovered 1 job(s) and 1 storage destination(s).')).toBeVisible();
  });

  // The connection is saved for the kind of storage it is (#900), and removed
  // when the wizard is left before a restore (#1042).
  test('a connection to deduplicated storage is saved as deduplicated and removed on leaving', async ({ page }) => {
    const probes: Record<string, unknown>[] = [];
    const saved = () => page.evaluate(async () => (await (await fetch('/api/v1/storage')).json())
      .find((d: { name: string }) => d.name === 'Disaster Recovery Storage'));
    await page.route('**/api/v1/storage/detect-dedup', (route) => {
      probes.push(route.request().postDataJSON());
      return route.fulfill({ json: { dedup_repository: true } });
    });
    await page.goto('/#/recover');
    await page.locator('#sname').fill('Disaster Recovery Storage');
    await page.getByRole('textbox', { name: 'Path' }).fill('/mnt/user/backups');
    await page.getByRole('button', { name: 'Connect', exact: true }).click();
    await expect(page.getByRole('heading', { name: /Choose which backup to restore/i })).toBeVisible();
    await expect(page.getByTestId('recover-dedup-notice')).toHaveText('Deduplicated backups found on this storage.');
    expect(probes).toHaveLength(1);
    expect(JSON.parse(probes[0].config as string)).toMatchObject({ path: '/mnt/user/backups' });
    expect(await saved()).toMatchObject({ dedup_enabled: true });

    // Abandon the wizard.
    await page.goto('/#/storage');
    await expect.poll(saved).toBeUndefined();
  });

  test('a failed dedup check blocks Step 1 until it is retried (#900)', async ({ page }) => {
    const created: Record<string, unknown>[] = [];
    let probes = 0;
    await page.route('**/api/v1/storage/detect-dedup', (route) => (
      ++probes === 1
        ? route.fulfill({ status: 502, json: { error: 'open _vault: permission denied' } })
        : route.fulfill({ json: { dedup_repository: true } })
    ));
    await page.route('**/api/v1/storage', (route) => {
      if (route.request().method() === 'POST') created.push(route.request().postDataJSON());
      return route.fallback();
    });
    await page.goto('/#/recover');
    await page.locator('#sname').fill('Disaster Recovery Storage');
    await page.getByRole('textbox', { name: 'Path' }).fill('/mnt/user/backups');
    await page.getByRole('button', { name: 'Connect', exact: true }).click();

    const alert = page.getByRole('alert').filter({ hasText: "Couldn't check this storage for deduplicated backups" });
    await expect(alert).toContainText('open _vault: permission denied');
    await expect(alert.getByRole('radio', { name: 'Deduplicated backups' })).toBeVisible();
    await expect(alert.getByRole('radio', { name: 'Classic backups (not deduplicated)' })).toBeVisible();
    expect(created).toHaveLength(0);

    await alert.getByRole('button', { name: 'Try again' }).click();
    await expect(page.getByRole('heading', { name: /Choose which backup to restore/i })).toBeVisible();
    expect(created).toHaveLength(1);
    expect(created[0]).toMatchObject({ dedup_enabled: true });
  });

  test('a failed check of the current settings is not treated as empty', async ({ page }) => {
    await page.route('**/api/v1/jobs', (route) => (route.request().method() === 'GET' ? route.fulfill({ status: 500, contentType: 'application/json', body: '{"error":"nope"}' }) : route.fallback()));
    await page.goto('/#/recover');
    await page.locator('#sname').fill('Disaster Recovery Storage');
    await page.getByRole('textbox', { name: 'Path' }).fill('/mnt/user/backups');
    await page.getByRole('button', { name: 'Connect', exact: true }).click();
    await page.getByRole('button', { name: /Restore this backup/i }).click();
    const dialog = page.getByRole('dialog', { name: 'Replace Vault Database' });
    await expect(dialog).toContainText("couldn't check");
    await expect(dialog.getByRole('button', { name: 'Replace Database', exact: true })).toBeDisabled();
  });
});

// The Disaster Recovery page leads with status and the plan, then the one
// primary action, then preparation and drills (#918).
test.describe('Disaster Recovery page order (#918)', () => {
  const PLAN = {
    can_recover: true,
    server_info: { vault_version: 'test' },
    warnings: [],
    steps: [{ step: 1, title: 'Install Vault Plugin', description: 'Install Vault from Community Applications.', status: 'ready', items: [] }],
  };

  test.beforeEach(async ({ page }) => {
    await setupVaultMockApi(page);
    await page.route('**/api/v1/recovery/plan', (route) => route.fulfill({ json: PLAN }));
  });

  test('puts the Recovery steps before Restore Drills and keeps one primary action', async ({ page }) => {
    await page.goto('/#/recovery');
    const main = page.getByRole('main');
    await expect(main.getByRole('heading', { name: 'Install Vault Plugin' })).toBeVisible();
    await expect(page.locator('#drills')).toBeAttached();

    const order = await page.evaluate(() => {
      const at = (el: Element | null) => (el ? [...document.querySelectorAll('*')].indexOf(el) : -1);
      const heading = (text: string) => [...document.querySelectorAll('h2, h3')].find((h) => h.textContent?.trim() === text) ?? null;
      return {
        readiness: at(heading('Recovery Readiness')),
        steps: at(heading('Install Vault Plugin')),
        recover: at(document.querySelector('a[href="#/recover"]')),
        kit: at(document.getElementById('dr-kit')),
        drills: at(document.getElementById('drills')),
        drillSettings: at(document.getElementById('drill-settings')),
      };
    });
    expect(order.readiness).toBeGreaterThan(-1);
    expect(order.readiness).toBeLessThan(order.steps);
    expect(order.steps).toBeLessThan(order.recover);
    expect(order.recover).toBeLessThan(order.kit);
    expect(order.kit).toBeLessThan(order.drills);
    expect(order.drills).toBeLessThan(order.drillSettings);

    const primaries = main.locator('.btn-primary');
    await expect(primaries).toHaveCount(1);
    await expect(primaries).toHaveText('Recover Vault');
    await expect(page.locator('[data-flash-hint]')).toHaveCount(0);

    await main.getByRole('button', { name: 'Export Disaster Recovery Kit' }).click();
    const dialog = page.getByRole('dialog', { name: 'Export Disaster Recovery Kit' });
    await expect(dialog.getByRole('button', { name: 'Export kit' })).toHaveClass(/btn-primary/);
  });

  for (const mode of ['light', 'dark'] as const) {
    test(`passes the axe audit in ${mode}`, async ({ page }) => {
      await settleMotion(page);
      await seedTheme(page, 'default', mode);
      await page.goto('/#/recovery');
      await expect(page.getByRole('heading', { name: 'Install Vault Plugin' })).toBeVisible();
      const { violations } = await new AxeBuilder({ page })
        .withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa', 'best-practice'])
        .analyze();
      expect(violations.flatMap((v) => v.nodes.map((n) => `${v.id}: ${n.target.join(' ')}`))).toEqual([]);
    });
  }

  test('the section links still scroll to Restore Drills and Drill settings', async ({ page }) => {
    for (const id of ['drills', 'drill-settings']) {
      await page.goto(`/#/recovery/${id}`);
      await expect(page.locator(`#${id}`)).toBeInViewport();
    }
  });
});
