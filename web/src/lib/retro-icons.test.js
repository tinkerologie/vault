import { describe, expect, it } from 'vitest'
import { RETRO_BRAND_ICON, RETRO_NAV_ICONS } from './retro-icons.js'

const EXPECTED_ROUTES = [
  '/',
  '/jobs',
  '/storage',
  '/restore',
  '/history',
  '/recovery',
  '/replication',
  '/anomalies',
  '/logs',
  '/settings',
]

function expectValidRects(rects) {
  expect(Array.isArray(rects)).toBe(true)
  expect(rects.length).toBeGreaterThan(0)
  for (const [x, y, w, h] of rects) {
    expect(Number.isInteger(x) && x >= 0 && x < 16).toBe(true)
    expect(Number.isInteger(y) && y >= 0 && y < 16).toBe(true)
    expect(Number.isInteger(w) && w > 0 && x + w <= 16).toBe(true)
    expect(Number.isInteger(h) && h > 0 && y + h <= 16).toBe(true)
  }
}

describe('retro-icons (#618)', () => {
  it('defines a valid 16x16 pixel brand shield', () => {
    expectValidRects(RETRO_BRAND_ICON)
  })

  it('defines valid 16x16 pixel icons for every navigation route', () => {
    for (const route of EXPECTED_ROUTES) {
      expect(RETRO_NAV_ICONS[route], `missing retro icon for ${route}`).toBeDefined()
      expectValidRects(RETRO_NAV_ICONS[route])
    }
  })
})
