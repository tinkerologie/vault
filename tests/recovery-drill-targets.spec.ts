import { test, expect } from '@playwright/test';
import {
  createInitialMockJobs,
  mockDrillTarget,
  mockRecoveryDrillItem,
  setupVaultMockApi,
} from './mocks/vault-api';

// Drill Targets (#856): designated with an explicit confirmation on the
// Disaster Recovery page, chosen per container item in the Job editor, and
// named in a drill's details.

test.describe('Drill Targets (#856)', () => {
  test('adds a drill target only after the confirmation, then removes it', async ({ page }) => {
    await setupVaultMockApi(page);
    await page.goto('/#/recovery/drill-settings');
    const section = page.locator('[data-drill-targets]');
    await expect(section.getByRole('heading', { name: 'Drill targets' })).toBeVisible();

    await section.getByLabel('Container').selectOption('postgres');
    const add = section.getByRole('button', { name: 'Add drill target' });
    await expect(add).toBeDisabled();
    await section.getByLabel(/every Restore Drill into postgres deletes its PostgreSQL data/).check();

    const post = page.waitForRequest((r) => r.method() === 'POST' && r.url().endsWith('/api/v1/recovery/drill-targets'));
    await add.click();
    expect((await post).postDataJSON()).toEqual({ container_name: 'postgres', db_kind: 'postgres', confirm: true });
    const remove = section.getByRole('button', { name: 'Remove postgres as a drill target' });
    await expect(remove).toBeVisible();

    const del = page.waitForRequest((r) => r.method() === 'DELETE' && /\/api\/v1\/recovery\/drill-targets\/\d+$/.test(r.url()));
    await remove.click();
    await del;
    await expect(remove).toHaveCount(0);
  });

  test('a replica refuses drill target changes', async ({ page }) => {
    await setupVaultMockApi(page, { replica: true, drillTargets: [mockDrillTarget()] });
    await page.goto('/#/');
    const statuses = await page.evaluate(async () => {
      const post = await fetch('/api/v1/recovery/drill-targets', {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ container_name: 'postgres', db_kind: 'postgres', confirm: true }),
      });
      const del = await fetch('/api/v1/recovery/drill-targets/1', { method: 'DELETE' });
      return [post.status, (await post.json()).error, del.status];
    });
    expect(statuses).toEqual([403, 'this is a read-only replica', 403]);
  });

  test('the mock refuses what the daemon refuses', async ({ page }) => {
    const jobs = createInitialMockJobs();
    await setupVaultMockApi(page, { jobs, drillTargets: [mockDrillTarget()] });
    await page.goto('/#/');
    const post = (body: unknown) => page.evaluate(async (b) => {
      const res = await fetch('/api/v1/recovery/drill-targets', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(b) });
      return { status: res.status, error: (await res.json()).error as string };
    }, body);
    expect(await post({ container_name: 'postgres', db_kind: 'postgres' })).toEqual({
      status: 400, error: "confirm that every Restore Drill replaces this container's data (confirm: true)",
    });
    expect(await post({ container_name: 'plex', db_kind: 'postgres', confirm: true })).toEqual({
      status: 409, error: 'plex cannot be a drill target: a Job backs it up, and a drill would replace its data',
    });
    expect(await post({ container_name: 'nope', db_kind: 'postgres', confirm: true })).toEqual({
      status: 422, error: 'nope cannot be a drill target: no container named nope exists',
    });
    expect(await post({ container_name: 'postgres', db_kind: 'redis', confirm: true })).toEqual({
      status: 422, error: 'postgres cannot be a drill target: it does not run a Redis server (its image is postgres:15)',
    });
    const del = await page.evaluate(async () => (await fetch('/api/v1/recovery/drill-targets/99', { method: 'DELETE' })).status);
    expect(del).toBe(404);

    // A Job save refuses a Drill Target as a container item.
    const put = await page.evaluate(async () => {
      const res = await fetch('/api/v1/jobs/1', {
        method: 'PUT', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ items: [{ item_type: 'container', item_name: 'pg-drill', settings: '{}' }] }),
      });
      return { status: res.status, error: (await res.json()).error as string };
    });
    expect(put.status).toBe(400);
    expect(put.error).toContain('pg-drill is a drill target');
  });

  test('the Job editor saves a container item\'s drill target', async ({ page }) => {
    const jobs = createInitialMockJobs();
    jobs[0].items = [
      ...(jobs[0].items ?? []),
      {
        id: 103, job_id: 1, item_type: 'container', type: 'container', item_name: 'postgres', name: 'postgres',
        settings: JSON.stringify({ database_dump: true, database_kind: 'postgres', image: 'postgres:15' }), has_icon: false,
      },
    ];
    await setupVaultMockApi(page, { jobs, drillTargets: [mockDrillTarget()] });
    const put = page.waitForRequest((r) => r.method() === 'PUT' && /\/api\/v1\/jobs\/1$/.test(r.url()));
    await page.goto('/#/jobs');
    await page.getByRole('button', { name: 'Edit job: Docker & Appdata' }).click();
    const dialog = page.getByRole('dialog', { name: 'Edit Job' });
    await dialog.locator('summary', { hasText: 'Container Settings, Mounts & Exclusions' }).click();
    const select = dialog.getByLabel('Restore Drill target for postgres');
    await select.selectOption('pg-drill');
    await expect(dialog.getByText('Every Restore Drill of this item deletes the data in pg-drill')).toBeVisible();
    await dialog.getByRole('button', { name: 'Save Changes' }).click();
    const items = (await put).postDataJSON().items as { item_name: string; settings: string }[];
    const pg = items.find((i) => i.item_name === 'postgres');
    expect(JSON.parse(pg!.settings)).toMatchObject({ drill_target: 'pg-drill' });
    expect(JSON.parse(pg!.settings).drill_image ?? null).toBeNull();
  });

  test('drill details name the drill target', async ({ page }) => {
    await setupVaultMockApi(page, { drillTargets: [mockDrillTarget()], recoveryDrillItems: [mockRecoveryDrillItem()] });
    await page.goto('/#/recovery/drills');
    const job = page.locator('[data-drill-job="1"]');
    await job.getByRole('button', { name: 'Show details' }).click();
    await expect(job.getByText(/Drill target pg-drill.*: the drill replaced its data/)).toBeVisible();
  });

  test('the Drill targets picker disables containers the server would refuse, with the reason', async ({ page }) => {
    const jobs = createInitialMockJobs();
    jobs[0].items = [
      ...(jobs[0].items ?? []),
      { id: 104, job_id: 1, item_type: 'container', type: 'container', item_name: 'redis', name: 'redis', settings: '{}', has_icon: false },
    ];
    await setupVaultMockApi(page, { jobs, extraContainers: ['redis'] });
    await page.goto('/#/recovery/drill-settings');
    const select = page.locator('[data-drill-targets]').getByLabel('Container');
    const redis = select.locator('option[value="redis"]');
    await expect(redis).toBeDisabled();
    await expect(redis).toHaveText('redis (Redis): a Job backs it up; a drill would replace data that is being backed up');
    await expect(select.locator('option[value="postgres"]')).toBeEnabled();
  });

  test('the Job editor will not add a drill target as an item', async ({ page }) => {
    await setupVaultMockApi(page, { extraContainers: ['pg-drill'], drillTargets: [mockDrillTarget()] });
    await page.goto('/#/jobs');
    await page.getByRole('button', { name: /new job/i }).click();
    const dialog = page.getByRole('dialog', { name: 'Create Backup Job' });
    await dialog.getByRole('button', { name: /Containers/i }).first().click();
    const target = dialog.getByRole('button', { name: /pg-drill/ });
    await expect(target).toBeDisabled();
    await expect(target).toHaveAccessibleDescription(/Drill target: Restore Drills replace its data/);
    await expect(dialog.getByRole('button', { name: /plex/ }).first()).toBeEnabled();
  });

  test('the Restore Drills card follows a removed drill target without a reload', async ({ page }) => {
    await setupVaultMockApi(page, { drillTargets: [mockDrillTarget()], recoveryDrillItems: [mockRecoveryDrillItem()] });
    await page.goto('/#/recovery/drill-settings');
    const card = page.locator('[data-restore-drills]');
    await expect(card.getByText(/replacing its data: pg-drill/)).toBeVisible();
    await page.getByRole('button', { name: 'Remove pg-drill as a drill target' }).click();
    await expect(card.getByText(/replacing its data: pg-drill/)).toHaveCount(0);
  });

  test('a drill target a running drill holds is not removed', async ({ page }) => {
    await setupVaultMockApi(page, { drillTargets: [mockDrillTarget()], drillTargetsInUse: ['pg-drill'] });
    await page.goto('/#/recovery/drill-settings');
    const section = page.locator('[data-drill-targets]');
    await section.getByRole('button', { name: 'Remove pg-drill as a drill target' }).click();
    await expect(section.getByRole('alert')).toContainText('Could not remove pg-drill: a Restore Drill is using this drill target');
    await expect(section.getByText('pg-drill', { exact: true })).toBeVisible();
  });

  test('a drill target an interrupted drill has not put back is not removed', async ({ page }) => {
    await setupVaultMockApi(page, { drillTargets: [mockDrillTarget()], drillTargetsRecoveryPending: ['pg-drill'] });
    await page.goto('/#/recovery/drill-settings');
    const section = page.locator('[data-drill-targets]');
    await section.getByRole('button', { name: 'Remove pg-drill as a drill target' }).click();
    await expect(section.getByRole('alert')).toContainText('did not finish putting this container back');
    await expect(section.getByText('pg-drill', { exact: true })).toBeVisible();
  });

  test('the Job editor tells a failed drill target load from none, and retries', async ({ page }) => {
    const jobs = createInitialMockJobs();
    jobs[0].items = [
      ...(jobs[0].items ?? []),
      {
        id: 103, job_id: 1, item_type: 'container', type: 'container', item_name: 'postgres', name: 'postgres',
        settings: JSON.stringify({ database_dump: true, database_kind: 'postgres', image: 'postgres:15', drill_target: 'pg-drill' }), has_icon: false,
      },
    ];
    await setupVaultMockApi(page, { jobs, drillTargets: [mockDrillTarget()] });
    let fail = true;
    await page.route('**/api/v1/recovery/drills', async (route) => {
      if (fail) return route.fulfill({ status: 500, json: { error: 'database is locked' } });
      return route.fallback();
    });
    await page.goto('/#/jobs');
    await page.getByRole('button', { name: 'Edit job: Docker & Appdata' }).click();
    const dialog = page.getByRole('dialog', { name: 'Edit Job' });
    await dialog.locator('summary', { hasText: 'Container Settings, Mounts & Exclusions' }).click();
    const alert = dialog.getByRole('alert').filter({ hasText: 'drill targets could not be loaded' });
    await expect(alert).toContainText('The drill target pg-drill is kept');
    await expect(dialog.getByText('pg-drill is no longer a drill target')).toHaveCount(0);
    fail = false;
    await alert.getByRole('button', { name: 'Retry loading drill targets' }).click();
    await expect(dialog.getByLabel('Restore Drill target for postgres')).toHaveValue('pg-drill');
  });

  test('the Restore Drills card says a drill target is not left untouched', async ({ page }) => {
    await setupVaultMockApi(page, { drillTargets: [mockDrillTarget()], recoveryDrillItems: [mockRecoveryDrillItem()] });
    await page.goto('/#/recovery/drills');
    const card = page.locator('[data-restore-drills]');
    await expect(card.getByText(/replacing its data: pg-drill/)).toBeVisible();
    await expect(card.getByText(/without touching your apps/)).toHaveCount(0);
  });
});
