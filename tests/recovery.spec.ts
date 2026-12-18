import { test, expect } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';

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

    for (const type of ['Local Path', 'SFTP', 'SMB / CIFS', 'NFS', 'WebDAV', 'S3 / S3-Compatible']) {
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
