import { beforeEach, describe, expect, it, vi } from 'vitest'

const replica = vi.hoisted(() => ({ value: false }))
vi.mock('./api.js', () => ({
  api: {
    getRecoveryDrills: vi.fn(),
    listJobDrills: vi.fn(),
    startRestorePointDrill: vi.fn(),
  },
  isReplicaMode: () => replica.value,
}))

import { api } from './api.js'
import { DrillTracker } from './drill-tracker.svelte.js'

beforeEach(() => {
  vi.clearAllMocks()
  replica.value = false
  api.getRecoveryDrills.mockResolvedValue({ active: null, items: [{ job_id: 1, item_name: 'plex' }] })
  api.listJobDrills.mockResolvedValue({ drills: [{ id: 5, restore_point_id: 11, status: 'passed', items_passed: 1, items_failed: 0 }] })
})

describe('DrillTracker', () => {
  it('loads history only for Jobs with Database Dumps, once per set of Jobs', async () => {
    const t = new DrillTracker()
    await t.load([1, 2, 1])
    expect(api.listJobDrills).toHaveBeenCalledTimes(1)
    expect(api.listJobDrills).toHaveBeenCalledWith(1)
    expect(t.canDrill({ id: 11, job_id: 1 })).toBe(true)
    expect(t.canDrill({ id: 20, jobId: 2 })).toBe(false)
    expect(t.badgeFor({ id: 11, job_id: 1 }).label).toBe('Drilled')
    expect(t.badgeFor({ id: 12, job_id: 1 })).toBeNull()

    await t.load([2, 1])
    expect(api.getRecoveryDrills).toHaveBeenCalledTimes(1)
  })

  it('hides drills when the card cannot load, and retries next time', async () => {
    api.getRecoveryDrills.mockRejectedValueOnce(new Error('down'))
    const t = new DrillTracker()
    await t.load([1])
    expect(t.canDrill({ id: 11, job_id: 1 })).toBe(false)
    await t.load([1])
    expect(t.canDrill({ id: 11, job_id: 1 })).toBe(true)
  })

  it('keeps a Job drillable with empty history when its history fails', async () => {
    api.listJobDrills.mockRejectedValueOnce(new Error('down'))
    const t = new DrillTracker()
    await t.load([1])
    expect(t.canDrill({ id: 11, job_id: 1 })).toBe(true)
    expect(t.badgeFor({ id: 11, job_id: 1 })).toBeNull()
  })

  it('never offers a drill on a read-only replica', async () => {
    replica.value = true
    const t = new DrillTracker()
    await t.load([1])
    expect(t.canDrill({ id: 11, job_id: 1 })).toBe(false)
  })

  it('starts a drill and explains a busy server', async () => {
    const t = new DrillTracker()
    api.startRestorePointDrill.mockResolvedValueOnce({ id: 7, job_id: 1, restore_point_id: 11 })
    await t.start({ id: 11, job_id: 1 })
    expect(api.startRestorePointDrill).toHaveBeenCalledWith(1, 11)
    expect(t.isRunning({ id: 11 })).toBe(true)

    api.startRestorePointDrill.mockRejectedValueOnce(Object.assign(new Error('busy'), { status: 409, code: 'restore_drill_running' }))
    await t.start({ id: 12, jobId: 1 })
    expect(t.error).toMatch(/Another Restore Drill is running/)
    // A point whose backup recorded no Database Dump: the server's reason.
    api.startRestorePointDrill.mockRejectedValueOnce(Object.assign(new Error('this Restore Point has no Database Dumps to drill'), { status: 422 }))
    await t.start({ id: 12, jobId: 1 })
    expect(t.error).toBe('Nothing to drill: this Restore Point has no Database Dumps to drill.')
    api.startRestorePointDrill.mockRejectedValueOnce(new Error('boom'))
    await t.start({ id: 12, jobId: 1 })
    expect(t.error).toBe('Could not start the Restore Drill: boom')
    expect(t.startingId).toBeNull()
  })

  it('offers no drill while Restore Drills are turned off, but keeps the badges (#855)', async () => {
    api.getRecoveryDrills.mockResolvedValue({ active: null, enabled: false, items: [{ job_id: 1, item_name: 'plex' }] })
    const t = new DrillTracker()
    await t.load([1])
    expect(t.enabled).toBe(false)
    expect(t.canDrill({ id: 11, job_id: 1 })).toBe(false)
    expect(t.badgeFor({ id: 11, job_id: 1 }).label).toBe('Drilled')
  })

  it('says drills are turned off, not busy, when the server refuses for that (#855)', async () => {
    const t = new DrillTracker()
    await t.load([1])
    const msg = 'the Restore Drills switch is off, so Restore Drills are turned off; turn them on in Disaster Recovery, Drill settings'
    api.startRestorePointDrill.mockRejectedValueOnce(Object.assign(new Error(msg), { status: 409, code: 'restore_drills_disabled' }))
    await t.start({ id: 11, job_id: 1 })
    expect(t.error).toBe(`Could not start the Restore Drill: ${msg}`)
    expect(t.error).not.toMatch(/Another Restore Drill/)
    expect(t.canDrill({ id: 11, job_id: 1 })).toBe(false)
    // Any other conflict is the server's own reason, not a guess.
    t.enabled = true
    api.startRestorePointDrill.mockRejectedValueOnce(Object.assign(new Error('something else'), { status: 409 }))
    await t.start({ id: 11, job_id: 1 })
    expect(t.error).toBe('Could not start the Restore Drill: something else')
  })

  it('follows drill events and ignores the rest', async () => {
    const t = new DrillTracker()
    await t.load([1])
    expect(t.handle({ type: 'job_run_started' })).toBe(false)
    expect(t.handle({ type: 'restore_drill_started', drill_run_id: 8, job_id: 1, restore_point_id: 12 })).toBe(true)
    expect(t.isRunning({ id: 12 })).toBe(true)
    expect(t.handle({ type: 'restore_drill_completed', drill_run_id: 8, job_id: 1, restore_point_id: 12, status: 'failed', items_passed: 0, items_failed: 1 })).toBe(true)
    expect(t.running).toBeNull()
    expect(t.badgeFor({ id: 12, job_id: 1 }).label).toBe('Drill Failed')
    expect(t.badgeFor({ id: 11, job_id: 1 }).label).toBe('Drilled')
    // A Job not on this list is left alone.
    t.handle({ type: 'restore_drill_completed', job_id: 3, restore_point_id: 1, status: 'passed', items_passed: 1, items_failed: 0 })
    expect(t.canDrill({ id: 1, job_id: 3 })).toBe(false)
  })
})
