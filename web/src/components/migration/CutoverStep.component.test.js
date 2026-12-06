import { describe, it, expect, vi } from 'vitest'
import { render, screen, fireEvent } from '@testing-library/svelte'
import CutoverStep from './CutoverStep.svelte'

const baseSession = {
  id: 7,
  status: 'validation_required',
  schedules: [{ schedule_key: 'main', label: 'Main Schedule' }],
}

const manualChecklist = [
  {
    key: 'disable_old_schedules',
    title: 'Disable legacy AppData Backup schedules in Unraid',
    location: 'Unraid WebGUI -> Settings -> Appdata Backup -> Disable schedule',
    detail: 'Stop overlapping runs once Vault Production Jobs are validated.',
    optional: false,
    manual_only: true,
  },
  {
    key: 'retain_or_remove_plugin',
    title: 'Retain or uninstall the AppData Backup plugin (optional)',
    location: 'Unraid WebGUI -> Plugins -> Installed Plugins -> Appdata Backup -> Remove',
    detail: 'Optional manual removal.',
    optional: true,
    manual_only: true,
  },
  {
    key: 'manage_legacy_archives',
    title: 'Retain or archive legacy ab_* backup folders manually',
    location: 'Your legacy AppData Backup destination folder(s)',
    detail: 'Keep read-only until Vault retention is established.',
    optional: true,
    manual_only: true,
  },
]

describe('CutoverStep', () => {
  it('displays unmet gates, manual-only notice, and disables completion when not ready', () => {
    const cutover = {
      session_id: 7,
      status: 'validation_required',
      ready_for_cutover: false,
      completed: false,
      gates: [
        { key: 'settings_reviews', label: 'Settings reviews completed for every schedule', passed: true },
        { key: 'fresh_verified_backups', label: 'Fresh verified Vault backups covering every selected container', passed: false, reason: 'schedule "main": no fresh Vault Backup Run recorded' },
        { key: 'restore_drills', label: 'Isolated restore drill and application-health confirmation recorded', passed: false, reason: 'schedule "main": isolated restore drill not recorded' },
        { key: 'legacy_restore_capability', label: 'Legacy history imported and restore capability ready', passed: true },
        { key: 'previous_import_repair', label: 'Previous AppData Backup import repair decisions settled', passed: true },
      ],
      unmet_gates: [
        'schedule "main": no fresh Vault Backup Run recorded',
        'schedule "main": isolated restore drill not recorded',
      ],
      schedules: [
        {
          schedule_key: 'main',
          label: 'Main Schedule',
          review_status: 'completed',
          archive_verification_status: 'pending',
          restore_drill_status: 'pending',
          ready: false,
        },
      ],
      manual_only_notice: 'Vault performs NONE of these cutover actions automatically.',
      manual_checklist: manualChecklist,
    }

    render(CutoverStep, {
      props: {
        session: baseSession,
        cutover,
        onRefreshCutover: vi.fn(),
        onComplete: vi.fn(),
        onBack: vi.fn(),
      },
    })

    expect(screen.getByText(/Not Ready \(2 gates unmet\)/i)).toBeTruthy()
    expect(screen.getByText(/Vault performs NONE of these cutover actions automatically/i)).toBeTruthy()
    expect(screen.getByText(/Disable legacy AppData Backup schedules in Unraid/i)).toBeTruthy()
    expect(screen.getByRole('alert').textContent).toContain('no fresh Vault Backup Run recorded')

    const checkbox = screen.getByRole('checkbox')
    expect(checkbox.disabled).toBe(true)

    const completeBtn = screen.getByRole('button', { name: /Mark Migration Completed/i })
    expect(completeBtn.disabled).toBe(true)
  })

  it('requires explicit confirmation checkbox before calling onComplete when ready', async () => {
    const onComplete = vi.fn()
    const cutover = {
      session_id: 7,
      status: 'ready_for_cutover',
      ready_for_cutover: true,
      completed: false,
      gates: [
        { key: 'settings_reviews', label: 'Settings reviews completed for every schedule', passed: true },
        { key: 'fresh_verified_backups', label: 'Fresh verified Vault backups covering every selected container', passed: true },
        { key: 'restore_drills', label: 'Isolated restore drill and application-health confirmation recorded', passed: true },
        { key: 'legacy_restore_capability', label: 'Legacy history imported and restore capability ready', passed: true },
        { key: 'previous_import_repair', label: 'Previous AppData Backup import repair decisions settled', passed: true },
      ],
      unmet_gates: [],
      schedules: [
        {
          schedule_key: 'main',
          label: 'Main Schedule',
          review_status: 'completed',
          archive_verification_status: 'verified',
          restore_drill_status: 'passed',
          ready: true,
        },
      ],
      manual_only_notice: 'Vault performs NONE of these cutover actions automatically.',
      manual_checklist: manualChecklist,
    }

    render(CutoverStep, {
      props: {
        session: { ...baseSession, status: 'ready_for_cutover' },
        cutover,
        onRefreshCutover: vi.fn(),
        onComplete,
        onBack: vi.fn(),
      },
    })

    expect(screen.getByText('Ready for Cutover')).toBeTruthy()
    const completeBtn = screen.getByRole('button', { name: /Mark Migration Completed/i })
    expect(completeBtn.disabled).toBe(true)

    const checkbox = screen.getByRole('checkbox')
    expect(checkbox.disabled).toBe(false)
    await fireEvent.click(checkbox)
    expect(completeBtn.disabled).toBe(false)

    await fireEvent.click(completeBtn)
    expect(onComplete).toHaveBeenCalledWith(7, { confirmed: true })
  })

  it('renders completed state without confirmation form when session is already completed', () => {
    const cutover = {
      session_id: 7,
      status: 'completed',
      ready_for_cutover: true,
      completed: true,
      cutover_confirmed_at: '2026-04-15T10:30:00Z',
      gates: [
        { key: 'settings_reviews', label: 'Settings reviews completed for every schedule', passed: true },
      ],
      unmet_gates: [],
      schedules: [],
      manual_only_notice: 'Vault performs NONE of these cutover actions automatically.',
      manual_checklist: manualChecklist,
    }

    render(CutoverStep, {
      props: {
        session: { ...baseSession, status: 'completed', cutover_confirmed_at: '2026-04-15T10:30:00Z' },
        cutover,
        onRefreshCutover: vi.fn(),
        onComplete: vi.fn(),
        onBack: vi.fn(),
      },
    })

    expect(screen.getByRole('status').textContent).toContain('Migration Session Completed')
    expect(screen.queryByRole('button', { name: /Mark Migration Completed/i })).toBeNull()
  })
})
