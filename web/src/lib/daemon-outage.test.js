import { describe, expect, it } from 'vitest'
import { isDaemonUnreachable } from './daemon-outage.js'

// The Dashboard's daemon-outage surface (#885): only a daemon that can't be
// reached reads as an outage; an error the daemon itself returned does not.
const httpError = (status, message = `HTTP ${status}`) => Object.assign(new Error(message), { status })

describe('isDaemonUnreachable', () => {
  it.each([
    ['the Unraid proxy 502', httpError(502, 'vault daemon unavailable')],
    ['a bare 502 from a proxy', httpError(502)],
    ['a 503', httpError(503)],
    ['a proxy timeout', httpError(504, 'vault daemon request timed out')],
    ['a browser network failure', new TypeError('Failed to fetch')],
    ['a Safari network failure', new TypeError('Load failed')],
    ['the request timeout', new Error('Request timed out')],
  ])('is true for %s', (_name, err) => {
    expect(isDaemonUnreachable(err)).toBe(true)
  })

  it.each([
    ['a daemon error', httpError(500, 'database is locked')],
    ['a not found', httpError(404)],
    ['an auth failure', httpError(401)],
    ['a plain error', new Error('boom')],
    ['a TypeError with a status', Object.assign(new TypeError('x'), { status: 500 })],
    ['nothing', null],
    ['undefined', undefined],
  ])('is false for %s', (_name, err) => {
    expect(isDaemonUnreachable(err)).toBe(false)
  })
})
