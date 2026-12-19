// Dashboard tile packing (#920): aligned, order-preserving, no holes beside tiles.
import { describe, expect, it } from 'vitest'
import { packTiles, TIE_ROWS } from './dashboardPack.js'
import { SPAN_OPTIONS } from './dashboardLayout.svelte.js'

const tile = (id, w, h) => ({ id, w, h })

// The live default layout measured on 2026-12-19 at 1440×900 (4px rows).
const LIVE_DEFAULT = [
  tile('health', 3, 39), tile('protected', 3, 32), tile('nextrun', 3, 35), tile('lastbackup', 3, 36),
  tile('activity', 6, 212), tile('jobs', 6, 92), tile('protection', 12, 60),
]

describe('packTiles', () => {
  it('puts the live default 6-wide tiles side by side at columns 1 and 7', () => {
    const pos = packTiles(LIVE_DEFAULT)
    expect(pos.health).toMatchObject({ col: 1, row: 1 })
    expect(pos.protected).toMatchObject({ col: 4, row: 1 })
    expect(pos.nextrun).toMatchObject({ col: 7, row: 1 })
    expect(pos.lastbackup).toMatchObject({ col: 10, row: 1 })
    expect(pos.activity).toEqual({ col: 1, row: 40, span: 212 })
    expect(pos.jobs.col).toBe(7)
    expect(pos.jobs.row).toBe(37)
    expect(pos.protection).toMatchObject({ col: 1, row: 252 })
  })

  it('stretches a shorter tile down to the next tile below it, so no strip is left empty', () => {
    const pos = packTiles(LIVE_DEFAULT)
    // Backup jobs ends where Recent Activity ends, right above Protection status.
    expect(pos.jobs.row + pos.jobs.span).toBe(pos.activity.row + pos.activity.span)
    expect(pos.protection.row).toBe(pos.activity.row + pos.activity.span)
    // The KPI tiles end where the tile below them starts.
    expect(pos.protected.row + pos.protected.span).toBe(pos.activity.row)
    expect(pos.nextrun.row + pos.nextrun.span).toBe(pos.jobs.row)
  })

  it('never starts a 6-wide tile at column 4', () => {
    const pos = packTiles([tile('a', 3, 39), tile('b', 3, 10), tile('c', 3, 10), tile('d', 3, 39), tile('e', 6, 50)])
    expect(pos.e.col).toBe(1)
  })

  it('takes the leftmost slot when tops are within the tie tolerance', () => {
    const tied = packTiles([tile('a', 6, 10 + TIE_ROWS), tile('b', 6, 10), tile('c', 6, 5)])
    expect(tied.c.col).toBe(1)
    const lower = packTiles([tile('a', 6, 11 + TIE_ROWS), tile('b', 6, 10), tile('c', 6, 5)])
    expect(lower.c.col).toBe(7)
  })

  it('keeps reading order for a full row of 3-wide tiles', () => {
    const pos = packTiles([tile('a', 3, 40), tile('b', 3, 20), tile('c', 3, 30), tile('d', 3, 10)])
    expect(['a', 'b', 'c', 'd'].map((id) => pos[id].col)).toEqual([1, 4, 7, 10])
    expect(['a', 'b', 'c', 'd'].every((id) => pos[id].row === 1)).toBe(true)
  })

  it.each([
    [3, [1, 4, 7, 10]],
    [4, [1, 5, 9]],
    [6, [1, 7]],
    [12, [1]],
  ])('starts a %i-wide tile only at an aligned column', (w, allowed) => {
    const heights = [7, 3, 11, 5, 2, 9, 4, 8]
    const tiles = heights.map((h, i) => tile(`t${i}`, w, h))
    const pos = packTiles([tile('offset', 3, 1), ...tiles])
    for (const t of tiles) expect(allowed).toContain(pos[t.id].col)
  })

  it('clamps a tile wider than the grid and keeps at least one row', () => {
    expect(packTiles([tile('wide', 20, 0)])).toEqual({ wide: { col: 1, row: 1, span: 1 } })
  })

  it('returns nothing for no tiles', () => {
    expect(packTiles([])).toEqual({})
  })

  it('never overlaps tiles of random widths and heights (fuzz)', () => {
    let seed = 920 // mulberry32: deterministic, so a failure always reproduces
    const rand = () => {
      seed = (seed + 0x6d2b79f5) | 0
      let t = Math.imul(seed ^ (seed >>> 15), 1 | seed)
      t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t
      return ((t ^ (t >>> 14)) >>> 0) / 4294967296
    }
    const problems = []
    for (let round = 0; round < 300; round++) {
      const tiles = Array.from({ length: 1 + Math.floor(rand() * 14) }, (_, i) =>
        tile(`t${i}`, SPAN_OPTIONS[Math.floor(rand() * SPAN_OPTIONS.length)], 1 + Math.floor(rand() * 250)))
      const pos = packTiles(tiles)
      const boxes = []
      for (const t of tiles) {
        const p = pos[t.id]
        if ((p.col - 1) % t.w !== 0) problems.push(`round ${round}: ${t.id} unaligned at column ${p.col}`)
        if (p.span < t.h) problems.push(`round ${round}: ${t.id} shorter than its content`)
        const box = { id: t.id, left: p.col, right: p.col + t.w, top: p.row, bottom: p.row + p.span }
        for (const o of boxes) {
          if (box.left < o.right && o.left < box.right && box.top < o.bottom && o.top < box.bottom) {
            problems.push(`round ${round}: ${t.id} overlaps ${o.id}`)
          }
        }
        boxes.push(box)
      }
    }
    expect(problems.slice(0, 5)).toEqual([])
  })
})
