import { render, screen, fireEvent } from '@testing-library/svelte'
import { describe, it, expect, vi } from 'vitest'
import ImportStep from './ImportStep.svelte'

const baseSession = {
  id: 7,
  source_kind: 'appdata.backup',
  status: 'needs_attention',
  needs_attention: true,
  schedules: [
    {
      id: 1,
      schedule_key: 'main',
      label: 'Main schedule',
      source_root: '/mnt/user/appdatabackups',
      proposed_legacy_job_name: 'AppData Backup (Legacy)',
    },
  ],
  sets: [
    {
      id: 11,
      schedule_key: 'main',
      set_name: 'ab_20260115_030000',
      set_state: 'ok',
      size_bytes: 2048,
      available: true,
      imported_restore_point_id: 0,
      warnings: [],
      artifacts: [
        {
          id: 101,
          artifact_name: 'plex.tar.gz',
          artifact_type: 'container_archive',
          available: true,
          supported: true,
          integrity_status: 'verified',
        },
      ],
    },
    {
      id: 12,
      schedule_key: 'main',
      set_name: 'ab_20260116_030000-failed',
      set_state: 'failed',
      size_bytes: 1024,
      available: true,
      imported_restore_point_id: 0,
      warnings: [
        { code: 'set_failed', severity: 'warning', message: 'Backup set ended with errors.' },
      ],
      artifacts: [
        {
          id: 102,
          artifact_name: 'sonarr.tar.zst',
          artifact_type: 'container_archive',
          available: true,
          supported: true,
          integrity_status: 'unverified',
        },
        {
          id: 103,
          artifact_name: 'mystery.bin',
          artifact_type: 'unknown',
          available: true,
          supported: false,
          integrity_status: 'unverified',
        },
      ],
    },
  ],
}

describe('ImportStep', () => {
  it('allows selecting sets, shows partial-import warnings, and submits selected set IDs', async () => {
    const onImport = vi.fn().mockResolvedValue({ imported_sets: 2, reused_sets: 0 })
    render(ImportStep, { props: { session: baseSession, onImport } })

    expect(screen.getByText('ab_20260115_030000')).toBeTruthy()
    expect(screen.getByText('ab_20260116_030000-failed')).toBeTruthy()
    expect(screen.getByText(/Backup set ended with errors/)).toBeTruthy()
    expect(screen.getByText(/unknown or unsupported format/)).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: /Select All Available/i }))
    const importBtn = screen.getByRole('button', { name: /Import Selected \(2\)/i })
    await fireEvent.click(importBtn)

    expect(onImport).toHaveBeenCalledWith({
      set_ids: [11, 12],
      confirm_conflicts: false,
    })
  })

  it('renders name conflicts and supports custom rename and confirm-suggested resolution', async () => {
    const onImport = vi.fn()
    const conflictResult = {
      conflicts: [
        {
          schedule_key: 'main',
          resource_type: 'job',
          proposed_name: 'AppData Backup (Legacy)',
          suggested_name: 'AppData Backup (Legacy) (Migration #7)',
          existing_id: 3,
          reason: 'A Vault Job named "AppData Backup (Legacy)" already exists and will not be modified.',
        },
      ],
    }

    render(ImportStep, {
      props: {
        session: baseSession,
        importResult: conflictResult,
        onImport,
      },
    })

    expect(screen.getByText(/Name conflicts require confirmation/i)).toBeTruthy()
    await fireEvent.click(screen.getByLabelText('Select backup set ab_20260115_030000'))

    // Confirm suggested names
    await fireEvent.click(screen.getByRole('button', { name: /Confirm & Use Suggested Names/i }))
    expect(onImport).toHaveBeenCalledWith({
      set_ids: [11],
      confirm_conflicts: true,
    })

    // Custom rename via override input
    const input = screen.getByLabelText(/Custom name:/i)
    await fireEvent.input(input, { target: { value: 'My Legacy AppData' } })
    await fireEvent.click(screen.getByRole('button', { name: /Retry with Custom Names/i }))
    expect(onImport).toHaveBeenLastCalledWith({
      set_ids: [11],
      confirm_conflicts: false,
      schedule_overrides: {
        main: { legacy_job_name: 'My Legacy AppData' },
      },
    })
  })

  it('shows idempotent re-import / duplicate resume status and Imported badges', () => {
    const importedSession = {
      ...baseSession,
      sets: [
        { ...baseSession.sets[0], imported_restore_point_id: 42 },
        baseSession.sets[1],
      ],
    }
    const resumeResult = {
      imported_sets: 1,
      reused_sets: 1,
      created_jobs: 0,
      reused_jobs: 1,
      created_destinations: 0,
      reused_destinations: 1,
      warnings: [],
    }
    render(ImportStep, {
      props: {
        session: importedSession,
        importResult: resumeResult,
      },
    })

    expect(screen.getByText(/Imported \(RP #42\)/i)).toBeTruthy()
    expect(screen.getByText(/1 imported, 1 already imported \(reused\)/i)).toBeTruthy()
  })

  it('shows source-loss banner and triggers reconnection refresh', async () => {
    const onRefresh = vi.fn()
    const lostSession = {
      ...baseSession,
      status: 'source_unavailable',
      sets: [{ ...baseSession.sets[0], available: false, imported_restore_point_id: 42 }],
    }

    render(ImportStep, {
      props: {
        session: lostSession,
        onRefresh,
      },
    })

    expect(screen.getByText(/Legacy source currently unavailable/i)).toBeTruthy()
    expect(screen.getByText(/preserves all imported Restore Points and prior integrity/i)).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: /Reconnect & Refresh/i }))
    expect(onRefresh).toHaveBeenCalledWith(7)
  })
})
