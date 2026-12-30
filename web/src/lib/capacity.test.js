// Destination capacity readout (#882): one derivation for every capacity bar,
// so a malformed or partial probe never renders NaN%, width: NaN% or a 0 B
// that only means "unknown".
import { describe, expect, it } from 'vitest'
import { capacityUsage } from './capacity.js'

const TB = 1e12
const cap = (over = {}) => ({ total_bytes: 4 * TB, used_bytes: 3 * TB, free_bytes: 1 * TB, error: '', ...over })

describe('capacityUsage', () => {
  it('passes a complete probe through', () => {
    expect(capacityUsage(cap())).toEqual({ hasQuota: true, totalBytes: 4 * TB, usedBytes: 3 * TB, freeBytes: 1 * TB, percent: 75 })
  })

  it('derives used from total minus free when used is missing', () => {
    const { usedBytes, percent } = capacityUsage(cap({ used_bytes: undefined }))
    expect(usedBytes).toBe(3 * TB)
    expect(percent).toBe(75)
  })

  it('derives used when the daemon sent 0 but total and free show data on disk', () => {
    const { usedBytes, percent } = capacityUsage(cap({ used_bytes: 0 }))
    expect(usedBytes).toBe(3 * TB)
    expect(percent).toBe(75)
  })

  it('keeps a genuinely empty destination at 0 B and 0%', () => {
    expect(capacityUsage(cap({ used_bytes: 0, free_bytes: 4 * TB }))).toMatchObject({ usedBytes: 0, freeBytes: 4 * TB, percent: 0 })
  })

  it('reports usage as unavailable when nothing finite is left to derive it from', () => {
    for (const bad of [undefined, null, NaN, Infinity, '3e12']) {
      const out = capacityUsage(cap({ used_bytes: bad, free_bytes: bad }))
      expect(out).toMatchObject({ hasQuota: true, totalBytes: 4 * TB, usedBytes: null, freeBytes: null, percent: null })
    }
  })

  it('treats used 0 and free 0 under a known total as unknown, not as full', () => {
    expect(capacityUsage(cap({ used_bytes: 0, free_bytes: 0 }))).toMatchObject({ usedBytes: null, percent: null })
  })

  it('derives free from total minus used when free is not finite', () => {
    expect(capacityUsage(cap({ free_bytes: NaN }))).toMatchObject({ usedBytes: 3 * TB, freeBytes: 1 * TB, percent: 75 })
  })

  it('clamps the percentage to 0–100', () => {
    expect(capacityUsage(cap({ used_bytes: 6 * TB })).percent).toBe(100)
    expect(capacityUsage(cap({ used_bytes: undefined, free_bytes: 5 * TB })).percent).toBe(0)
  })

  it('ignores negative byte counts', () => {
    expect(capacityUsage(cap({ used_bytes: -5 })).usedBytes).toBe(3 * TB)
    expect(capacityUsage(cap({ free_bytes: -5 })).freeBytes).toBe(1 * TB)
    expect(capacityUsage(cap({ total_bytes: -5 }))).toMatchObject({ hasQuota: false, totalBytes: null, percent: null })
  })

  it('treats the zeros of Proxmox Backup Server as hidden, not as empty (#1118)', () => {
    expect(capacityUsage(cap({ total_bytes: 0, used_bytes: 0, free_bytes: 0, source: 'pbs-status' }))).toMatchObject({ hasQuota: false, usedBytes: null })
    expect(capacityUsage(cap({ source: 'pbs-status' }))).toMatchObject({ hasQuota: true, usedBytes: 3 * TB })
  })

  it('has no quota or percentage when total is 0 or not finite', () => {
    for (const total of [0, NaN, undefined]) {
      expect(capacityUsage(cap({ total_bytes: total, free_bytes: 0, used_bytes: 250e9 }))).toMatchObject({ hasQuota: false, usedBytes: 250e9, percent: null })
    }
  })

  it('keeps an object store with no quota and no objects at 0 B', () => {
    expect(capacityUsage({ total_bytes: 0, used_bytes: 0, free_bytes: 0, error: '' })).toMatchObject({ hasQuota: false, usedBytes: 0 })
  })

  it('reports used as unavailable when a quota-less probe failed and sent 0', () => {
    expect(capacityUsage({ total_bytes: 0, used_bytes: 0, free_bytes: 0, error: 'statvfs not supported by server' })).toMatchObject({ hasQuota: false, usedBytes: null })
  })

  it('handles a missing capacity object', () => {
    for (const c of [null, undefined]) {
      expect(capacityUsage(c)).toEqual({ hasQuota: false, totalBytes: null, usedBytes: null, freeBytes: null, percent: null })
    }
  })
})
