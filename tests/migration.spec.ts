import { test, expect, type Page } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';

interface MigrationMockState {
  detected: boolean;
  hasExistingSession: boolean;
  verified: boolean;
  imported: boolean;
  reconstructed: boolean;
  reviewResolved: boolean;
  validated: boolean;
  unlocked: boolean;
  cutoverReady: boolean;
  completed: boolean;
}

function buildManualChecklist() {
  return [
    {
      key: 'disable_old_schedules',
      title: 'Disable legacy AppData Backup schedules in Unraid',
      location: 'Unraid WebGUI -> Settings -> Appdata Backup -> Disable schedule',
      detail: 'Stop the old AppData Backup plugin from running overlapping backups once Vault Production Jobs are validated.',
      optional: false,
      manual_only: true,
    },
    {
      key: 'retain_or_remove_plugin',
      title: 'Retain or uninstall the AppData Backup plugin (optional)',
      location: 'Unraid WebGUI -> Plugins -> Installed Plugins -> Appdata Backup -> Remove',
      detail: 'Keep the plugin installed with schedules disabled or remove it manually.',
      optional: true,
      manual_only: true,
    },
    {
      key: 'manage_legacy_archives',
      title: 'Retain or archive legacy ab_* backup folders manually',
      location: 'Your legacy AppData Backup destination folder(s)',
      detail: 'Keep legacy ab_* folders read-only until Vault native retention meets your recovery window.',
      optional: true,
      manual_only: true,
    },
  ];
}

function buildSession(state: MigrationMockState) {
  const status = state.completed
    ? 'completed'
    : state.cutoverReady
      ? 'ready_for_cutover'
      : state.reconstructed && !state.reviewResolved
        ? 'needs_review'
        : state.reconstructed
          ? 'validation_required'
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
        production_dest_id: state.reconstructed ? 12 : 0,
        proposed_legacy_job_name: 'AppData Backup (Legacy)',
        proposed_production_job_name: 'AppData Backup',
        proposed_dest_name: 'Vault AppData Backups',
        review_status: state.reviewResolved ? 'completed' : 'pending',
        validation_status: state.validated ? 'passed' : 'pending',
        readiness_status: state.validated ? 'ready_for_cutover' : 'validation_required',
        archive_verification_status: state.validated ? 'verified' : 'pending',
        restore_drill_status: state.validated ? 'passed' : 'pending',
        schedule_locked: !state.unlocked,
        schedule_enabled: state.unlocked,
        validation: state.reconstructed
          ? {
              id: 1,
              schedule_key: 'main',
              production_job_id: 202,
              backup_run_id: state.validated ? 501 : 0,
              backup_run_status: state.validated ? 'success' : '',
              expected_containers: ['mosquitto'],
              covered_containers: state.validated ? ['mosquitto'] : [],
              missing_containers: state.validated ? [] : ['mosquitto'],
              archive_verification_status: state.validated ? 'verified' : 'pending',
              restore_run_id: state.validated ? 502 : 0,
              restore_run_status: state.validated ? 'success' : '',
              restore_drill_status: state.validated ? 'passed' : 'pending',
              automated_checks: {
                isolated_destination: state.validated ? '/mnt/user/vault-drill' : '',
                archive_readable: state.validated,
                paths_verified: state.validated,
                files_extracted: state.validated,
                container_started: state.validated,
              },
              app_health_checklist: [
                { key: 'data_integrity', label: 'Restored application data integrity verified', required: true, checked: state.validated },
                { key: 'app_boots_cleanly', label: 'Application starts and responds cleanly in isolated test', required: true, checked: state.validated },
                { key: 'config_verified', label: 'Restored configuration, paths, and permissions verified', required: true, checked: state.validated },
              ],
              app_health_confirmed_at: state.validated ? '2026-04-15T10:15:00Z' : null,
              readiness_status: state.validated ? 'ready_for_cutover' : 'validation_required',
              schedule_locked: !state.unlocked,
              schedule_enabled: state.unlocked,
              can_unlock: state.reviewResolved && state.validated,
              gates: [],
              unmet_gates: [],
            }
          : null,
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
    reviews: state.reconstructed
      ? [
          {
            id: 301,
            session_id: 42,
            schedule_key: 'main',
            review_key: 'hook_scripts',
            category: 'hooks',
            title: 'Review legacy hook scripts',
            description: 'AppData Backup had custom hook slots configured; Vault will not execute them automatically.',
            resolution: state.reviewResolved ? 'accepted' : 'pending',
            resolved_at: state.reviewResolved ? '2026-04-15T10:10:00Z' : null,
          },
        ]
      : [],
    cutover_confirmed_at: state.completed ? '2026-04-15T10:30:00Z' : null,
    created_at: '2026-04-15T09:00:00Z',
    updated_at: '2026-04-15T10:30:00Z',
  };
}

function buildCutoverSummary(state: MigrationMockState) {
  const ready = state.cutoverReady && state.reviewResolved && state.validated && state.imported;
  const gates = [
    {
      key: 'settings_reviews',
      label: 'Settings reviews completed for every schedule',
      passed: state.reviewResolved,
      reason: state.reviewResolved ? '' : 'schedule "main": 1 settings review item(s) still pending',
    },
    {
      key: 'fresh_verified_backups',
      label: 'Fresh verified Vault backups covering every selected container',
      passed: state.validated,
      reason: state.validated ? '' : 'schedule "main": no fresh Vault Backup Run recorded yet',
    },
    {
      key: 'restore_drills',
      label: 'Isolated restore drill and application-health confirmation recorded',
      passed: state.validated,
      reason: state.validated ? '' : 'schedule "main": isolated restore drill not recorded yet',
    },
    {
      key: 'legacy_restore_capability',
      label: 'Legacy history imported and restore capability ready',
      passed: state.imported,
      reason: state.imported ? '' : '1 available legacy backup set(s) not yet imported',
    },
    {
      key: 'previous_import_repair',
      label: 'Previous AppData Backup import repair decisions settled',
      passed: state.cutoverReady,
      reason: state.cutoverReady ? '' : '1 eligible previous AppData Backup import record(s) still require repair',
    },
  ];
  const unmetDetails = gates.filter((g) => !g.passed);
  return {
    session_id: 42,
    status: state.completed ? 'completed' : ready ? 'ready_for_cutover' : 'validation_required',
    ready_for_cutover: ready,
    completed: state.completed,
    cutover_confirmed_at: state.completed ? '2026-04-15T10:30:00Z' : null,
    gates,
    unmet_gates: unmetDetails.map((g) => g.reason),
    unmet_gate_details: unmetDetails,
    schedules: [
      {
        schedule_key: 'main',
        label: 'Main Schedule',
        production_job_id: state.reconstructed ? 202 : 0,
        legacy_job_id: state.imported ? 101 : 0,
        review_status: state.reviewResolved ? 'completed' : 'pending',
        archive_verification_status: state.validated ? 'verified' : 'pending',
        restore_drill_status: state.validated ? 'passed' : 'pending',
        readiness_status: ready ? 'ready_for_cutover' : 'validation_required',
        schedule_locked: !state.unlocked,
        schedule_enabled: state.unlocked,
        ready: state.reviewResolved && state.validated,
      },
    ],
    pending_repair_count: state.cutoverReady ? 0 : 1,
    legacy_set_count: 1,
    imported_legacy_set_count: state.imported ? 1 : 0,
    manual_only_notice:
      'Vault performs NONE of these cutover actions automatically. Vault never disables AppData Backup schedules, never uninstalls the AppData Backup plugin, never edits AppData Backup config.json, and never deletes legacy ab_* archives.',
    manual_checklist: buildManualChecklist(),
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
          skipped_sets: 0,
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
          schedules: [{ schedule_key: 'main', production_job_id: 202 }],
        }),
      });
    }

    if (path.match(/\/sessions\/\d+\/reviews\/\d+$/) && method === 'POST') {
      state.reviewResolved = true;
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(buildSession(state)),
      });
    }

    if (path.match(/\/schedules\/[^/]+\/validate$/) && method === 'POST') {
      state.validated = true;
      const sess = buildSession(state);
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          session: sess,
          validation: sess.schedules[0].validation,
        }),
      });
    }

    if (path.match(/\/schedules\/[^/]+\/unlock$/) && method === 'POST') {
      state.unlocked = true;
      const sess = buildSession(state);
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          session: sess,
          validation: sess.schedules[0].validation,
          production_job_id: 202,
          schedule_locked: false,
          schedule_enabled: true,
        }),
      });
    }

    if (path.match(/\/sessions\/\d+\/cutover$/) && method === 'GET') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(buildCutoverSummary(state)),
      });
    }

    if (path.match(/\/sessions\/\d+\/complete$/) && method === 'POST') {
      const summary = buildCutoverSummary(state);
      if (!summary.ready_for_cutover) {
        return route.fulfill({
          status: 409,
          contentType: 'application/json',
          body: JSON.stringify({
            error: 'migration session is not ready for cutover',
            session_id: 42,
            unmet_gates: summary.unmet_gates,
            cutover: summary,
          }),
        });
      }
      state.completed = true;
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          session: buildSession(state),
          cutover: buildCutoverSummary(state),
          cutover_confirmed_at: '2026-04-15T10:30:00Z',
        }),
      });
    }

    return route.fulfill({ status: 404, contentType: 'application/json', body: JSON.stringify({ error: 'not mocked' }) });
  });
}

test.describe('AppData Backup Guided Migration', () => {
  test('shows dismissible Dashboard discovery banner and completes full migration journey with cutover gating', async ({ page }) => {
    const state: MigrationMockState = {
      detected: true,
      hasExistingSession: false,
      verified: false,
      imported: false,
      reconstructed: false,
      reviewResolved: false,
      validated: false,
      unlocked: false,
      cutoverReady: false,
      completed: false,
    };
    await setupMigrationMocks(page, state);

    // 1. Dashboard discovery banner guides new user to #/migration.
    await page.goto('/#/');
    const banner = page.getByRole('region', { name: /AppData Backup migration available/i });
    await expect(banner).toBeVisible();
    await banner.getByRole('link', { name: /Start Guided Migration/i }).click();
    await expect(page).toHaveURL(/#\/migration/);

    // 2. Discovery -> Inventory -> Verify -> Browse.
    await expect(page.getByRole('heading', { name: 'AppData Backup Migration' })).toBeVisible();
    await page.getByRole('button', { name: /Scan Detected Source/i }).click();
    await expect(page.getByText('ab_20260401_030000')).toBeVisible();
    await expect(page.getByText(/Discovery Warnings/i)).toBeVisible();

    await page.getByRole('button', { name: 'Verify All' }).click();
    await expect(page.getByRole('button', { name: 'Browse contents of mosquitto.tar.gz' })).toBeVisible();
    await page.getByRole('button', { name: 'Browse contents of mosquitto.tar.gz' }).click();
    await expect(page.getByText('mosquitto.conf')).toBeVisible();
    await page.keyboard.press('Escape');

    // 3. Tab 2: Import Legacy History.
    await page.getByRole('tab', { name: /2\. Import Legacy History/i }).click();
    await page.getByRole('button', { name: 'Select All Available' }).click();
    await page.getByRole('button', { name: /Import Selected \(1\)/i }).click();

    // 4. Tab 3: Reconstruct Production Jobs & resolve review.
    await page.getByRole('tab', { name: /3\. Production Jobs & Review/i }).click();
    await page.getByRole('button', { name: /Reconstruct Production Jobs/i }).click();
    await expect(page.getByText('Review legacy hook scripts')).toBeVisible();
    await page.getByRole('button', { name: /Accept Review legacy hook scripts/i }).click();

    // 5. Tab 4: Validate & Unlock.
    await page.getByRole('tab', { name: /4\. Validate & Unlock/i }).click();
    await page.getByRole('button', { name: /Save Validation Evidence|Save Evidence/i }).first().click();
    await page.getByRole('button', { name: /Unlock Schedule/i }).first().click();

    // 6. Tab 5: Cutover readiness refusal when pending repair gate is unmet.
    await page.getByRole('tab', { name: /5\. Cutover & Complete/i }).click();
    await expect(page.getByText(/Not Ready \(1 gate unmet\)/i)).toBeVisible();
    await expect(page.getByText(/Vault performs NONE of these cutover actions automatically/i)).toBeVisible();
    await expect(page.getByRole('button', { name: /Mark Migration Completed/i })).toBeDisabled();

    // 7. Settle pending repair gate & re-check -> Ready for Cutover -> explicit confirmation -> Completed!
    state.cutoverReady = true;
    await page.getByRole('button', { name: /Re-check Readiness/i }).click();
    await expect(page.getByText('Ready for Cutover')).toBeVisible();

    const completeBtn = page.getByRole('button', { name: /Mark Migration Completed/i });
    await expect(completeBtn).toBeDisabled();

    await page.getByRole('checkbox').check();
    await expect(completeBtn).toBeEnabled();
    await completeBtn.click();

    await expect(
      page.getByRole('status').filter({ hasText: 'Migration Session Completed' })
    ).toBeVisible();
  });

  test('supports keyboard resume and mobile viewport (390x844) without horizontal overflow', async ({ page }) => {
    const state: MigrationMockState = {
      detected: true,
      hasExistingSession: true,
      verified: true,
      imported: true,
      reconstructed: true,
      reviewResolved: true,
      validated: true,
      unlocked: true,
      cutoverReady: true,
      completed: false,
    };
    await setupMigrationMocks(page, state);
    await page.setViewportSize({ width: 390, height: 844 });

    await page.goto('/#/migration');
    const resumeBtn = page.getByRole('button', { name: 'Resume Session' });
    await expect(resumeBtn).toBeVisible();
    await resumeBtn.focus();
    await page.keyboard.press('Enter');

    const cutoverTab = page.getByRole('tab', { name: /5\. Cutover & Complete/i });
    await expect(cutoverTab).toBeVisible();
    await cutoverTab.focus();
    await page.keyboard.press('Enter');

    await expect(page.getByText('Manual Cutover Checklist')).toBeVisible();
    await expect(page.getByText(/Disable legacy AppData Backup schedules in Unraid/i)).toBeVisible();

    const hasOverflow = await page.evaluate(
      () => document.documentElement.scrollWidth > document.documentElement.clientWidth + 2
    );
    expect(hasOverflow).toBe(false);
  });
});
