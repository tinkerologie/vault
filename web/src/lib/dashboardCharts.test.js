/* global process */
import { afterAll, beforeAll, describe, expect, it } from 'vitest'
import { calendarDays, calendarTotals, sizeTrendChange } from './dashboardCharts.js'

const DAY = 86400000

describe('sizeTrendChange (#1027)', () => {
  const now = Date.parse('2026-12-26T00:00:00Z')
  const daily = (sizes) => sizes.map((total_bytes, i) => ({ start: new Date(now - (sizes.length - i) * DAY).toISOString(), total_bytes }))

  it('is not decided by one large full backup on the first day', () => {
    const sizes = Array.from({ length: 30 }, () => 100)
    sizes[0] = 5000
    // First day against last day was -98%.
    expect(sizeTrendChange(daily(sizes), 30, now)).toEqual({ before: 100, recent: 100, pctChange: 0 })
  })

  it('reports growth between the halves', () => {
    expect(sizeTrendChange(daily([...Array(15).fill(100), ...Array(15).fill(150)]), 30, now)?.pctChange).toBe(50)
  })

  it('gives no figure when a half has too few backup days', () => {
    expect(sizeTrendChange(daily(Array(17).fill(100)), 30, now)).toBeNull()
    expect(sizeTrendChange([], 30, now)).toBeNull()
    expect(sizeTrendChange(null, 30, now)).toBeNull()
  })
})

describe('calendarDays (#1027)', () => {
  const zone = process.env.TZ
  beforeAll(() => { process.env.TZ = 'Australia/Brisbane' })
  afterAll(() => { if (zone === undefined) delete process.env.TZ; else process.env.TZ = zone })
  // Saturday 26 December 2026, 10:00 in Brisbane.
  const now = () => new Date('2026-12-26T00:00:00Z')
  const run = (start, total_bytes = 100, status = 'success') => ({ start, status, total_bytes })
  const day = (days, key) => days.find((d) => d.key === key)

  it('groups runs by the reader\'s day and reaches back to the first cell', () => {
    const days = calendarDays([run('2026-12-08T16:00:00Z'), run('2026-11-22T00:00:00Z', 50)], now())
    expect(days).toHaveLength(35)
    expect(days[0].key).toBe('2026-11-22')
    expect(days[0].runs).toBe(1)
    expect(days[34].key).toBe('2026-12-26')
    // 02:00 on 9 December in Brisbane is still 8 December in UTC.
    expect(day(days, '2026-12-09').bytes).toBe(100)
    expect(day(days, '2026-12-08').runs).toBe(0)
  })

  it('counts a day with only a Partial Backup or an unchanged backup', () => {
    const days = calendarDays([run('2026-12-10T00:00:00Z', 10, 'partial'), run('2026-12-11T00:00:00Z', 0), run('2026-12-12T00:00:00Z', 10, 'partial'), run('2026-12-12T01:00:00Z')], now())
    expect(day(days, '2026-12-10')).toMatchObject({ runs: 1, partial: true })
    expect(day(days, '2026-12-11')).toMatchObject({ runs: 1, bytes: 0, partial: false })
    expect(day(days, '2026-12-12')).toMatchObject({ runs: 2, bytes: 110, partial: false })
  })

  it('keeps the streak until today is over', () => {
    const runs = [run('2026-12-24T00:00:00Z'), run('2026-12-25T00:00:00Z')]
    expect(calendarTotals(calendarDays(runs, now()))).toEqual({ ran: 2, days: 35, streak: 2, total: 200 })
    expect(calendarTotals(calendarDays([...runs, run('2026-12-25T20:00:00Z')], now())).streak).toBe(3)
    expect(calendarTotals(calendarDays([run('2026-12-23T00:00:00Z')], now())).streak).toBe(0)
  })

  it('marks the rest of this week as future', () => {
    const days = calendarDays([run('2026-12-21T00:00:00Z')], new Date('2026-12-22T00:00:00Z'))
    expect(days.filter((d) => d.future).map((d) => d.key)).toEqual(['2026-12-23', '2026-12-24', '2026-12-25', '2026-12-26'])
    expect(calendarTotals(days).days).toBe(31)
  })
})
