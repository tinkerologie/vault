import { test, expect, type Page } from '@playwright/test';
import { mockJob1Points, setupVaultMockApi } from './mocks/vault-api';

// Exact host paths for container and VM restores, from the write-targets
// request step 3 sends as soon as it opens (#926), in step 3 and in the typed
// RESTORE confirmation (#716).

async function reachStep3(page: Page) {
  await page.goto('/#/restore');
  await page.getByRole('button', { name: /plex/i }).click();
  await page.getByRole('button', { name: /home-assistant/i }).click();
  await page.getByRole('button', { name: 'Next', exact: true }).click();
  await page.getByRole('button', { name: /Docker & Appdata/i }).first().click();
  await page.getByRole('button', { name: /VM Backups/i }).first().click();
  await page.getByRole('button', { name: /Continue/ }).click();
}

// Clearing is off by default (#925); these tests tick it to reach the typed
// RESTORE confirmation that lists the paths.
async function clearBothDestinations(page: Page) {
  const clearing = page.getByRole('checkbox', { name: /Clear the destination first/ });
  await clearing.first().check();
  await clearing.nth(1).check();
}

test.describe('Exact container and VM restore paths (#716)', () => {
  test.beforeEach(async ({ page }) => {
    await setupVaultMockApi(page);
  });

  test('step 3 lists the server-resolved paths on opening, without running checks (#926)', async ({ page }) => {
    let preflights = 0;
    page.on('request', req => { if (req.url().endsWith('/preflight')) preflights += 1; });
    await reachStep3(page);
    const targets = page.getByTestId('restore-targets');
    await expect(targets.first().getByTestId('restore-write-targets')).toContainText('/mnt/user/appdata/plex');
    await expect(targets.nth(1).getByTestId('restore-write-targets')).toContainText('/mnt/user/domains/home-assistant/vdisk1.img');
    await expect(page.getByText(/Run the pre-flight checks to see/)).toHaveCount(0);
    expect(preflights).toBe(0);
    await expect(page.getByRole('button', { name: /^Start Restore/ })).toBeDisabled();
  });

  test('step 3 and the RESTORE confirmation list the server-resolved paths', async ({ page }) => {
    await reachStep3(page);
    await clearBothDestinations(page);
    const targets = page.getByTestId('restore-targets');

    await page.getByRole('button', { name: 'Run all pre-flight checks to enable Start Restore' }).click();
    await expect(page.getByRole('button', { name: /^Start Restore/ })).toBeEnabled();

    const plex = targets.first().getByTestId('restore-write-targets');
    await expect(plex).toContainText('Volume /config');
    await expect(plex).toContainText('/mnt/user/appdata/plex');
    await expect(plex).toContainText('Files here that are not in the backup will be deleted');
    await expect(plex).toContainText('/boot/config/plugins/dockerMan/templates-user/my-plex.xml');
    const vm = targets.nth(1).getByTestId('restore-write-targets');
    await expect(vm).toContainText('Disk vda');
    await expect(vm).toContainText('/mnt/user/domains/home-assistant/vdisk1.img');
    await expect(vm).toContainText('/etc/libvirt/qemu/nvram/home-assistant_VARS-pure-efi.fd');
    await expect(vm).toContainText('Domain definition');

    await page.getByRole('button', { name: /^Start Restore/ }).click();
    const dialog = page.getByRole('dialog', { name: 'Restore and Delete Extra Files' });
    await expect(dialog).toContainText('/mnt/user/appdata/plex');
    await expect(dialog).toContainText('/boot/config/plugins/dockerMan/templates-user/my-plex.xml');
    await expect(dialog).toContainText('/mnt/user/domains/home-assistant/vdisk1.img');
    await expect(dialog).toContainText('/etc/libvirt/qemu/nvram/home-assistant_VARS-pure-efi.fd');
    await expect(dialog).toContainText('home-assistant (VM), VM Backups');
    await dialog.getByRole('button', { name: 'Cancel' }).click();
  });

  test('a custom destination shows the remapped paths without running checks (#926)', async ({ page }) => {
    const requests: Record<string, unknown>[] = [];
    page.on('request', req => {
      if (req.method() === 'POST' && req.url().endsWith('/write-targets')) requests.push(req.postDataJSON());
    });
    await reachStep3(page);
    const plex = page.getByTestId('restore-targets').first().getByTestId('restore-write-targets');
    await expect(plex).toContainText('/mnt/user/appdata/plex');
    await page.getByRole('radio', { name: 'Custom destination' }).first().check();
    await page.getByLabel('Custom restore destination').first().fill('/mnt/user/restore-copy');
    await expect(plex).toContainText('/mnt/user/restore-copy/plex');
    expect(requests).toContainEqual(expect.objectContaining({ items: ['plex'], destination: '/mnt/user/restore-copy' }));
  });

  test('another Restore Point fetches the paths again (#926)', async ({ page }) => {
    await page.route(/\/api\/v1\/jobs\/1\/restore-points(\?.*)?$/, route => route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([...mockJob1Points, { ...mockJob1Points[0], id: 1000, created_at: '2026-09-30T02:00:00Z' }]),
    }));
    const points: string[] = [];
    page.on('request', req => {
      if (req.method() === 'POST' && req.url().endsWith('/write-targets')) points.push(new URL(req.url()).pathname);
    });
    await reachStep3(page);
    await expect(page.getByTestId('restore-targets').first().getByTestId('restore-write-targets')).toContainText('/mnt/user/appdata/plex');
    const first = points.find(p => p.includes('/jobs/1/'));
    await page.getByRole('button', { name: /^Back/ }).first().click();
    await page.getByRole('button', { name: /^Restore point .*Sep 30, 2026.*Docker & Appdata/ }).click();
    await page.getByRole('button', { name: /Continue/ }).click();
    await expect.poll(() => points).toContain('/api/v1/jobs/1/restore-points/1000/write-targets');
    expect(first).toBe('/api/v1/jobs/1/restore-points/1001/write-targets');
    await expect(page.getByTestId('restore-targets').first().getByTestId('restore-write-targets')).toContainText('/mnt/user/appdata/plex');
  });
});

test.describe('Write targets never hold up the pre-flight (#716)', () => {
  test.beforeEach(async ({ page }) => {
    await setupVaultMockApi(page);
  });

  test('a failing write-targets request still lets Start Restore proceed', async ({ page }) => {
    await page.route('**/restore-points/*/write-targets', route =>
      route.fulfill({ status: 500, contentType: 'application/json', body: JSON.stringify({ error: 'boom' }) }));
    const writeTargets = page.waitForRequest(req => req.method() === 'POST' && req.url().endsWith('/write-targets'));
    await reachStep3(page);
    expect((await writeTargets).postDataJSON()).toEqual(expect.objectContaining({ items: ['plex'] }));
    const targets = page.getByTestId('restore-targets');
    await expect(targets.first()).toContainText('Exact paths could not be checked before the restore.');
    await expect(targets.nth(1)).toContainText('Exact paths could not be checked before the restore.');
    await clearBothDestinations(page);
    const preflight = page.waitForResponse(res => res.url().endsWith('/preflight'));
    await page.getByRole('button', { name: 'Run all pre-flight checks to enable Start Restore' }).click();
    expect((await preflight).ok()).toBe(true);
    await expect(page.getByRole('button', { name: /^Start Restore/ })).toBeEnabled();
    await expect(targets.first()).toContainText('Exact paths could not be checked before the restore.');

    await page.getByRole('button', { name: /^Start Restore/ }).click();
    const dialog = page.getByRole('dialog', { name: 'Restore and Delete Extra Files' });
    await expect(dialog).toContainText('plex (Container)');
    await dialog.getByRole('button', { name: 'Cancel' }).click();
  });

  test('a slow write-targets request does not delay the pre-flight', async ({ page }) => {
    let release: () => void = () => {};
    const held = new Promise<void>(resolve => { release = resolve; });
    await page.route('**/restore-points/*/write-targets', async route => {
      await held;
      await route.fallback();
    });
    await reachStep3(page);
    const plex = page.getByTestId('restore-targets').first();
    await expect(plex).toContainText('Checking the exact host paths');
    await page.getByRole('button', { name: 'Run all pre-flight checks to enable Start Restore' }).click();
    await expect(page.getByRole('button', { name: /^Start Restore/ })).toBeEnabled();
    await expect(plex).toContainText('Checking the exact host paths');
    await expect(plex.getByTestId('restore-write-targets')).toHaveCount(0);

    release();
    await expect(plex.getByTestId('restore-write-targets')).toContainText('/mnt/user/appdata/plex');
  });
});
