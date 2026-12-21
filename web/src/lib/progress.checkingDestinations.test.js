// A Backup Run shows as running while it checks its Destinations, before
// it is recorded (#961): the daemon sends job_run_started without a run_id
// and phase "checking_destinations", and /runner/status reports the same.
import { describe, it, expect, afterEach } from 'vitest'
import { getProgress, handleProgressMessage, restoreFromStatus, syncFromStatus, clearActiveRun, CHECKING_DESTINATIONS_MESSAGE } from './progress.svelte.js'

afterEach(() => clearActiveRun())

const checkingStart = { type: 'job_run_started', job_id: 5, job_name: 'Nightly', run_type: 'backup', phase: 'checking_destinations', started_at: '2026-12-21T03:30:00Z' }

describe('checking destinations before the run is recorded', () => {
  it('marks the job running with the checking phase and message', () => {
    handleProgressMessage(checkingStart)
    const p = getProgress()
    expect(p.running).toBe(true)
    expect(p.activeRun).toMatchObject({ job_id: 5, job_name: 'Nightly', phase: 'checking_destinations' })
    expect(p.activeRun.run_id ?? null).toBeNull()
    expect(p.phaseMessage).toBe(CHECKING_DESTINATIONS_MESSAGE)
  })

  it('clears the checking message when the recorded run starts', () => {
    handleProgressMessage(checkingStart)
    handleProgressMessage({ type: 'job_run_started', job_id: 5, run_id: 42, job_name: 'Nightly', run_type: 'backup', items_total: 2 })
    const p = getProgress()
    expect(p.activeRun).toMatchObject({ run_id: 42 })
    expect(p.activeRun.phase).toBeUndefined()
    expect(p.phaseMessage).toBeNull()
  })

  it('keeps other phase messages when a recorded run starts', () => {
    handleProgressMessage({ type: 'phase_message', message: 'Stopping containers...' })
    handleProgressMessage({ type: 'job_run_started', job_id: 5, run_id: 42 })
    expect(getProgress().phaseMessage).toBe('Stopping containers...')
  })

  it('a completion without a run_id ends the checks', () => {
    handleProgressMessage(checkingStart)
    handleProgressMessage({ type: 'job_run_completed', job_id: 5, run_type: 'backup', status: 'cancelled' })
    expect(getProgress().running).toBe(false)
    expect(getProgress().phaseMessage).toBeNull()
  })

  it('restores the checking state from /runner/status after a reload', () => {
    restoreFromStatus({ active: true, job_id: 5, job_name: 'Nightly', run_type: 'backup', phase: 'checking_destinations', started_at: '2026-12-21T03:30:00Z' })
    const p = getProgress()
    expect(p.running).toBe(true)
    expect(p.activeRun).toMatchObject({ job_id: 5, phase: 'checking_destinations' })
    expect(p.phaseMessage).toBe(CHECKING_DESTINATIONS_MESSAGE)
  })

  it('polling moves from the checking state to the recorded run', () => {
    syncFromStatus({ active: true, job_id: 5, job_name: 'Nightly', run_type: 'backup', phase: 'checking_destinations' })
    syncFromStatus({ active: true, job_id: 5, run_id: 42, job_name: 'Nightly', run_type: 'backup', items_total: 2 })
    const p = getProgress()
    expect(p.activeRun).toMatchObject({ run_id: 42 })
    expect(p.phaseMessage).toBeNull()
  })
})
