import { test, expect } from '@playwright/test';
import { createInitialMockJobs, setupVaultMockApi } from './mocks/vault-api';

// The daemon treats retention_count / retention_days of 0 as no limit; editing
// such a Job must not turn it into 5 backups / 30 days (#899).
test('a no-limit retention Job keeps 0/0 through an edit round trip', async ({ page }) => {
  const jobs = createInitialMockJobs().map((job) =>
    job.id === 2 ? { ...job, retention_count: 0, retention_days: 0 } : job,
  );
  await setupVaultMockApi(page, { jobs });
  await page.goto('/#/jobs');

  for (let round = 0; round < 2; round++) {
    await page.getByRole('button', { name: 'Edit job: VM Backups' }).click();
    const dialog = page.getByRole('dialog', { name: 'Edit Job' });
    await expect(dialog.getByLabel('Keep Last')).toHaveValue('0');
    await expect(dialog.getByLabel('Keep For')).toHaveValue('0');
    await expect(dialog.getByText('Keeps every backup').first()).toBeVisible();

    const put = page.waitForRequest((r) => r.method() === 'PUT' && /\/api\/v1\/jobs\/2$/.test(new URL(r.url()).pathname));
    await dialog.getByRole('button', { name: 'Save Changes', exact: true }).click();
    const body = (await put).postDataJSON();
    expect(body.retention_count).toBe(0);
    expect(body.retention_days).toBe(0);
    await expect(dialog).toBeHidden();
  }
});
