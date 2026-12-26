import { render, screen, fireEvent, waitFor } from '@testing-library/svelte'
import { describe, it, expect, vi, beforeEach } from 'vitest'

vi.mock('../lib/api.js', () => ({
  api: {
    detectAppdataMigration: vi.fn(),
    listAppdataMigrationSessions: vi.fn(),
    discoverAppdataMigration: vi.fn(),
    getAppdataMigrationSession: vi.fn(),
    refreshAppdataMigrationSession: vi.fn(),
    verifyMigrationSession: vi.fn(),
    cancelAppdataMigrationOperation: vi.fn(),
    importMigrationSets: vi.fn(),
    reconstructMigrationJobs: vi.fn(),
    completeMigrationSession: vi.fn(),
    listJobs: vi.fn(),
    listStorage: vi.fn(),
    getJob: vi.fn(),
    updateJob: vi.fn(),
    runJob: vi.fn(),
  },
}))

import { api } from '../lib/api.js'
import Migration from './Migration.svelte'

const sampleSession = {
  id: 7,
  source_identity: 'appdata:1234',
  source_kind: 'appdata.backup',
  config_path: '/boot/config/plugins/appdata.backup/config.json',
  status: 'needs_attention',
  needs_attention: true,
  warnings: [
    {
      code: 'hook_scripts_present',
      severity: 'info',
      message:
        'Main schedule defines 1 custom hook script slot(s); scripts are never executed or imported automatically.',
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
    imported_set_count: 0,
    artifact_count: 2,
    container_archives: 1,
    templates: 0,
    extra_files: 0,
    vm_metadata: 0,
    flash_backups: 0,
    unsupported_count: 1,
    total_size_bytes: 2048,
    warning_count: 2,
  },
  schedules: [
    {
      id: 1,
      schedule_key: 'main',
      source_root: '/mnt/user/appdatabackups',
      label: 'Main schedule',
      proposed_production_job_name: 'AppData Backup',
      proposed_dest_name: 'Vault AppData Backups',
      settings_summary: {
        settings_version: 3,
        backup_method: 'oneAfterTheOther',
        compression: 'yesMulticore',
        frequency: 'weekly',
        configured_hook_slots: ['preRunScript'],
      },
      notes: [],
      missing_containers: [],
    },
  ],
  sets: [
    {
      id: 11,
      schedule_key: 'main',
      set_name: 'ab_20261206_153052',
      set_path: '/mnt/user/appdatabackups/ab_20261206_153052',
      original_timestamp: '2026-12-06T15:30:52Z',
      set_state: 'ok',
      flash_only: false,
      size_bytes: 2048,
      available: true,
      warnings: [],
      artifacts: [
        {
          id: 101,
          set_id: 11,
          artifact_name: 'mosquitto.tar.zst',
          artifact_type: 'container_archive',
          container_name: 'mosquitto',
          compression: 'zstd',
          size_bytes: 1024,
          sha256_expected: 'abc123',
          integrity_status: 'unverified',
          available: true,
          supported: true,
          warnings: [],
        },
        {
          id: 102,
          set_id: 11,
          artifact_name: 'notes.bak',
          artifact_type: 'unknown',
          compression: '',
          size_bytes: 1024,
          sha256_expected: '',
          integrity_status: 'unverified',
          available: true,
          supported: false,
          warnings: [{ code: 'unknown_artifact', severity: 'warning', message: 'Unrecognized file' }],
        },
      ],
    },
  ],
}

describe('Migration page (4-step linear wizard)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.listJobs.mockResolvedValue([])
    api.listStorage.mockResolvedValue([
      { id: 12, name: 'Local Vault Dest', type: 'local', read_only: false },
    ])
  })

  it('walks end-to-end through Detect → Scan & Verify → Import → Finish with zero Legacy/Production Job copy', async () => {
    api.detectAppdataMigration.mockResolvedValue({
      detected: true,
      sources: [
        {
          source_kind: 'appdata.backup',
          config_path: '/boot/config/plugins/appdata.backup/config.json',
          readable: true,
          schedules: [
            {
              schedule_key: 'main',
              label: 'Main schedule',
              source_root: '/mnt/user/appdatabackups',
              accessible: true,
            },
          ],
          warnings: [],
        },
      ],
    })
    api.listAppdataMigrationSessions.mockResolvedValue({ sessions: [] })
    api.discoverAppdataMigration.mockResolvedValue(sampleSession)

    const importedSession = {
      ...sampleSession,
      status: 'imported',
      summary: { ...sampleSession.summary, imported_set_count: 1 },
      schedules: [{ ...sampleSession.schedules[0], legacy_job_id: 55 }],
      sets: [{ ...sampleSession.sets[0], imported_restore_point_id: 101 }],
    }
    const reconstructedSession = {
      ...importedSession,
      schedules: [{ ...importedSession.schedules[0], production_job_id: 88 }],
    }
    const completedSession = {
      ...reconstructedSession,
      status: 'completed',
    }

    api.importMigrationSets.mockResolvedValue({
      session: importedSession,
      imported_sets: 1,
      reused_sets: 0,
      created_jobs: 1,
      reused_jobs: 0,
      imported_restore_points: [{ set_id: 11, restore_point_id: 101, job_id: 55 }],
    })
    api.reconstructMigrationJobs.mockResolvedValue({
      session: reconstructedSession,
      schedules: [
        {
          schedule_key: 'main',
          mode: 'create_new',
          production_job_id: 88,
          production_job_name: 'AppData Backup',
          production_dest_id: 12,
          production_dest_name: 'Local Vault Dest',
          schedule_cron: '0 3 * * 1',
          container_count: 1,
        },
      ],
    })
    api.completeMigrationSession.mockResolvedValue({
      session: completedSession,
      already_completed: false,
    })

    const { container } = render(Migration)

    // Step 1: Detect
    const scanBtn = await screen.findByRole('button', { name: /^Scan$/i })
    expect(screen.getByRole('button', { name: /Detect/i }).getAttribute('aria-current')).toBe('step')
    expect(screen.getByRole('button', { name: /Scan & Verify/i }).disabled).toBe(true)
    expect(screen.getByRole('button', { name: /^(?:3 )?Migrate & Convert$/i }).disabled).toBe(true)
    expect(screen.getByRole('button', { name: /Finish/i }).disabled).toBe(true)
    expect(container.textContent).not.toMatch(/\blegacy\b/i)
    expect(container.textContent).not.toMatch(/production job/i)

    // Advance to Step 2: Scan & Verify
    await fireEvent.click(scanBtn)
    await waitFor(() => {
      expect(api.discoverAppdataMigration).toHaveBeenCalledWith({ mode: 'auto' })
      expect(screen.getByText(/Migration Session #7/)).toBeTruthy()
    })

    expect(screen.getByRole('button', { name: /Scan & Verify/i }).getAttribute('aria-current')).toBe('step')
    expect(screen.getByRole('button', { name: /Detect/i }).disabled).toBe(false)
    expect(screen.getByRole('button', { name: /^(?:3 )?Migrate & Convert$/i }).disabled).toBe(true)
    expect(screen.getByRole('button', { name: /Finish/i }).disabled).toBe(true)
    expect(screen.getByText('ab_20261206_153052')).toBeTruthy()
    expect(screen.getByText('mosquitto.tar.zst')).toBeTruthy()
    expect(screen.queryByRole('button', { name: /Browse Contents/i })).toBeNull()
    expect(container.textContent).not.toMatch(/\blegacy\b/i)
    expect(container.textContent).not.toMatch(/production job/i)

    // Advance to Step 3: Migrate & Convert
    await fireEvent.click(screen.getByRole('button', { name: /Continue to Import/i }))
    await waitFor(() => {
      expect(screen.getByRole('heading', { name: /Migrate & Convert to Vault/i })).toBeTruthy()
    })
    expect(screen.getByRole('button', { name: /^3 Migrate & Convert$/i }).getAttribute('aria-current')).toBe('step')
    expect(screen.getByRole('button', { name: /Scan & Verify/i }).disabled).toBe(false)
    expect(screen.getByRole('button', { name: /Finish/i }).disabled).toBe(true)
    expect(container.textContent).not.toMatch(/\blegacy\b/i)
    expect(container.textContent).not.toMatch(/production job/i)

    // Clicking completed Step 2 in stepper navigates back cleanly
    await fireEvent.click(screen.getByRole('button', { name: /Scan & Verify/i }))
    expect(screen.getByText(/Migration Session #7/)).toBeTruthy()
    // And clicking reached Step 3 returns to Migrate & Convert
    await fireEvent.click(screen.getByRole('button', { name: /^3 Migrate & Convert$/i }))
    const destSelect = await screen.findByLabelText(/Storage Destination/i)
    await waitFor(() => {
      expect(Array.from(destSelect.options).map((o) => o.textContent)).toContain('Local Vault Dest (local)')
    })
    await fireEvent.change(destSelect, { target: { value: '12' } })

    // Advance to Step 4: Finish
    await fireEvent.click(screen.getByRole('button', { name: /^Migrate & Convert$/i }))
    await waitFor(() => {
      expect(api.importMigrationSets).toHaveBeenCalled()
      expect(api.reconstructMigrationJobs).toHaveBeenCalled()
      expect(api.completeMigrationSession).toHaveBeenCalledWith(7, { confirmed: true })
      expect(screen.getByText(/Migration Complete/i)).toBeTruthy()
    })

    expect(screen.getByRole('button', { name: /Finish/i }).getAttribute('aria-current')).toBe('step')
    expect(screen.getByRole('link', { name: /View & Restore Imported Backups/i }).getAttribute('href')).toBe('#/restore?job=55')
    expect(container.textContent).not.toMatch(/\blegacy\b/i)
    expect(container.textContent).not.toMatch(/production job/i)

    // Clicking Step 1 in stepper resets back to Detect cleanly
    await fireEvent.click(screen.getByRole('button', { name: /Detect/i }))
    await waitFor(() => {
      expect(screen.getByRole('button', { name: /^Scan$/i })).toBeTruthy()
    })
  })

  it('supports manual discovery and preserves session state on refresh API error', async () => {
    api.detectAppdataMigration.mockResolvedValue({ detected: false, sources: [] })
    api.listAppdataMigrationSessions.mockResolvedValue({
      sessions: [
        {
          id: 7,
          source_kind: 'manual',
          status: 'discovered',
          needs_attention: false,
          summary: { schedule_count: 1, set_count: 1, artifact_count: 2 },
        },
      ],
    })
    api.discoverAppdataMigration.mockResolvedValue(sampleSession)
    api.refreshAppdataMigrationSession.mockRejectedValue(new Error('Source share offline'))

    render(Migration)

    const sourceInput = await screen.findByLabelText(/Backup folder path/i)
    await fireEvent.input(sourceInput, { target: { value: '/mnt/user/appdatabackups' } })
    await fireEvent.click(screen.getByRole('button', { name: /Scan Custom Location/i }))

    await waitFor(() => {
      expect(api.discoverAppdataMigration).toHaveBeenCalledWith({
        mode: 'manual',
        config_path: '',
        source_path: '/mnt/user/appdatabackups',
      })
      expect(screen.getByText(/Migration Session #7/)).toBeTruthy()
    })

    // Refresh fails -> error alert shown AND session inventory remains visible!
    await fireEvent.click(screen.getByRole('button', { name: /Refresh Inventory/i }))

    await waitFor(() => {
      expect(screen.getByRole('alert').textContent).toContain('Source share offline')
    })
    expect(screen.getByText('ab_20261206_153052')).toBeTruthy()
  })

  it('resumes an existing persisted migration session', async () => {
    api.detectAppdataMigration.mockResolvedValue({ detected: false, sources: [] })
    api.listAppdataMigrationSessions.mockResolvedValue({
      sessions: [
        {
          id: 7,
          source_kind: 'appdata.backup',
          status: 'needs_attention',
          needs_attention: true,
          summary: { schedule_count: 1, set_count: 1, artifact_count: 2 },
        },
      ],
    })
    api.getAppdataMigrationSession.mockResolvedValue(sampleSession)

    render(Migration)

    const resumeBtn = await screen.findByRole('button', { name: /^Resume$/i })
    await fireEvent.click(resumeBtn)

    await waitFor(() => {
      expect(api.getAppdataMigrationSession).toHaveBeenCalledWith(7)
      expect(screen.getByText(/Migration Session #7/)).toBeTruthy()
    })
  })

  it('completes background verification via session polling when WebSocket events are absent', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
      api.detectAppdataMigration.mockResolvedValue({ detected: false, sources: [] })
      api.listAppdataMigrationSessions.mockResolvedValue({
        sessions: [
          {
            id: 7,
            source_kind: 'appdata.backup',
            status: 'discovered',
            needs_attention: false,
            summary: { schedule_count: 1, set_count: 1, artifact_count: 2 },
          },
        ],
      })

      const checkingSession = {
        ...sampleSession,
        active_operation: 'verify',
        sets: [
          {
            ...sampleSession.sets[0],
            artifacts: [
              { ...sampleSession.sets[0].artifacts[0], integrity_status: 'checking' },
              sampleSession.sets[0].artifacts[1],
            ],
          },
        ],
      }
      const verifiedSession = {
        ...sampleSession,
        active_operation: '',
        sets: [
          {
            ...sampleSession.sets[0],
            artifacts: [
              { ...sampleSession.sets[0].artifacts[0], integrity_status: 'verified' },
              sampleSession.sets[0].artifacts[1],
            ],
          },
        ],
      }

      api.getAppdataMigrationSession
        .mockResolvedValueOnce(sampleSession) // initial resume
        .mockResolvedValueOnce(checkingSession) // 1st poll: still running
        .mockResolvedValueOnce(verifiedSession) // 2nd poll: done

      api.verifyMigrationSession.mockResolvedValue({
        background: true,
        status: 'running',
        total: 1,
        skipped: 0,
        session: checkingSession,
      })

      render(Migration)

      const resumeBtn = await screen.findByRole('button', { name: /^Resume$/i })
      await fireEvent.click(resumeBtn)
      await screen.findByText(/Migration Session #7/)

      const verifyBtn = screen.getByRole('button', { name: /Verify All/i })
      await fireEvent.click(verifyBtn)

      await waitFor(() => {
        expect(api.verifyMigrationSession).toHaveBeenCalledWith(7, expect.any(Object))
      })

      // 1st poll: active_operation === 'verify' -> remains busy
      await vi.advanceTimersByTimeAsync(2500)
      await waitFor(() => {
        expect(api.getAppdataMigrationSession).toHaveBeenCalledTimes(2)
      })
      expect(screen.getByRole('button', { name: /Cancel Verification/i })).toBeTruthy()
      expect(screen.getByText(/Verifying backup archives/i)).toBeTruthy()

      // 2nd poll: active_operation === '' and no artifact checking -> completes!
      await vi.advanceTimersByTimeAsync(2500)
      await waitFor(() => {
        expect(api.getAppdataMigrationSession).toHaveBeenCalledTimes(3)
        expect(screen.getByRole('button', { name: /Verify All/i })).toBeTruthy()
      })
      expect(screen.queryByRole('button', { name: /Cancel Verification/i })).toBeNull()
    } finally {
      vi.useRealTimers()
    }
  })

  it('opens Step 4 (Finish) directly when resuming a completed session from Past migrations', async () => {
    const completedSess = {
      ...sampleSession,
      status: 'completed',
      summary: { ...sampleSession.summary, imported_set_count: 1 },
      schedules: [{ ...sampleSession.schedules[0], legacy_job_id: 55, production_job_id: 88 }],
    }
    api.detectAppdataMigration.mockResolvedValue({ detected: false, sources: [] })
    api.listAppdataMigrationSessions.mockResolvedValue({
      sessions: [
        {
          id: 7,
          source_kind: 'appdata.backup',
          status: 'completed',
          needs_attention: false,
          summary: completedSess.summary,
        },
      ],
    })
    api.getAppdataMigrationSession.mockResolvedValue(completedSess)

    render(Migration)

    const pastBtn = await screen.findByRole('button', { name: /Past migrations \(1\)/i })
    await fireEvent.click(pastBtn)
    await fireEvent.click(screen.getByRole('button', { name: /^Open$/i }))

    await waitFor(() => {
      expect(screen.getByRole('heading', { name: /Migration Complete/i })).toBeTruthy()
    })
    expect(screen.getByRole('button', { name: /Finish/i }).getAttribute('aria-current')).toBe('step')
    expect(api.completeMigrationSession).not.toHaveBeenCalled()
  })

  it('starts a completed session at Scan & Verify when its history and Vault Jobs were removed (#1059)', async () => {
    api.detectAppdataMigration.mockResolvedValue({ detected: false, sources: [] })
    api.listAppdataMigrationSessions.mockResolvedValue({
      sessions: [{ id: 7, source_kind: 'manual', status: 'completed', needs_attention: false, summary: sampleSession.summary }],
    })
    api.getAppdataMigrationSession.mockResolvedValue({ ...sampleSession, status: 'completed' })
    render(Migration)
    await fireEvent.click(await screen.findByRole('button', { name: /Past migrations \(1\)/i }))
    await fireEvent.click(screen.getByRole('button', { name: /^Open$/i }))
    await waitFor(() => expect(screen.getByRole('button', { name: /Scan & Verify/i }).getAttribute('aria-current')).toBe('step'))
    expect(screen.queryByRole('heading', { name: /Migration Complete/i })).toBeNull()
  })

  it('shows Convert to Vault Job on previous sessions without a linked Vault Job and converts via the shared modal', async () => {
    const unlinkedSession = {
      ...sampleSession,
      status: 'completed',
      config_path: '',
      source_kind: 'manual',
      summary: { ...sampleSession.summary, imported_set_count: 1 },
      schedules: [
        {
          ...sampleSession.schedules[0],
          legacy_job_id: 55,
          production_job_id: 0,
          preview_items: [
            { key: 'container:mosquitto', item_type: 'container', item_name: 'mosquitto', stale: false, pre_checked: true },
          ],
        },
      ],
    }
    api.detectAppdataMigration.mockResolvedValue({ detected: false, sources: [] })
    api.listAppdataMigrationSessions
      .mockResolvedValueOnce({
        sessions: [
          {
            id: 7,
            source_kind: 'manual',
            status: 'completed',
            needs_attention: false,
            has_imported_history: true,
            has_linked_vault_job: false,
            summary: unlinkedSession.summary,
          },
        ],
      })
      .mockResolvedValueOnce({
        sessions: [
          {
            id: 7,
            source_kind: 'manual',
            status: 'completed',
            needs_attention: false,
            has_imported_history: true,
            has_linked_vault_job: true,
            summary: unlinkedSession.summary,
          },
        ],
      })
    api.getAppdataMigrationSession.mockResolvedValue(unlinkedSession)
    api.reconstructMigrationJobs.mockResolvedValue({
      session: {
        ...unlinkedSession,
        schedules: [{ ...unlinkedSession.schedules[0], production_job_id: 88 }],
      },
      schedules: [
        {
          schedule_key: 'main',
          mode: 'create_new',
          production_job_id: 88,
          production_job_name: 'AppData Backup',
        },
      ],
    })

    render(Migration)

    const pastBtn = await screen.findByRole('button', { name: /Past migrations \(1\)/i })
    await fireEvent.click(pastBtn)

    const convertBtn = screen.getByRole('button', { name: /Convert to Vault Job/i })
    await fireEvent.click(convertBtn)

    await waitFor(() => {
      expect(api.getAppdataMigrationSession).toHaveBeenCalledWith(7)
    })
    const destSelect = await screen.findByLabelText(/Storage Destination/i)
    await waitFor(() => {
      expect(Array.from(destSelect.options).map((o) => o.textContent)).toContain('Local Vault Dest (local)')
    })
    await fireEvent.change(destSelect, { target: { value: '12' } })
    await fireEvent.click(screen.getByRole('button', { name: /Create Vault Job/i }))

    await waitFor(() => {
      expect(api.reconstructMigrationJobs).toHaveBeenCalledWith(7, {
        schedules: [
          {
            schedule_key: 'main',
            mode: 'create_new',
            production_job_name: 'AppData Backup',
            destination_id: 12,
            selected_item_keys: ['container:mosquitto'],
          },
        ],
      })
    })
    expect(await screen.findByText(/Created Vault Job "AppData Backup" from imported history/i)).toBeTruthy()
    await waitFor(() => {
      expect(screen.queryByRole('button', { name: /Convert to Vault Job/i })).toBeNull()
    })
  })
})
