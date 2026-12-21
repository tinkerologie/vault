import { describe, expect, it, vi, afterEach } from 'vitest'
import { containerNotes, drillStatus, latestDrillByPoint, pointDrillBadge, provenText } from './drills.js'

describe('drillStatus', () => {
  it('names every status in words with an icon, never colour alone', () => {
    for (const s of ['passed', 'partial', 'failed', 'incomplete', 'skipped', 'skipped_image_missing', 'cancelled', 'running', undefined, 'odd']) {
      const st = drillStatus(s)
      expect(st.label.length, s).toBeGreaterThan(0)
      expect(st.icon.length, s).toBeGreaterThan(0)
    }
    expect(drillStatus('partial').label).toBe('Partly passed')
    expect(drillStatus('incomplete').label).toBe('Incomplete')
    expect(drillStatus(undefined).label).toBe('Not drilled yet')
  })

  it('shows a missing image as a warning, not a plain skip (#794)', () => {
    expect(drillStatus('skipped_image_missing')).toMatchObject({ label: 'Skipped: image missing', tone: 'text-warning' })
  })
})

describe('containerNotes', () => {
  it('describes the image, a tag fallback and an out-of-memory kill', () => {
    expect(containerNotes(null)).toEqual([])
    expect(containerNotes({ status: 'passed' })).toEqual([])
    const notes = containerNotes({ image_ref: 'postgres:16 (image 111111111111)', used_tag_fallback: true, oom_killed: true })
    expect(notes.map((n) => n.warn)).toEqual([false, true, true])
    expect(notes[0].text).toBe('Image: postgres:16 (image 111111111111)')
    expect(notes[1].text).toMatch(/local image with the same tag/)
    expect(notes[2].text).toMatch(/ran out of memory.+Drill settings/)
  })

  it('names the drill image chosen for the item (#855)', () => {
    const notes = containerNotes({ image_ref: 'postgres:17 (image 222222222222)', custom_image: true })
    expect(notes).toEqual([{ text: 'Drill image chosen for this item: postgres:17 (image 222222222222)', warn: false }])
  })

  it('names the drill target, and says its data was replaced only when it was (#856)', () => {
    expect(containerNotes({ image_ref: 'postgres:16', designated_container: 'pg-drill', target_changed: true })).toEqual([
      { text: 'Drill target pg-drill (postgres:16): the drill replaced its data', warn: false },
    ])
    expect(containerNotes({ designated_container: 'pg-drill', target_changed: true })[0].text).toBe('Drill target pg-drill: the drill replaced its data')
    expect(containerNotes({ designated_container: 'pg-drill' })[0].text).toBe('Drill target pg-drill: its data was not changed')
    expect(containerNotes({ image_ref: 'postgres:16', designated_container: 'pg-drill', target_changed: false })[0].text).toBe(
      'Drill target pg-drill (postgres:16): its data was not changed',
    )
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

  it('says the proof is older when the latest drill did not pass', () => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date('2026-12-13T12:00:00Z'))
    const lastPassed = { drill_run_id: 4, status: 'passed', restore_point_created_at: '2026-12-12T02:00:00Z', drilled_at: '2026-12-13T09:00:00Z' }
    const text = provenText(lastPassed, { drill_run_id: 5, status: 'failed' })
    expect(text).toMatch(/^Last proven restorable as of .+ \(drilled 3h ago\), an older drill: the latest drill did not pass$/)
    expect(provenText(lastPassed, lastPassed)).toMatch(/^Proven restorable as of/)
  })

  it('handles a removed Restore Point and no passed drill', () => {
    expect(provenText({ restore_point_created_at: null, drilled_at: '2026-12-13T09:00:00Z' })).toContain('a removed Restore Point')
    expect(provenText(null)).toBe('')
  })
})

describe('pointDrillBadge', () => {
  it('shows Drilled only for a fully passed drill', () => {
    expect(pointDrillBadge({ status: 'partial', items_passed: 1, items_failed: 1 }).label).toBe('Drill Failed')
    expect(pointDrillBadge({ status: 'failed', items_passed: 0, items_failed: 2 }).label).toBe('Drill Failed')
    expect(pointDrillBadge({ status: 'passed', items_passed: 2, items_failed: 0 }).label).toBe('Drilled')
    // Some items passed, others were skipped or incomplete: not proven.
    expect(pointDrillBadge({ status: 'partial', items_passed: 1, items_failed: 0 }).label).toBe('Partly drilled')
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
