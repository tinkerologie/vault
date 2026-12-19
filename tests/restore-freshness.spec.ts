import { test, expect } from '@playwright/test';
import { createInitialMockJobs, setupVaultMockApi } from './mocks/vault-api';

// Restore wizard step 1 says how fresh and trustworthy each item's newest
// Restore Point is (#927).

test('step 1 cards show the newest Restore Point age, Verified state and out-of-date warning', async ({ page }) => {
  await page.clock.setFixedTime(new Date('2026-12-19T12:00:00Z'));
  const jobs = createInitialMockJobs();
  jobs[0].items[0].latest_restore_point = { created_at: '2026-12-19T11:00:00Z', verified: true, out_of_date: false };
  jobs[0].items[1].latest_restore_point = { created_at: '2026-12-10T12:00:00Z', verified: true, out_of_date: true };
  jobs[0].historical_items = [{ item_name: 'sonarr', item_type: 'container', last_backup_at: '2026-10-01T02:00:00Z', restore_points: 1 }];
  await setupVaultMockApi(page, { jobs });

  const listing = page.waitForRequest(req => req.url().includes('/jobs?details=true&history=true'));
  await page.goto('/#/restore');
  await listing;

  const plex = page.getByRole('button', { name: /^plex/i });
  await expect(plex.locator('[data-freshness="verified"]')).toHaveText(/Latest: 1h ago\s*·\s*Verified/);

  const nextcloud = page.getByRole('button', { name: /^nextcloud/i });
  const warning = nextcloud.locator('[data-freshness="out-of-date"]');
  await expect(warning).toHaveText(/Latest: 9d ago\s*·\s*older than its schedule\s*·\s*Verified/);
  await expect(warning.locator('.text-warning svg')).toBeVisible();

  const sonarr = page.getByRole('button', { name: /^sonarr/i });
  await expect(sonarr).toContainText('No longer in a job');
  await expect(sonarr.locator('[data-freshness]')).toHaveCount(0);
});
