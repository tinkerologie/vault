import { test, expect, type Page } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';

interface MigrationMockState {
  detected: boolean;
  hasExistingSession: boolean;
  verified: boolean;
  imported: boolean;
  reconstructed: boolean;
  completed: boolean;
}

function buildSession(state: MigrationMockState) {
  const status = state.completed
    ? 'completed'
    : state.imported
      ? 'ready_for_backup'
      : 'discovered';

  return {
    id: 42,
    source_identity: 'appdata.backup:/boot/config/plugins/appdata.backup/config.json',
    source_kind: 'appdata.backup',
    config_path: '/boot/config/plugins/appdata.backup/config.json',
    status,
    needs_attention: !state.verified,
    warnings: [
      {
        code: 'hook_scripts_not_migrated',
        severity: 'warning',
        message: 'Custom pre/post hook scripts were detected and will not be executed automatically.',
      },
    ],
    summary: {
      schedule_count: 1,
      set_count: 1,
      sets_ok: 1,
      sets_failed: 0,
      sets_incomplete: 0,
      sets_flash_only: 0,
      sets_unavailable: 0,
      imported_set_count: state.imported ? 1 : 0,
      artifact_count: 2,
      container_archives: 1,
      templates: 1,
      extra_files: 0,
      vm_metadata: 0,
      flash_backups: 0,
      unsupported_count: 0,
      total_size_bytes: 2048000,
      warning_count: 1,
      artifacts_unchecked: state.verified ? 0 : 2,
      artifacts_checking: 0,
      artifacts_verified: state.verified ? 2 : 0,
      artifacts_unverified: 0,
      artifacts_failed: 0,
      artifacts_unavailable: 0,
    },
    schedules: [
      {
        id: 1,
        schedule_key: 'main',
        source_root: '/mnt/user/backups/appdata',
        label: 'Main Schedule',
        legacy_job_id: state.imported ? 101 : 0,
        production_job_id: state.reconstructed ? 202 : 0,
        production_dest_id: state.reconstructed ? 2 : 0,
        proposed_legacy_job_name: 'AppData Backup (Imported)',
        proposed_production_job_name: 'AppData Backup',
        proposed_dest_name: 'Vault AppData Backups',
        settings_summary: {
          settings_version: 3,
          schedule_key: 'main',
          label: 'Main Schedule',
          destination: '/mnt/user/backups/appdata',
          frequency: 'daily',
          frequency_hour: 3,
          frequency_minute: 0,
          container_order: ['mosquitto'],
        },
        preview_containers: ['mosquitto'],
        preview_items: [
          {
            key: 'container:mosquitto',
            item_type: 'container',
            item_name: 'mosquitto',
            group: '',
            stale: false,
            pre_checked: true,
          },
        ],
        missing_containers: [],
        notes: [
          {
            key: 'hook_scripts',
            category: 'scripts',
            title: 'Custom hook scripts require manual review',
            description: 'AppData Backup had custom hook slots configured; Vault will not execute them automatically.',
          },
        ],
        review_status: 'completed',
        validation_status: 'pending',
        readiness_status: 'ready_for_backup',
        schedule_locked: false,
        schedule_enabled: false,
      },
    ],
    sets: [
      {
        id: 10,
        schedule_key: 'main',
        set_name: 'ab_20260401_030000',
        set_path: '/mnt/user/backups/appdata/ab_20260401_030000',
        original_timestamp: '2026-04-01T03:00:00Z',
        set_state: 'ok',
        flash_only: false,
        size_bytes: 2048000,
        available: true,
        imported_restore_point_id: state.imported ? 701 : 0,
        warnings: [],
        artifacts: [
          {
            id: 100,
            set_id: 10,
            artifact_name: 'mosquitto.tar.gz',
            artifact_type: 'container_archive',
            container_name: 'mosquitto',
            compression: 'gzip',
            size_bytes: 2044000,
            integrity_status: state.verified ? 'verified' : 'unchecked',
            available: true,
            supported: true,
            warnings: [],
          },
          {
            id: 101,
            set_id: 10,
            artifact_name: 'my-mosquitto.xml',
            artifact_type: 'template',
            container_name: 'mosquitto',
            size_bytes: 4000,
            integrity_status: state.verified ? 'verified' : 'unchecked',
            available: true,
            supported: true,
            warnings: [],
          },
        ],
      },
    ],
    reviews: [],
    cutover_confirmed_at: state.completed ? '2026-04-15T10:30:00Z' : null,
    created_at: '2026-04-15T09:00:00Z',
    updated_at: '2026-04-15T10:30:00Z',
  };
}

async function setupMigrationMocks(page: Page, state: MigrationMockState) {
  await setupVaultMockApi(page);

  await page.route('**/api/v1/migrations/appdata/**', async (route) => {
    const url = new URL(route.request().url());
    const path = url.pathname;
    const method = route.request().method();

    if (path.endsWith('/detect') && method === 'GET') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          detected: state.detected,
          sources: state.detected
            ? [
                {
                  source_kind: 'appdata.backup',
                  config_path: '/boot/config/plugins/appdata.backup/config.json',
                  readable: true,
                  schedules: [
                    {
                      schedule_key: 'main',
                      label: 'Main Schedule',
                      source_root: '/mnt/user/backups/appdata',
                      accessible: true,
                    },
                  ],
                  warnings: [],
                },
              ]
            : [],
        }),
      });
    }

    if (path.endsWith('/sessions') && method === 'GET') {
      const sess = buildSession(state);
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          sessions: state.hasExistingSession
            ? [
                {
                  id: sess.id,
                  source_identity: sess.source_identity,
                  source_kind: sess.source_kind,
                  config_path: sess.config_path,
                  status: sess.status,
                  needs_attention: sess.needs_attention,
                  summary: sess.summary,
                  created_at: sess.created_at,
                  updated_at: sess.updated_at,
                },
              ]
            : [],
        }),
      });
    }

    if (path.endsWith('/sessions/discover') && method === 'POST') {
      state.hasExistingSession = true;
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(buildSession(state)),
      });
    }

    if (path.match(/\/sessions\/\d+$/) && method === 'GET') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(buildSession(state)),
      });
    }

    if (path.match(/\/sessions\/\d+\/verify$/) && method === 'POST') {
      state.verified = true;
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          background: false,
          status: 'completed',
          total: 2,
          processed: 2,
          verified: 2,
          unverified: 0,
          failed: 0,
          unavailable: 0,
          skipped: 0,
          session: buildSession(state),
        }),
      });
    }

    if (path.match(/\/artifacts\/\d+\/contents$/) && method === 'GET') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          artifact_id: 100,
          artifact_name: 'mosquitto.tar.gz',
          total_entries: 1,
          entries: [
            { path: 'mnt/user/appdata/mosquitto/mosquitto.conf', size: 128, is_dir: false },
          ],
          truncated: false,
        }),
      });
    }

    if (path.match(/\/sessions\/\d+\/import$/) && method === 'POST') {
      state.imported = true;
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          imported_sets: 1,
          reused_sets: 0,
          created_jobs: 1,
          reused_jobs: 0,
          imported_restore_points: [{ set_id: 10, restore_point_id: 701, job_id: 101 }],
          session: buildSession(state),
        }),
      });
    }

    if (path.match(/\/sessions\/\d+\/reconstruct$/) && method === 'POST') {
      state.reconstructed = true;
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          session: buildSession(state),
          schedules: [
            {
              schedule_key: 'main',
              mode: 'create_new',
              production_job_id: 202,
              production_job_name: 'AppData Backup',
              production_dest_id: 2,
              production_dest_name: 'Offsite S3',
              schedule_cron: '0 3 * * *',
              container_count: 1,
              added_item_count: 1,
            },
          ],
        }),
      });
    }

    if (path.match(/\/sessions\/\d+\/complete$/) && method === 'POST') {
      state.completed = true;
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          session: buildSession(state),
          already_completed: false,
          cutover_confirmed_at: '2026-04-15T10:30:00Z',
        }),
      });
    }

    return route.fulfill({ status: 404, contentType: 'application/json', body: JSON.stringify({ error: 'not mocked' }) });
  });
}

test.describe('AppData Backup Guided Migration', () => {
  test('shows dismissible Dashboard discovery banner and completes 4-step migration wizard', async ({ page }) => {
    const state: MigrationMockState = {
      detected: true,
      hasExistingSession: false,
      verified: false,
      imported: false,
      reconstructed: false,
      completed: false,
    };
    await setupMigrationMocks(page, state);

    // 1. Dashboard discovery banner guides new user to #/migration.
    await page.goto('/#/');
    const banner = page.getByRole('region', { name: /AppData Backup migration available/i });
    await expect(banner).toBeVisible();
    await banner.getByRole('link', { name: /Start Guided Migration/i }).click();
    await expect(page).toHaveURL(/#\/migration/);

    // 2. Step 1 (Detect) -> Step 2 (Scan & Verify).
    await expect(page.getByRole('heading', { name: 'AppData Backup Migration' })).toBeVisible();
    await page.getByRole('button', { name: /^Scan$/i }).click();
    await expect(page.getByText('ab_20260401_030000')).toBeVisible();
    await expect(page.getByText(/Discovery Warnings/i)).toBeVisible();

    await page.getByRole('button', { name: 'Verify All' }).click();
    await expect(page.getByText('Verified').first()).toBeVisible();

    // 3. Step 3 (Migrate & Convert): review checklist, select mandatory writable Destination, and commit.
    await page.getByRole('button', { name: /Continue to Import/i }).click();
    await expect(page.getByRole('heading', { name: /Migrate & Convert to Vault/i })).toBeVisible();
    await expect(page.getByRole('heading', { name: /Convert to Vault Job/i })).toBeVisible();
    await expect(page.getByText(/Custom hook scripts require manual review/i)).toBeVisible();
    await expect(page.getByLabel('Include container mosquitto')).toBeChecked();

    const destSelect = page.getByLabel(/Storage Destination/i);
    await expect(destSelect).toHaveValue('');
    await destSelect.selectOption('2');

    await page.getByRole('button', { name: /^Migrate & Convert$/i }).click();

    // 4. Step 4 (Finish): auto-completes session and shows summary + Restore link + Future Vault Job + reminder.
    await expect(page.getByRole('heading', { name: /Migration Complete/i })).toBeVisible();
    await expect(page.getByText(/1 backup set/i)).toBeVisible();
    await expect(page.getByRole('link', { name: /View & Restore Imported Backups/i })).toHaveAttribute(
      'href',
      '#/restore?job=101',
    );
    await expect(page.getByRole('heading', { name: /Future Vault Jobs/i })).toBeVisible();
    await expect(page.getByText('AppData Backup', { exact: true })).toBeVisible();
    await expect(page.getByText(/disable your old AppData Backup plugin/i)).toBeVisible();
  });

  // Undefined bg-primary / text-on-primary classes rendered these transparent (#881).
  test('paints the current step and the verification progress with Vault tokens', async ({ page }) => {
    const state: MigrationMockState = {
      detected: true,
      hasExistingSession: false,
      verified: false,
      imported: false,
      reconstructed: false,
      completed: false,
    };
    await setupMigrationMocks(page, state);
    await page.goto('/#/migration');
    await page.getByRole('button', { name: /^Scan$/i }).click();
    await page.getByRole('button', { name: 'Verify All' }).click();
    await expect(page.getByText('Verified').first()).toBeVisible();

    const transparent = 'rgba(0, 0, 0, 0)';
    const current = page.locator('button[aria-current="step"]');
    await expect(current).toHaveCount(1);
    expect(await current.evaluate((el) => getComputedStyle(el).backgroundColor)).not.toBe(transparent);
    const badge = current.locator('span').first();
    expect(await badge.evaluate((el) => getComputedStyle(el).backgroundColor)).not.toBe(transparent);

    const fill = page.getByRole('progressbar', { name: 'Archive verification progress' }).locator('div').first();
    expect(await fill.evaluate((el) => getComputedStyle(el).backgroundColor)).not.toBe(transparent);
    // The width animates (200 ms), so wait for it rather than reading the first frame.
    await expect.poll(() => fill.evaluate((el) => el.getBoundingClientRect().width)).toBeGreaterThan(0);
  });

  test('supports keyboard resume and mobile viewport (390x844) without horizontal overflow', async ({ page }) => {
    const state: MigrationMockState = {
      detected: true,
      hasExistingSession: true,
      verified: true,
      imported: false,
      reconstructed: false,
      completed: false,
    };
    await setupMigrationMocks(page, state);
    await page.setViewportSize({ width: 390, height: 844 });

    await page.goto('/#/migration');
    const resumeBtn = page.getByRole('button', { name: /^Resume$/i });
    await expect(resumeBtn).toBeVisible();
    await resumeBtn.focus();
    await page.keyboard.press('Enter');

    await expect(page.getByText('ab_20260401_030000')).toBeVisible();
    await page.getByRole('button', { name: /Continue to Import/i }).click();
    await expect(page.getByRole('heading', { name: /Migrate & Convert to Vault/i })).toBeVisible();

    const hasOverflow = await page.evaluate(
      () => document.documentElement.scrollWidth > document.documentElement.clientWidth + 2
    );
    expect(hasOverflow).toBe(false);
  });
});
