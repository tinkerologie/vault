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
    { code: 'hook_scripts_present', severity: 'info', message: 'Main schedule defines 1 custom hook script slot(s); scripts are never executed or imported automatically.' },
  ],
  summary: {
    schedule_count: 1,
    set_count: 1,
    sets_ok: 1,
    sets_failed: 0,
    sets_incomplete: 0,
    sets_flash_only: 0,
    sets_unavailable: 0,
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
      settings_summary: {
        backup_method: 'oneAfterTheOther',
        compression: 'yesMulticore',
        frequency: 'weekly',
        configured_hook_slots: ['preRunScript'],
      },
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

describe('Migration page', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('supports automatic detection and renders inventory with artifacts and warnings', async () => {
    api.detectAppdataMigration.mockResolvedValue({
      detected: true,
      sources: [
        {
          source_kind: 'appdata.backup',
          config_path: '/boot/config/plugins/appdata.backup/config.json',
          readable: true,
          schedules: [{ schedule_key: 'main', label: 'Main schedule', source_root: '/mnt/user/appdatabackups', accessible: true }],
          warnings: [],
        },
      ],
    })
    api.listAppdataMigrationSessions.mockResolvedValue({ sessions: [] })
    api.discoverAppdataMigration.mockResolvedValue(sampleSession)

    render(Migration)

    const scanBtn = await screen.findByRole('button', { name: /Scan Detected Source/i })
    await fireEvent.click(scanBtn)

    await waitFor(() => {
      expect(api.discoverAppdataMigration).toHaveBeenCalledWith({ mode: 'auto' })
      expect(screen.getByText(/Migration Session #7/)).toBeTruthy()
    })

    expect(screen.getByText('ab_20261206_153052')).toBeTruthy()
    expect(screen.getByText('mosquitto.tar.zst')).toBeTruthy()
    expect(screen.getByText('Container archive')).toBeTruthy()
    expect(screen.getByText('notes.bak')).toBeTruthy()
    expect(screen.getByText('Unsupported')).toBeTruthy()
    expect(screen.getByText(/Hook script slots present/i)).toBeTruthy()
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

    const sourceInput = await screen.findByLabelText(/Backup directory path/i)
    await fireEvent.input(sourceInput, { target: { value: '/mnt/user/appdatabackups' } })
    await fireEvent.click(screen.getByRole('button', { name: /Scan Manual Source/i }))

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

    const resumeBtn = await screen.findByRole('button', { name: /Resume Session/i })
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

      const resumeBtn = await screen.findByRole('button', { name: /Resume Session/i })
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
      expect(screen.getByText(/Verifying legacy archives/i)).toBeTruthy()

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
})
