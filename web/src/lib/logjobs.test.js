import { describe, expect, it } from 'vitest'
import { groupJobNames } from './logjobs.js'

describe('groupJobNames (#931)', () => {
  it('splits the history names into current and deleted Jobs, keeping their order', () => {
    expect(groupJobNames(['Archive', 'Docker', 'Old VMs', 'Photos', 'Scratch'], [{ id: 1, name: 'Photos' }, { id: 2, name: 'Docker' }, { id: 3, name: 'Never ran' }]))
      .toEqual({ current: ['Docker', 'Photos'], deleted: ['Archive', 'Old VMs', 'Scratch'] })
  })

  it('handles Job names that match built-in object keys', () => {
    expect(groupJobNames(['constructor', '__proto__'], [{ id: 1, name: 'constructor' }]))
      .toEqual({ current: ['constructor'], deleted: ['__proto__'] })
    expect(groupJobNames(['toString'], [{ id: 1, name: 'toString' }], { toString: [1] }))
      .toEqual({ current: ['toString'], deleted: [] })
  })

  it('returns null while the current Jobs are unknown, so the list stays flat', () => {
    expect(groupJobNames(['Docker'], null)).toBeNull()
    expect(groupJobNames(['Docker'], undefined)).toBeNull()
  })

  it('puts every name under deleted when no Job exists any more', () => {
    expect(groupJobNames(['A', 'B'], [])).toEqual({ current: [], deleted: ['A', 'B'] })
  })

  it('keeps a renamed Job current: its old name carries the current Job id', () => {
    const ids = { 'Old name': [1], 'New name': [1] }
    expect(groupJobNames(['New name', 'Old name'], [{ id: 1, name: 'New name' }], ids))
      .toEqual({ current: ['New name', 'Old name'], deleted: [] })
  })

  it('lists a deleted Job whose name a new Job reuses as deleted', () => {
    // Job 2 "Photos" was deleted; Job 5 took its name but has not run yet.
    expect(groupJobNames(['Photos'], [{ id: 5, name: 'Photos' }], { Photos: [2] }))
      .toEqual({ current: [], deleted: ['Photos'] })
    // Once Job 5 has run, the name holds current lines too.
    expect(groupJobNames(['Photos'], [{ id: 5, name: 'Photos' }], { Photos: [2, 5] }))
      .toEqual({ current: ['Photos'], deleted: [] })
  })

  it('falls back to the name for lines without a Job id', () => {
    expect(groupJobNames(['Legacy', 'Gone'], [{ id: 1, name: 'Legacy' }], { Gone: [] }))
      .toEqual({ current: ['Legacy'], deleted: ['Gone'] })
  })
})
