import { describe, expect, it, vi, afterEach } from 'vitest'
import { drillStatus, latestDrillByPoint, pointDrillBadge, provenText } from './drills.js'

describe('drillStatus', () => {
  it('names every status in words with an icon, never colour alone', () => {
    for (const s of ['passed', 'partial', 'failed', 'skipped', 'skipped_image_missing', 'cancelled', 'running', undefined, 'odd']) {
      const st = drillStatus(s)
      expect(st.label.length, s).toBeGreaterThan(0)
      expect(st.icon.length, s).toBeGreaterThan(0)
    }
    expect(drillStatus('partial').label).toBe('Partly passed')
    expect(drillStatus(undefined).label).toBe('Not drilled yet')
  })
})

describe('provenText', () => {
  afterEach(() => vi.useRealTimers())

  it('states the Restore Point time and how long ago it was drilled', () => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date('2026-12-13T12:00:00Z'))
    const text = provenText({ restore_point_created_at: '2026-12-12T02:00:00Z', drilled_at: '2026-12-13T09:00:00Z' })
    expect(text).toMatch(/^Proven restorable as of .+ \(drilled 3h ago\)$/)
    expect(text).toContain('2026')
  })

  it('handles a removed Restore Point and no passed drill', () => {
    expect(provenText({ restore_point_created_at: null, drilled_at: '2026-12-13T09:00:00Z' })).toContain('a removed Restore Point')
    expect(provenText(null)).toBe('')
  })
})

describe('pointDrillBadge', () => {
  it('shows Drill Failed when any item failed and Drilled when one passed', () => {
    expect(pointDrillBadge({ status: 'partial', items_passed: 1, items_failed: 1 }).label).toBe('Drill Failed')
    expect(pointDrillBadge({ status: 'failed', items_passed: 0, items_failed: 2 }).label).toBe('Drill Failed')
    expect(pointDrillBadge({ status: 'passed', items_passed: 2, items_failed: 0 }).label).toBe('Drilled')
    expect(pointDrillBadge({ status: 'partial', items_passed: 1, items_failed: 0 }).label).toBe('Drilled')
  })

  it('shows nothing for a skipped, cancelled, running or missing drill', () => {
    expect(pointDrillBadge({ status: 'skipped', items_passed: 0, items_failed: 0 })).toBeNull()
    expect(pointDrillBadge({ status: 'running', items_passed: 0, items_failed: 1 })).toBeNull()
    expect(pointDrillBadge(undefined)).toBeNull()
  })
})

describe('latestDrillByPoint', () => {
  it('keeps the newest finished drill per point from a newest-first list', () => {
    const map = latestDrillByPoint([
      { id: 4, restore_point_id: 9, status: 'running' },
      { id: 3, restore_point_id: 9, status: 'failed' },
      { id: 2, restore_point_id: 9, status: 'passed' },
      { id: 1, restore_point_id: null, status: 'passed' },
      { id: 0, restore_point_id: 8, status: 'passed' },
    ])
    expect([...map.keys()]).toEqual([9, 8])
    expect(map.get(9).id).toBe(3)
    expect(latestDrillByPoint(undefined).size).toBe(0)
  })
})
