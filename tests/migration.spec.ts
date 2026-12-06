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
  backupRunId?: number;
  restoreRunId?: number;
  isolatedDestination?: string;
  automatedChecksPassed?: boolean;
  appHealthConfirmed?: boolean;
  unlocked: boolean;
  cutoverReady: boolean;
  completed: boolean;
}

function buildValidationUnmetGates(state: MigrationMockState) {
  const backupRunId = state.backupRunId ?? (state.validated ? 501 : 0);
  const restoreRunId = state.restoreRunId ?? (state.validated ? 502 : 0);
  const isolatedDest = state.isolatedDestination ?? (state.validated ? '/mnt/user/vault-drill' : '');
  const checksPassed = state.automatedChecksPassed ?? state.validated;
  const healthConfirmed = state.appHealthConfirmed ?? state.validated;

  const unmet: Array<{ key: string; label: string; reason: string }> = [];
  if (!state.reviewResolved) {
    unmet.push({
      key: 'settings_reviews',
      label: 'Settings reviews completed',
      reason: 'Resolve all pending settings review items before unlocking.',
    });
  }
  if (!backupRunId) {
    unmet.push({
      key: 'fresh_backup',
      label: 'Fresh verified Vault Backup Run',
      reason: 'Record a successful fresh Vault Backup Run ID.',
    });
  }
  if (!restoreRunId || !isolatedDest || !checksPassed) {
    unmet.push({
      key: 'isolated_restore_drill',
      label: 'Isolated Restore Drill',
      reason: 'Record a successful isolated Restore Run ID, destination, and automated drill checks.',
    });
  }
  if (!healthConfirmed) {
    unmet.push({
      key: 'app_health_confirmed',
      label: 'Application-Health Confirmation',
      reason: 'Confirm all required application-health checks after the isolated restore drill.',
    });
  }
  return {
    backupRunId,
    restoreRunId,
    isolatedDest,
    checksPassed,
    healthConfirmed,
    unmet,
    canUnlock: unmet.length === 0,
  };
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
          ? (() => {
              const v = buildValidationUnmetGates(state);
              const drillPassed = v.restoreRunId > 0 && Boolean(v.isolatedDest) && v.checksPassed;
              const backupPassed = v.backupRunId > 0;
              return {
                id: 1,
                schedule_key: 'main',
                production_job_id: 202,
                backup_run_id: v.backupRunId,
                backup_run_status: backupPassed ? 'success' : '',
                expected_containers: ['mosquitto'],
                covered_containers: backupPassed ? ['mosquitto'] : [],
                missing_containers: backupPassed ? [] : ['mosquitto'],
                archive_verification_status: backupPassed ? 'verified' : 'pending',
                restore_run_id: v.restoreRunId,
                restore_run_status: drillPassed ? 'success' : '',
                restore_drill_status: drillPassed ? 'passed' : 'pending',
                automated_checks: {
                  isolated_destination: v.isolatedDest,
                  archive_readable: v.checksPassed,
                  paths_verified: v.checksPassed,
                  files_extracted: v.checksPassed,
                  container_started: v.checksPassed,
                },
                app_health_checklist: [
                  { key: 'data_integrity', label: 'Restored application data integrity verified', required: true, checked: v.healthConfirmed },
                  { key: 'app_boots_cleanly', label: 'Application starts and responds cleanly in isolated test', required: true, checked: v.healthConfirmed },
                  { key: 'config_verified', label: 'Restored configuration, paths, and permissions verified', required: true, checked: v.healthConfirmed },
                ],
                app_health_confirmed_at: v.healthConfirmed ? '2026-04-15T10:15:00Z' : null,
                readiness_status: v.canUnlock ? 'ready_for_cutover' : 'validation_required',
                schedule_locked: !state.unlocked,
                schedule_enabled: state.unlocked,
                can_unlock: v.canUnlock,
                gates: [],
                unmet_gates: v.unmet,
              };
            })()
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
      const body = (route.request().postDataJSON() || {}) as Record<string, any>;
      if (typeof body.backup_run_id === 'number' && body.backup_run_id > 0) {
        state.backupRunId = body.backup_run_id;
      }
      if (typeof body.restore_run_id === 'number' && body.restore_run_id > 0) {
        state.restoreRunId = body.restore_run_id;
      }
      if (typeof body.isolated_destination === 'string' && body.isolated_destination.trim() !== '') {
        state.isolatedDestination = body.isolated_destination.trim();
      }
      const checks = (body.automated_checks || {}) as Record<string, any>;
      if (
        checks.archive_readable === true &&
        checks.paths_verified === true &&
        checks.files_extracted === true &&
        (checks.container_started === true || (checks.container_start_skipped === true && String(checks.container_start_reason || '').trim() !== ''))
      ) {
        state.automatedChecksPassed = true;
      }
      if (body.confirm_app_health === true) {
        const checklist = Array.isArray(body.app_health_checklist) ? body.app_health_checklist : [];
        const allReqChecked = checklist.length > 0 && checklist.every((item: any) => !item.required || item.checked === true);
        if (allReqChecked) {
          state.appHealthConfirmed = true;
        }
      }
      const v = buildValidationUnmetGates(state);
      state.validated = v.canUnlock;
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
      const v = buildValidationUnmetGates(state);
      if (!v.canUnlock) {
        return route.fulfill({
          status: 409,
          contentType: 'application/json',
          body: JSON.stringify({
            error: 'schedule unlock blocked by unmet validation gates',
            unmet_gates: v.unmet,
          }),
        });
      }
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

    // 5. Tab 4: Validate & Unlock — verify gates block unlock until real evidence & health checks are submitted.
    await page.getByRole('tab', { name: /4\. Validate & Unlock/i }).click();
    const unlockBtn = page.getByRole('button', { name: /Unlock Schedule/i }).first();
    const confirmHealthBtn = page.getByRole('button', { name: /Confirm Application Health/i }).first();

    // Blank submission must NOT satisfy gates or enable unlock.
    await expect(unlockBtn).toBeDisabled();
    await expect(confirmHealthBtn).toBeDisabled();
    await page.getByRole('button', { name: /Save Validation Evidence/i }).first().click();
    await expect(unlockBtn).toBeDisabled();

    // Direct API unlock attempt before gates are met must be refused with 409 + unmet_gates.
    const refusedUnlock = await page.evaluate(async () => {
      const res = await fetch('/api/v1/migrations/appdata/sessions/42/schedules/main/unlock', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ enable_schedule: true }),
      });
      return { status: res.status, body: await res.json() };
    });
    expect(refusedUnlock.status).toBe(409);
    expect(refusedUnlock.body.unmet_gates.length).toBeGreaterThan(0);

    // Fill real Backup Run ID, Restore Run ID, Isolated Destination, and automated drill checks.
    await page.getByLabel('Fresh Backup Run ID').fill('501');
    await page.getByLabel('Isolated Restore Run ID').fill('502');
    await page.getByLabel('Isolated Restore Destination').fill('/mnt/user/vault-drill');
    await page.getByLabel('Archive readable').check();
    await page.getByLabel('Paths verified').check();
    await page.getByLabel('Files extracted to isolated destination').check();
    await page.getByLabel('Test container started cleanly').check();
    await page.getByRole('button', { name: /Save Validation Evidence/i }).first().click();

    // Unlock must still stay blocked until explicit application-health confirmation is completed.
    await expect(unlockBtn).toBeDisabled();

    // Check all required application-health items and confirm.
    await page.getByLabel(/Restored application data integrity verified/i).check();
    await page.getByLabel(/Application starts and responds cleanly in isolated test/i).check();
    await page.getByLabel(/Restored configuration, paths, and permissions verified/i).check();
    await expect(confirmHealthBtn).toBeEnabled();
    await confirmHealthBtn.click();

    await expect(unlockBtn).toBeEnabled();
    await unlockBtn.click();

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
