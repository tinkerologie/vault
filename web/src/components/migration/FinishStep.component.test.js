import { render, screen, fireEvent, waitFor } from '@testing-library/svelte'
import { describe, it, expect, vi, beforeEach } from 'vitest'

vi.mock('../../lib/api.js', () => ({
  api: {
    completeMigrationSession: vi.fn(),
    getJob: vi.fn(),
    updateJob: vi.fn(),
    runJob: vi.fn(),
  },
}))

import { api } from '../../lib/api.js'
import FinishStep from './FinishStep.svelte'

const sampleSession = {
  id: 7,
  source_kind: 'appdata.backup',
  status: 'imported',
  summary: {
    set_count: 2,
    imported_set_count: 2,
  },
  schedules: [
    {
      id: 1,
      schedule_key: 'main',
      label: 'Main schedule',
      legacy_job_id: 55,
      production_job_id: 88,
      proposed_production_job_name: 'AppData Backup',
      schedule_enabled: false,
    },
  ],
  sets: [
    { id: 11, set_name: 'ab_20261206_153052', imported_restore_point_id: 101 },
    { id: 12, set_name: 'ab_20261205_153052', imported_restore_point_id: 102 },
  ],
}

const sampleImportResult = {
  imported_sets: 2,
  reused_sets: 0,
  created_jobs: 1,
  reused_jobs: 0,
  imported_restore_points: [
    { set_id: 11, restore_point_id: 101, job_id: 55 },
  ],
}

const sampleReconstructResult = {
  schedules: [
    {
      schedule_key: 'main',
      mode: 'create_new',
      production_job_id: 88,
      production_job_name: 'AppData Backup',
      production_dest_id: 12,
      production_dest_name: 'Vault AppData Backups',
      schedule_cron: '0 3 * * 1',
      container_count: 4,
    },
  ],
}

describe('FinishStep (Step 4: Finish)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('automatically marks the session completed, summarizes imported sets and Vault Jobs, links to Restore, and has zero Legacy/Production Job copy', async () => {
    const completedSession = { ...sampleSession, status: 'completed' }
    const onSessionCompleted = vi.fn()
    api.completeMigrationSession.mockResolvedValue({
      session: completedSession,
      already_completed: false,
    })

    const { container } = render(FinishStep, {
      props: {
        session: sampleSession,
        importResult: sampleImportResult,
        reconstructResult: sampleReconstructResult,
        onSessionCompleted,
      },
    })

    await waitFor(() => {
      expect(api.completeMigrationSession).toHaveBeenCalledWith(7, { confirmed: true })
      expect(onSessionCompleted).toHaveBeenCalledWith(completedSession)
    })

    expect(screen.getByText(/Migration Complete/i)).toBeTruthy()
    expect(screen.getByText(/2 backup sets/i)).toBeTruthy()
    expect(screen.getByText('AppData Backup')).toBeTruthy()
    expect(screen.getByText(/Created new/i)).toBeTruthy()

    const restoreLink = screen.getByRole('link', { name: /View & Restore Imported Backups/i })
    expect(restoreLink.getAttribute('href')).toBe('#/restore?job=55')

    const jobsLink = screen.getByRole('link', { name: /Go to Jobs/i })
    expect(jobsLink.getAttribute('href')).toBe('#/jobs')

    const storageLink = screen.getByRole('link', { name: /Back to Storage/i })
    expect(storageLink.getAttribute('href')).toBe('#/storage')

    // Reminder to disable old plugin and keep ab_* folder read-only.
    expect(screen.getByText(/disable your old AppData Backup plugin/i)).toBeTruthy()
    expect(screen.getByText(/backup folder read-only/i)).toBeTruthy()

    // Zero occurrences of "Legacy" or "Production Job".
    expect(container.textContent).not.toMatch(/\blegacy\b/i)
    expect(container.textContent).not.toMatch(/production job/i)
  })

  it('handles already_completed sessions without re-calling completeMigrationSession', () => {
    const completedSession = { ...sampleSession, status: 'completed' }

    render(FinishStep, {
      props: {
        session: completedSession,
        importResult: sampleImportResult,
        reconstructResult: sampleReconstructResult,
      },
    })

    expect(api.completeMigrationSession).not.toHaveBeenCalled()
    expect(screen.getByText(/Migration Complete/i)).toBeTruthy()
  })

  it('supports one-click Enable schedule and Run first backup now actions', async () => {
    api.completeMigrationSession.mockResolvedValue({
      session: { ...sampleSession, status: 'completed' },
      already_completed: false,
    })
    const sampleJobItems = [
      { item_type: 'container', item_name: 'plex', item_id: 'cid-plex', settings: '{}' },
    ]
    api.getJob.mockResolvedValue({
      job: {
        id: 88,
        name: 'AppData Backup',
        enabled: false,
        schedule: '0 3 * * 1',
        storage_dest_id: 12,
      },
      items: sampleJobItems,
    })
    api.updateJob.mockResolvedValue({
      id: 88,
      name: 'AppData Backup',
      enabled: true,
    })
    api.runJob.mockResolvedValue({ status: 'started' })

    render(FinishStep, {
      props: {
        session: sampleSession,
        importResult: sampleImportResult,
        reconstructResult: sampleReconstructResult,
      },
    })

    await waitFor(() => {
      expect(api.completeMigrationSession).toHaveBeenCalled()
    })

    const enableBtn = screen.getByRole('button', { name: /Enable schedule/i })
    await fireEvent.click(enableBtn)

    await waitFor(() => {
      expect(api.getJob).toHaveBeenCalledWith(88)
      expect(api.updateJob).toHaveBeenCalledWith(
        88,
        expect.objectContaining({
          id: 88,
          name: 'AppData Backup',
          schedule: '0 3 * * 1',
          storage_dest_id: 12,
          items: sampleJobItems,
          enabled: true,
        }),
      )
      expect(api.updateJob.mock.calls[0][1].job).toBeUndefined()
      expect(screen.getByText(/Schedule enabled/i)).toBeTruthy()
    })
    expect(screen.queryByRole('button', { name: /Enable schedule/i })).toBeNull()

    const runBtn = screen.getByRole('button', { name: /Run first backup now/i })
    await fireEvent.click(runBtn)

    await waitFor(() => {
      expect(api.runJob).toHaveBeenCalledWith(88)
      expect(screen.getByText(/Backup started/i)).toBeTruthy()
    })
  })

  it('shows retry button when completing session fails and falls back to #/restore when no history job exists', async () => {
    api.completeMigrationSession
      .mockRejectedValueOnce(new Error('Database busy'))
      .mockResolvedValueOnce({ session: { ...sampleSession, status: 'completed' }, already_completed: false })

    const noHistorySession = {
      ...sampleSession,
      summary: { set_count: 0, imported_set_count: 0 },
      schedules: [{ id: 1, schedule_key: 'main', label: 'Main schedule', legacy_job_id: 0, production_job_id: 0 }],
      sets: [],
    }

    render(FinishStep, {
      props: {
        session: noHistorySession,
        importResult: null,
        reconstructResult: {
          schedules: [
            {
              schedule_key: 'main',
              mode: 'append_existing',
              production_job_id: 91,
              production_job_name: 'Nightly Containers',
              added_item_count: 3,
            },
          ],
        },
      },
    })

    await waitFor(() => {
      expect(screen.getByRole('alert').textContent).toContain('Database busy')
    })

    expect(screen.getByText(/Added 3 items to existing Job/i)).toBeTruthy()
    const restoreLink = screen.getByRole('link', { name: /Open Restore Page/i })
    expect(restoreLink.getAttribute('href')).toBe('#/restore')

    const retryBtn = screen.getByRole('button', { name: /Mark Migration Completed/i })
    await fireEvent.click(retryBtn)

    await waitFor(() => {
      expect(api.completeMigrationSession).toHaveBeenCalledTimes(2)
      expect(screen.queryByRole('alert')).toBeNull()
    })
  })

  it('surfaces inline errors when Enable schedule or Run first backup fails and invokes onBack', async () => {
    const onBack = vi.fn()
    api.completeMigrationSession.mockResolvedValue({
      session: { ...sampleSession, status: 'completed' },
      already_completed: false,
    })
    api.getJob.mockRejectedValue(new Error('Job not found'))
    api.runJob.mockRejectedValue(new Error('Daemon busy'))

    render(FinishStep, {
      props: {
        session: sampleSession,
        importResult: null,
        reconstructResult: null,
        onBack,
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: /Enable schedule/i }))
    await waitFor(() => {
      expect(screen.getByRole('alert').textContent).toContain('Job not found')
    })

    await fireEvent.click(screen.getByRole('button', { name: /Run first backup now/i }))
    await waitFor(() => {
      expect(screen.getByRole('alert').textContent).toContain('Daemon busy')
    })

    await fireEvent.click(screen.getByRole('button', { name: /Back to Import/i }))
    expect(onBack).toHaveBeenCalledTimes(1)
  })

  it('deduplicates configuredJobs by job.id when multiple schedules append to the same existing Vault Job', async () => {
    const multiSchedSession = {
      ...sampleSession,
      status: 'completed',
      schedules: [
        {
          id: 1,
          schedule_key: 'main',
          label: 'Main schedule',
          legacy_job_id: 55,
          production_job_id: 91,
          proposed_production_job_name: 'Nightly Containers',
          schedule_enabled: false,
        },
        {
          id: 2,
          schedule_key: 'extra',
          label: 'Extra schedule',
          legacy_job_id: 56,
          production_job_id: 91,
          proposed_production_job_name: 'Nightly Containers',
          schedule_enabled: false,
        },
      ],
    }

    render(FinishStep, {
      props: {
        session: multiSchedSession,
        importResult: sampleImportResult,
        reconstructResult: {
          schedules: [
            {
              schedule_key: 'main',
              mode: 'append_existing',
              production_job_id: 91,
              production_job_name: 'Nightly Containers',
              added_item_count: 2,
            },
            {
              schedule_key: 'extra',
              mode: 'append_existing',
              production_job_id: 91,
              production_job_name: 'Nightly Containers',
              added_item_count: 3,
            },
          ],
        },
      },
    })

    expect(screen.getAllByText('Nightly Containers')).toHaveLength(1)
    expect(screen.getByText(/Added 5 items to existing Job/i)).toBeTruthy()
    expect(screen.getByText(/Main schedule, Extra schedule/i)).toBeTruthy()
  })
})
