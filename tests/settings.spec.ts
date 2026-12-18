import { test, expect } from '@playwright/test';
import { MASKED_SECRET, mockUnraidChannel, setupVaultMockApi } from './mocks/vault-api';

test.describe('Settings Configuration & Management', () => {
  test.beforeEach(async ({ page }) => {
    await setupVaultMockApi(page);
  });

  test('switches across tabs and navigates settings sections', async ({ page }) => {
    await page.goto('/#/settings');

    await expect(page.getByRole('heading', { name: 'Settings' })).toBeVisible();

    // Verify main tabs are present
    const generalTab = page.getByRole('tab', { name: 'General', exact: true });
    const securityTab = page.getByRole('tab', { name: 'Security', exact: true });
    const notificationsTab = page.getByRole('tab', { name: 'Notifications', exact: true });
    const referenceTab = page.getByRole('tab', { name: 'Reference', exact: true });

    await expect(generalTab).toBeVisible();
    await expect(securityTab).toBeVisible();
    await expect(notificationsTab).toBeVisible();
    await expect(referenceTab).toBeVisible();

    // Switch to Security tab
    await securityTab.click();
    await expect(page.getByText('Encryption').first()).toBeVisible();
    await expect(page.getByText('API Key').first()).toBeVisible();

    // Switch to Reference tab
    await referenceTab.click();
    await expect(page.getByText('Documentation').first()).toBeVisible();

    // Switch back to General tab
    await generalTab.click();
    await expect(page.getByText('Appearance').first()).toBeVisible();
  });

  test('toggles dark and light appearance modes', async ({ page }) => {
    await page.goto('/#/settings');

    // Appearance mode options
    const lightBtn = page.getByRole('button', { name: 'Light', exact: true });
    const darkBtn = page.getByRole('button', { name: 'Dark', exact: true });

    await expect(lightBtn).toBeVisible();
    await expect(darkBtn).toBeVisible();

    await lightBtn.click();
    await expect(page.locator('html')).not.toHaveClass(/dark/);

    await darkBtn.click();
    await expect(page.locator('html')).toHaveClass(/dark/);
  });

  test('adds, tests and saves a Discord Notification Channel', async ({ page }) => {
    await page.goto('/#/settings');

    // Go to Notifications tab: Discord is a Notification Channel now (#783).
    await page.getByRole('tab', { name: 'Notifications', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Notification Channels' })).toBeVisible();
    await expect(page.getByTestId('channel-1')).toContainText('Unraid');

    await page.getByRole('combobox', { name: 'Provider for the new channel' }).selectOption('discord');
    await page.getByRole('button', { name: 'Add Channel' }).click();
    const editor = page.getByRole('dialog', { name: 'Add Discord Channel' });
    const save = editor.getByRole('button', { name: 'Save Channel' });
    await expect(save).toBeDisabled();
    await editor.getByLabel('Name', { exact: true }).fill('Ops alerts');
    const webhook = 'https://discord.com/api/webhooks/123456/abcdef';
    await editor.getByLabel('Webhook URL (required)', { exact: true }).fill(webhook);
    await editor.getByLabel('Bot Username', { exact: true }).fill('Vault bot');

    // Send Test sends the form as it stands, before saving.
    const draftTest = page.waitForRequest((r) => r.method() === 'POST' && r.url().endsWith('/api/v1/notifications/channels/test'));
    await editor.getByRole('button', { name: 'Send Test' }).click();
    expect((await draftTest).postDataJSON()).toMatchObject({ type: 'discord', config: { webhook_url: webhook, bot_username: 'Vault bot' } });
    await expect(editor.getByRole('status')).toHaveText('Test notification sent.');

    const created = page.waitForRequest((r) => r.method() === 'POST' && r.url().endsWith('/api/v1/notifications/channels'));
    await save.click();
    expect((await created).postDataJSON()).toMatchObject({ name: 'Ops alerts', type: 'discord', enabled: true, config: { webhook_url: webhook } });
    await expect(editor).toHaveCount(0);
    await expect(page.getByRole('status').filter({ hasText: 'Ops alerts saved' })).toBeVisible();

    // The saved channel tests from its row; the stored webhook is never shown again.
    const row = page.getByRole('listitem').filter({ hasText: 'Ops alerts' });
    await expect(row).toContainText('Discord');
    const savedTest = page.waitForRequest((r) => r.method() === 'POST' && /\/notifications\/channels\/\d+\/test$/.test(r.url()));
    await row.getByRole('button', { name: 'Send a test to Ops alerts' }).click();
    await savedTest;
    await expect(page.getByText('Test notification sent to Ops alerts')).toBeVisible();
    await row.getByRole('button', { name: 'Edit Ops alerts' }).click();
    await expect(page.getByRole('dialog', { name: 'Edit Ops alerts' }).getByLabel('Webhook URL (required)', { exact: true })).toHaveValue(MASKED_SECRET);
  });

  test('turns on backup alerts for a migrated Discord channel without touching Unraid (#656)', async ({ page }) => {
    // An upgrade that had Unraid backup alerts off and Discord muted keeps
    // both muted: Unraid and Discord keep only the alerts that still reached them.
    const webhook = 'https://discord.com/api/webhooks/123456/fixture-token';
    await setupVaultMockApi(page, {
      notificationChannels: [
        mockUnraidChannel({ events: ['backup.items_missing', 'anomaly'] }),
        { ...mockUnraidChannel(), id: 2, name: 'Discord', type: 'discord', builtin: false, events: ['anomaly'], config: { webhook_url: webhook, mention_on: 'never' } },
      ],
    });
    const channelWrites: string[] = [];
    page.on('request', (r) => { if (r.method() === 'PUT' && r.url().includes('/notifications/channels/')) channelWrites.push(r.url()); });

    await page.goto('/#/settings/notifications');
    await expect(page.getByRole('switch', { name: 'Enable Unraid' })).toBeChecked();
    await expect(page.getByRole('switch', { name: 'Enable Discord' })).toBeChecked();
    await page.getByRole('button', { name: 'Edit Discord' }).click();
    const editor = page.getByRole('dialog', { name: 'Edit Discord' });
    await expect(editor.getByLabel('Webhook URL (required)', { exact: true })).toHaveValue(MASKED_SECRET);
    const backupFailed = editor.getByRole('checkbox', { name: 'Backup failed' });
    await expect(backupFailed).not.toBeChecked();
    await expect(editor.getByRole('checkbox', { name: 'Anomaly detected' })).toBeChecked();
    await backupFailed.check();
    await editor.getByRole('checkbox', { name: 'Backup succeeded' }).check();

    const save = page.waitForRequest((r) => r.method() === 'PUT' && r.url().endsWith('/api/v1/notifications/channels/2'));
    await editor.getByRole('button', { name: 'Save Channel' }).click();
    const saved = (await save).postDataJSON();
    expect(saved.events).toEqual(expect.arrayContaining(['anomaly', 'backup.failure', 'backup.success']));
    // The masked marker keeps the stored webhook.
    expect(saved.config.webhook_url).toBe(MASKED_SECRET);
    await expect(page.getByText('Discord saved')).toBeVisible();
    expect(channelWrites).toEqual([expect.stringMatching(/\/notifications\/channels\/2$/)]);

    await page.reload();
    await page.getByRole('button', { name: 'Edit Discord' }).click();
    await expect(page.getByRole('dialog', { name: 'Edit Discord' }).getByRole('checkbox', { name: 'Backup failed' })).toBeChecked();
    await page.keyboard.press('Escape');
    await page.getByRole('button', { name: 'Edit Unraid' }).click();
    const unraid = page.getByRole('dialog', { name: 'Edit Unraid' });
    await expect(unraid.getByRole('checkbox', { name: 'Backup failed' })).not.toBeChecked();
    await expect(unraid.getByRole('checkbox', { name: 'Backup items missing' })).toBeChecked();
  });

  test('triggers diagnostics bundle export download', async ({ page }) => {
    await page.goto('/#/settings/system');

    const diagDownloadBtn = page.getByRole('button', { name: /Download Diagnostics/i });
    await expect(diagDownloadBtn).toBeVisible();
    const downloadPromise = page.waitForEvent('download');
    await diagDownloadBtn.click();
    const download = await downloadPromise;
    expect(download.suggestedFilename()).toContain('diagnostics');
  });

  test('shows memory statistics and saves the memory limit (#500)', async ({ page }) => {
    await page.goto('/#/settings/system');

    const stats = page.getByTestId('runtime-stats');
    await expect(stats).toContainText('Heap in use');
    await expect(stats).toContainText('48');
    await expect(stats).toContainText('1.2%');
    await expect(page.getByTestId('runtime-limit')).toContainText('None');
    await expect(page.getByText('3,904 MiB')).toBeVisible();

    const input = page.locator('#memory-limit-mb');
    const save = page.getByRole('button', { name: 'Save Memory Limit' });

    await input.fill('100');
    await save.click();
    await expect(page.getByText('Memory limit must be 0 (off) or 512–1048576 MiB')).toBeVisible();

    await input.fill('512');
    await save.click();
    await expect(page.getByText('Memory limit saved')).toBeVisible();
    await expect(page.getByTestId('runtime-limit')).toContainText('this setting');
    await expect(page.getByTestId('memory-upload-warnings')).toContainText('Photos to B2');

    await input.fill('0');
    await save.click();
    await expect(page.getByText('Memory limit turned off')).toBeVisible();
    await expect(page.getByTestId('memory-upload-warnings')).toHaveCount(0);
  });

  test('shows the GOMEMLIMIT override and an unknown RSS (#500)', async ({ page }) => {
    await page.route('**/api/v1/settings/runtime', (route) =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          runtime: { heap_live_bytes: 1 << 20, go_total_bytes: 2 << 20, rss_bytes: 0, peak_rss_bytes: 0, gc_cpu_fraction: 0, num_gc: 1, num_goroutine: 5 },
          memory_limit: { limit_bytes: 2 << 30, source: 'environment', setting_mb: 0, environment_override: true },
          suggested_limit_mb: 0,
          upload_warnings: [],
        }),
      }),
    );
    await page.goto('/#/settings/system');

    await expect(page.getByTestId('runtime-limit')).toContainText('GOMEMLIMIT environment variable');
    await expect(page.getByTestId('memory-env-override')).toBeVisible();
    await expect(page.getByTestId('runtime-stats')).toContainText('—');
    await expect(page.getByTestId('memory-upload-warnings')).toHaveCount(0);
  });

  test('handles an unavailable runtime snapshot and memory-limit errors (#500)', async ({ page }) => {
    await page.route('**/api/v1/settings/runtime', (route) =>
      route.fulfill({ status: 503, contentType: 'application/json', body: JSON.stringify({ error: 'diagnostics not configured' }) }),
    );
    await page.goto('/#/settings/system');

    await expect(page.getByText('Memory statistics are unavailable.')).toBeVisible();
    await page.locator('#set-memory').getByRole('button', { name: 'Refresh' }).click();
    await expect(page.getByText('diagnostics not configured')).toBeVisible();

    const input = page.locator('#memory-limit-mb');
    const save = page.getByRole('button', { name: 'Save Memory Limit' });

    await input.fill('');
    await save.click();
    await expect(page.getByText('Nothing to save')).toBeVisible();

    for (const bad of ['1048577', '600.5']) {
      await input.fill(bad);
      await save.click();
      await expect(page.getByText('Memory limit must be 0 (off) or 512–1048576 MiB').last()).toBeVisible();
    }

    await page.route('**/api/v1/settings', (route) =>
      route.request().method() === 'PUT'
        ? route.fulfill({ status: 400, contentType: 'application/json', body: JSON.stringify({ error: 'invalid memory_limit_mb' }) })
        : route.fallback(),
    );
    await input.fill('1024');
    await save.click();
    await expect(page.getByText('invalid memory_limit_mb')).toBeVisible();
  });

  test('makes the memory limit read-only on a replica (#500)', async ({ page }) => {
    await page.route('**/api/v1/health', (route) =>
      route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'ok', version: '2026.09.01', mode: 'replica' }) }),
    );
    const puts: string[] = [];
    page.on('request', (req) => {
      if (req.method() === 'PUT' && req.url().includes('/api/v1/settings')) puts.push(req.url());
    });
    await page.goto('/#/settings/system');

    await expect(page.getByTestId('runtime-stats')).toBeVisible();
    await expect(page.locator('#memory-limit-mb')).toBeDisabled();
    await expect(page.getByRole('button', { name: 'Save Memory Limit' })).toHaveCount(0);
    expect(puts).toEqual([]);
  });

  test('downloads the server key for an off-server copy (#451)', async ({ page }) => {
    await page.goto('/#/settings');
    await page.getByRole('tab', { name: 'Security', exact: true }).click();

    await expect(page.getByRole('heading', { name: /Server key/ })).toBeVisible();
    await expect(page.getByText(/Anyone with this file and access to your backup storage/)).toBeVisible();
    // The mock has no Backup Passphrase, so the key is the only recovery path.
    await expect(page.getByText(/No Backup Passphrase is set, so this file is the only way/)).toBeVisible();

    const downloadPromise = page.waitForEvent('download');
    await page.getByRole('button', { name: 'Download vault.key' }).click();
    const download = await downloadPromise;
    expect(download.suggestedFilename()).toBe('vault.key');
    const stream = await download.createReadStream();
    const chunks: Buffer[] = [];
    for await (const c of stream) chunks.push(c as Buffer);
    expect(Buffer.concat(chunks).length).toBe(32);
    await expect(page.getByText(/vault.key downloaded/)).toBeVisible();
  });

  test('History Retention select is labelled by its section heading', async ({ page }) => {
    await page.goto('/#/settings');
    await expect(page.getByRole('combobox', { name: 'History Retention' })).toBeVisible();
    await expect(page.getByLabel('History Retention')).toHaveValue(/\d+/);
  });
});
