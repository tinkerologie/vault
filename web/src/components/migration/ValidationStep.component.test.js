import { render, screen, fireEvent } from '@testing-library/svelte'
import { describe, it, expect, vi } from 'vitest'
import ValidationStep from './ValidationStep.svelte'

const lockedSession = {
  id: 7,
  status: 'validation_required',
  schedules: [
    {
      id: 1,
      schedule_key: 'main',
      label: 'Main schedule',
      production_job_id: 42,
      proposed_production_job_name: 'AppData Production',
      review_status: 'completed',
      archive_verification_status: 'verified',
      restore_drill_status: 'awaiting_health_check',
      readiness_status: 'validation_required',
      schedule_locked: true,
      schedule_enabled: false,
      validation: {
        schedule_key: 'main',
        production_job_id: 42,
        backup_run_id: 101,
        backup_run_status: 'success',
        backup_restore_point_id: 501,
        expected_containers: ['mosquitto', 'plex'],
        covered_containers: ['mosquitto', 'plex'],
        missing_containers: [],
        archive_verification_status: 'verified',
        restore_run_id: 102,
        restore_run_status: 'success',
        restore_drill_status: 'awaiting_health_check',
        automated_checks: {
          isolated_destination: '/mnt/user/vault-drill/main',
          archive_readable: true,
          paths_verified: true,
          files_extracted: true,
          container_started: true,
        },
        app_health_checklist: [
          { key: 'data_integrity', label: 'Restored application data integrity verified', required: true, checked: false },
          { key: 'app_boots_cleanly', label: 'Application starts and responds cleanly in isolated test', required: true, checked: false },
          { key: 'config_verified', label: 'Restored configuration, paths, and permissions verified', required: true, checked: false },
        ],
        readiness_status: 'validation_required',
        schedule_locked: true,
        schedule_enabled: false,
        can_unlock: false,
        gates: [
          { key: 'settings_review', label: 'Settings reviews completed', passed: true },
          { key: 'fresh_verified_backup', label: 'Fresh verified backup covering all selected containers', passed: true },
          { key: 'isolated_restore_drill', label: 'Isolated restore drill automated checks passed', passed: true },
          {
            key: 'app_health_confirmed',
            label: 'Application-health checklist explicitly confirmed',
            passed: false,
            reason: 'explicit user confirmation of all required application-health checklist items is required',
          },
        ],
        unmet_gates: [
          {
            key: 'app_health_confirmed',
            label: 'Application-health checklist explicitly confirmed',
            passed: false,
            reason: 'explicit user confirmation of all required application-health checklist items is required',
          },
        ],
      },
    },
  ],
}

describe('ValidationStep', () => {
  it('displays separate Archive Verification, Restore Drill, and Cutover Readiness states and blocks unlock until confirmed', async () => {
    const onValidate = vi.fn()
    render(ValidationStep, {
      props: {
        session: lockedSession,
        onValidate,
      },
    })

    // Separate status badges are rendered distinctly
    expect(screen.getByText('Archive Verification: Verified')).toBeTruthy()
    expect(screen.getByText('Restore Drill: Awaiting Health Check')).toBeTruthy()
    expect(screen.getByText('Cutover Readiness: Validation Required')).toBeTruthy()

    // Unlock button is disabled while a gate is unmet
    const unlockBtn = screen.getByRole('button', { name: /Unlock Schedule/i })
    expect(unlockBtn.disabled).toBe(true)

    // Confirm Application Health button is disabled until all required checkboxes are ticked
    const confirmBtn = screen.getByRole('button', { name: /Confirm Application Health/i })
    expect(confirmBtn.disabled).toBe(true)

    // Tick all required checklist items
    await fireEvent.click(screen.getByLabelText(/Restored application data integrity verified/i))
    await fireEvent.click(screen.getByLabelText(/Application starts and responds cleanly/i))
    await fireEvent.click(screen.getByLabelText(/Restored configuration, paths, and permissions verified/i))

    expect(confirmBtn.disabled).toBe(false)
    await fireEvent.click(confirmBtn)

    expect(onValidate).toHaveBeenCalledWith(
      7,
      'main',
      expect.objectContaining({
        confirm_app_health: true,
        app_health_checklist: expect.arrayContaining([
          expect.objectContaining({ key: 'data_integrity', checked: true }),
          expect.objectContaining({ key: 'app_boots_cleanly', checked: true }),
          expect.objectContaining({ key: 'config_verified', checked: true }),
        ]),
      }),
    )
  })

  it('shows lock refusal alert when unmetGates are returned from server', () => {
    render(ValidationStep, {
      props: {
        session: lockedSession,
        unmetGates: [
          {
            key: 'fresh_verified_backup',
            label: 'Fresh verified backup covering all selected containers',
            passed: false,
            reason: 'backup run #99 is stale',
          },
        ],
      },
    })

    expect(screen.getByRole('alert')).toBeTruthy()
    expect(screen.getByText(/Schedule Unlock Blocked — Unmet Gates \(1\)/)).toBeTruthy()
    expect(screen.getByText(/backup run #99 is stale/)).toBeTruthy()
  })

  it('enables Unlock Schedule when all gates pass and invokes onUnlock', async () => {
    const onUnlock = vi.fn()
    const readySession = {
      ...lockedSession,
      status: 'ready_for_cutover',
      schedules: [
        {
          ...lockedSession.schedules[0],
          restore_drill_status: 'passed',
          readiness_status: 'ready_for_cutover',
          validation: {
            ...lockedSession.schedules[0].validation,
            restore_drill_status: 'passed',
            readiness_status: 'ready_for_cutover',
            app_health_confirmed_at: '2026-12-06T06:00:00Z',
            can_unlock: true,
            unmet_gates: [],
            gates: lockedSession.schedules[0].validation.gates.map((g) => ({ ...g, passed: true, reason: '' })),
          },
        },
      ],
    }

    render(ValidationStep, {
      props: {
        session: readySession,
        onUnlock,
      },
    })

    expect(screen.getByText('Cutover Readiness: Ready for Cutover')).toBeTruthy()
    const unlockBtn = screen.getByRole('button', { name: /Unlock Schedule/i })
    expect(unlockBtn.disabled).toBe(false)

    await fireEvent.click(unlockBtn)
    expect(onUnlock).toHaveBeenCalledWith(7, 'main', { enable_schedule: true })
  })
})
