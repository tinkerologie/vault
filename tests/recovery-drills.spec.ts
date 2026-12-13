import { test, expect, type Page } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';

// Disaster Recovery page around Restore Drills (#855): per-Job schedules
// edited in place, the Restore Drills switch, and touch-sized drill fields.

const passed = {
  drill_run_id: 4, restore_point_id: 9, restore_point_created_at: '2026-12-12T02:00:00Z', drilled_at: '2026-12-13T09:00:00Z',
  status: 'passed', db_engine: 'postgres', probe_detail: 'PostgreSQL: dump replayed', error_summary: '',
  image_ref: 'postgres:17 (image 333333333333)', custom_image: true,
};

async function mockDrills(page: Page, state: { enabled: boolean; schedule: string; puts: unknown[]; settings: unknown[] }) {
  await page.route(/\/api\/v1\/recovery\/drills$/, (route) => route.fulfill({
    json: {
      enabled: state.enabled, active: null,
      items: [{ job_id: 1, job_name: 'Databases', item_name: 'pg', dump_kind: 'postgres', latest: passed, last_passed: passed }],
      jobs: [{ job_id: 1, job_name: 'Databases', enabled: true, drill_schedule: state.schedule }],
    },
  }));
  await page.route(/\/api\/v1\/jobs\/1\/drill-schedule$/, async (route) => {
    const body = route.request().postDataJSON();
    state.puts.push(body);
    state.schedule = body.drill_schedule;
    await route.fulfill({ json: { job_id: 1, job_name: 'Databases', enabled: true, drill_schedule: body.drill_schedule } });
  });
  await page.route(/\/api\/v1\/settings$/, async (route) => {
    if (route.request().method() !== 'PUT') return route.fallback();
    const body = route.request().postDataJSON();
    state.settings.push(body);
    if (body.restore_drills_enabled) state.enabled = body.restore_drills_enabled === 'true';
    await route.fulfill({ json: { ...body } });
  });
}

test.describe('Disaster Recovery Restore Drills (#855)', () => {
  test('edits a Job drill schedule in place and turns drills off', async ({ page }) => {
    await setupVaultMockApi(page);
    const state = { enabled: true, schedule: '', puts: [] as unknown[], settings: [] as unknown[] };
    await mockDrills(page, state);
    await page.goto('/#/recovery/drills');

    const job = page.locator('[data-drill-job="1"]');
    await expect(job.getByText('Manual drills only')).toBeVisible();
    await expect(page.getByRole('button', { name: 'Run Drill Now for Job Databases' })).toBeVisible();
    await job.getByRole('button', { name: 'Edit drill schedule for Databases' }).click();
    await job.getByLabel('Run Restore Drills on a schedule').check();
    await job.getByRole('button', { name: 'Save schedule' }).click();
    await expect(job.getByText(/^Scheduled: Weekly on Sun/)).toBeVisible();
    expect(state.puts).toEqual([{ drill_schedule: '0 5 * * 0' }]);

    await job.getByRole('button', { name: 'Show details' }).click();
    await expect(job.getByText('Drill image chosen for this item: postgres:17 (image 333333333333)')).toBeVisible();

    await page.getByRole('link', { name: 'Drill settings' }).first().click();
    await page.getByRole('switch', { name: 'Restore Drills' }).click();
    await expect(page.getByText(/Restore Drills are turned off/)).toBeVisible();
    await expect(page.getByRole('button', { name: /Run Drill Now|Edit drill schedule/ })).toHaveCount(0);
    await expect(job.getByText(/^Schedule kept: Weekly on Sun/)).toBeVisible();
    expect(state.settings).toContainEqual({ restore_drills_enabled: 'false' });
  });

  test.describe('phone layout', () => {
    test.use({ viewport: { width: 375, height: 812 } });

    test('drill fields are 44 px tall and the page does not scroll sideways', async ({ page }) => {
      await setupVaultMockApi(page);
      await mockDrills(page, { enabled: true, schedule: '0 5 * * 0', puts: [], settings: [] });
      await page.goto('/#/recovery/drill-settings');
      await expect(page.getByLabel('Memory per container (MiB)')).toBeVisible();
      for (const label of ['Memory per container (MiB)', 'Time per database (minutes)']) {
        const box = await page.getByLabel(label).boundingBox();
        expect(Math.round(box!.height), label).toBeGreaterThanOrEqual(44);
      }
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(375);
    });
  });
});
