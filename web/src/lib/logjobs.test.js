import { describe, expect, it } from 'vitest'
import { groupJobNames } from './logjobs.js'

describe('groupJobNames (#931)', () => {
  it('splits the history names into current and deleted Jobs, keeping their order', () => {
    expect(groupJobNames(['Archive', 'Docker', 'Old VMs', 'Photos', 'Scratch'], ['Photos', 'Docker', 'Never ran']))
      .toEqual({ current: ['Docker', 'Photos'], deleted: ['Archive', 'Old VMs', 'Scratch'] })
  })

  it('returns null while the current Jobs are unknown, so the list stays flat', () => {
    expect(groupJobNames(['Docker'], null)).toBeNull()
    expect(groupJobNames(['Docker'], undefined)).toBeNull()
  })

  it('puts every name under deleted when no Job exists any more', () => {
    expect(groupJobNames(['A', 'B'], [])).toEqual({ current: [], deleted: ['A', 'B'] })
  })
})
