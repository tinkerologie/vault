import { afterEach, describe, expect, it, vi } from 'vitest'

import { formatDate, formatDateTime, formatTime } from './utils.js'

// The single time formatter (#928). Every time the interface shows — row text,
// tooltip, accessible name — comes from formatTime/formatDateTime, so they all
// follow Unraid's display time format. Dates are built with the local-time
// constructor (timezone-independent) and the locale is passed explicitly, so
// these results are the same on any machine and on CI.

function timeFormat(fmt) {
  vi.stubGlobal('window', { __VAULT_RUNTIME_CONFIG__: { timeFormat: fmt } })
}

afterEach(() => {
  vi.unstubAllGlobals()
})

// Some ICU versions put a narrow no-break space before am/pm; the text is
// the same to a reader, so compare with plain spaces.
const plain = (s) => s.replace(/\s/g, ' ')

const afternoon = new Date(2026, 11, 19, 13, 2, 24) // 19 Dec 2026 13:02:24 local

describe('formatTime', () => {
  it('uses a 12-hour clock with am/pm when Unraid is set to 12h', () => {
    timeFormat('12h')
    expect(plain(formatTime(afternoon, { locale: 'en-GB' }))).toBe('01:02 pm')
    expect(plain(formatTime(afternoon, { seconds: true, locale: 'en-GB' }))).toBe('01:02:24 pm')
    expect(plain(formatTime(afternoon, { seconds: true, locale: 'en-US' }))).toBe('01:02:24 PM')
  })

  it('uses a 24-hour clock when Unraid is set to 24h, even in a 12-hour locale', () => {
    timeFormat('24h')
    expect(plain(formatTime(afternoon, { locale: 'en-US' }))).toBe('13:02')
    expect(plain(formatTime(afternoon, { seconds: true, locale: 'en-US' }))).toBe('13:02:24')
  })

  it('lets the locale choose the clock in auto mode', () => {
    timeFormat('auto')
    expect(plain(formatTime(afternoon, { seconds: true, locale: 'en-GB' }))).toBe('13:02:24')
    expect(plain(formatTime(afternoon, { seconds: true, locale: 'en-US' }))).toBe('01:02:24 PM')
  })

  it('keeps a two-digit hour so a column of times stays the same width', () => {
    timeFormat('12h')
    const morning = new Date(2026, 11, 19, 9, 5, 3)
    expect(plain(formatTime(morning, { seconds: true, locale: 'en-GB' }))).toBe('09:05:03 am')
  })

  it('returns an empty string for a missing or unparseable time', () => {
    expect(formatTime('')).toBe('')
    expect(formatTime(null)).toBe('')
    expect(formatTime('not a date')).toBe('')
  })
})

describe('formatDateTime', () => {
  it('formats a date and time with the configured clock', () => {
    timeFormat('12h')
    expect(plain(formatDateTime(afternoon, { locale: 'en-GB' }))).toBe('19 Dec 2026, 01:02 pm')
    expect(plain(formatDateTime(afternoon, { seconds: true, locale: 'en-GB' }))).toBe('19 Dec 2026, 01:02:24 pm')
    timeFormat('24h')
    expect(plain(formatDateTime(afternoon, { seconds: true, locale: 'en-US' }))).toBe('Dec 19, 2026, 13:02:24')
  })

  it('returns a dash for a missing or unparseable time', () => {
    expect(formatDateTime('')).toBe('–')
    expect(formatDateTime('not a date')).toBe('–')
  })

  it('is what formatDate shows', () => {
    timeFormat('12h')
    expect(formatDate(afternoon.toISOString())).toBe(formatDateTime(afternoon))
  })
})

describe('one hour format for visible, tooltip and spoken times', () => {
  it.each(['12h', '24h', 'auto'])('the time on its own reads the same inside the full date-time (%s)', (fmt) => {
    timeFormat(fmt)
    for (const locale of ['en-GB', 'en-US']) {
      const time = formatTime(afternoon, { seconds: true, locale })
      expect(formatDateTime(afternoon, { seconds: true, locale })).toContain(time)
    }
  })
})
