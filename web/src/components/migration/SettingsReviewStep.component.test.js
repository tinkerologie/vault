import { render, screen, fireEvent } from '@testing-library/svelte'
import { describe, it, expect, vi } from 'vitest'
import SettingsReviewStep from './SettingsReviewStep.svelte'

const baseSession = {
  id: 12,
  status: 'needs_review',
  schedules: [
    {
      id: 1,
      schedule_key: 'main',
      source_root: '/mnt/user/appdatabackups',
      label: 'Main schedule',
      production_job_id: 41,
      production_dest_id: 9,
      proposed_production_job_name: 'AppData Backup',
      proposed_dest_name: 'Vault AppData Backups',
      review_status: 'pending',
      settings_summary: {
        schedule_key: 'main',
        frequency: 'weekly',
        compression: 'yesMulticore',
        backup_method: 'stopAll',
        retention_mode: 'gfs',
        keep_daily: 7,
        keep_weekly: 4,
        keep_monthly: 6,
        keep_yearly: 1,
      },
    },
  ],
  reviews: [
    {
      id: 101,
      session_id: 12,
      schedule_key: 'main',
      review_key: 'stale_container_oldapp',
      category: 'stale_items',
      title: 'Missing container "oldapp" preserved as Stale Item',
      description: 'Container "oldapp" was selected in AppData Backup but does not exist on this host.',
      resolution: 'pending',
    },
    {
      id: 102,
      session_id: 12,
      schedule_key: 'main',
      review_key: 'snapshot_mode',
      category: 'snapshots',
      title: 'Snapshot mode requires manual review',
      description: 'AppData Backup had snapshotMode enabled.',
      resolution: 'pending',
    },
    {
      id: 103,
      session_id: 12,
      schedule_key: 'main',
      review_key: 'hook_scripts',
      category: 'scripts',
      title: 'Custom hook scripts require manual review',
      description: 'AppData Backup defines custom script(s) in hook slot(s): preRunScript.',
      resolution: 'pending',
    },
  ],
}

describe('SettingsReviewStep', () => {
  it('renders schedule-lock banner, translated settings, stale items, and resolves reviews', async () => {
    const onResolveReview = vi.fn()
    render(SettingsReviewStep, {
      props: {
        session: baseSession,
        onResolveReview,
      },
    })

    // Schedule-lock status banner
    expect(screen.getByText(/Production Schedules Are Locked Until Review & Validation Pass/i)).toBeTruthy()
    expect(screen.getByText(/Locked · Job #41/i)).toBeTruthy()

    // Translated settings summary
    expect(screen.getByText('weekly')).toBeTruthy()
    expect(screen.getByText('Zstd')).toBeTruthy()
    expect(screen.getByText('Stop all (batch)')).toBeTruthy()
    expect(screen.getByText(/GFS \(7d \/ 4w \/ 6m \/ 1y\)/)).toBeTruthy()

    // Stale Items surfaced explicitly
    expect(screen.getByText(/Stale Items \(1\)/)).toBeTruthy()
    expect(screen.getByText(/Missing container "oldapp" preserved as Stale Item/)).toBeTruthy()

    // Click Remove on stale item
    await fireEvent.click(screen.getByRole('button', { name: /Remove Missing container "oldapp"/i }))
    expect(onResolveReview).toHaveBeenCalledWith(12, 101, 'removed')

    // Click Accept on snapshot review
    await fireEvent.click(screen.getByRole('button', { name: /Accept Snapshot mode requires manual review/i }))
    expect(onResolveReview).toHaveBeenCalledWith(12, 102, 'accepted')

    // Click Replace on scripts review
    await fireEvent.click(screen.getByRole('button', { name: /Replace Custom hook scripts require manual review/i }))
    expect(onResolveReview).toHaveBeenCalledWith(12, 103, 'replaced')
  })

  it('displays name/destination conflicts and submits updated inputs on reconstruct', async () => {
    const onReconstruct = vi.fn()
    const conflicts = [
      {
        schedule_key: 'main',
        field: 'production_job_name',
        proposed_name: 'AppData Backup',
        reason: 'a Vault Job named "AppData Backup" already exists; choose a different Production Job name',
      },
    ]

    render(SettingsReviewStep, {
      props: {
        session: {
          ...baseSession,
          schedules: [{ ...baseSession.schedules[0], production_job_id: 0 }],
          reviews: [],
        },
        conflicts,
        onReconstruct,
      },
    })

    expect(screen.getByRole('alert')).toBeTruthy()
    expect(screen.getByText(/Name or Destination Conflicts Detected \(1\)/)).toBeTruthy()

    const jobNameInput = screen.getByLabelText(/Production Job Name/i)
    await fireEvent.input(jobNameInput, { target: { value: 'AppData Production' } })

    const destPathInput = screen.getByLabelText(/Vault Destination Path/i)
    await fireEvent.input(destPathInput, { target: { value: '/mnt/user/vault-prod' } })

    await fireEvent.click(screen.getByRole('button', { name: /Reconstruct Production Jobs/i }))

    expect(onReconstruct).toHaveBeenCalledWith(12, {
      schedules: [
        {
          schedule_key: 'main',
          production_job_name: 'AppData Production',
          destination_name: 'Vault AppData Backups',
          destination_path: '/mnt/user/vault-prod',
        },
      ],
    })
  })

  it('shows resume state when all reviews are resolved', () => {
    const completedSession = {
      ...baseSession,
      status: 'ready_for_backup',
      schedules: [{ ...baseSession.schedules[0], review_status: 'completed' }],
      reviews: baseSession.reviews.map((r) => ({ ...r, resolution: 'accepted' })),
    }

    render(SettingsReviewStep, {
      props: {
        session: completedSession,
      },
    })

    expect(screen.getByText(/3 of 3 review item\(s\) resolved/i)).toBeTruthy()
    expect(screen.getByText(/All reviews complete — ready for validation/i)).toBeTruthy()
    expect(screen.getByRole('button', { name: /Update Production Jobs/i })).toBeTruthy()
  })
})
