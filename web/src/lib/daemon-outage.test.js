import { describe, expect, it } from 'vitest'
import { isDaemonUnreachable, markUnreachable } from './daemon-outage.js'

// The Dashboard's daemon-outage surface (#885): only a daemon that can't be
// reached reads as an outage; an error the daemon itself returned, or a bug in
// page code, does not.
const httpError = (status, message = `HTTP ${status}`) => Object.assign(new Error(message), { status })

describe('isDaemonUnreachable', () => {
  it.each([
    ['the Unraid proxy 502', httpError(502, 'vault daemon unavailable')],
    ['a bare 502 from a proxy', httpError(502)],
    ['the Unraid proxy timeout', httpError(504, 'vault daemon request timed out')],
    ['a request the browser could not send', markUnreachable(new TypeError('Failed to fetch'))],
    ['a Safari network failure', markUnreachable(new TypeError('Load failed'))],
    ['the request timeout', markUnreachable(new Error('Request timed out'))],
  ])('is true for %s', (_name, err) => {
    expect(isDaemonUnreachable(err)).toBe(true)
  })

  it.each([
    ['a daemon error', httpError(500, 'database is locked')],
    // The daemon answers 503 itself, e.g. "runner not configured".
    ['a 503 the daemon returned', httpError(503, 'runner not configured')],
    ['a not found', httpError(404)],
    ['an auth failure', httpError(401)],
    ['a plain error', new Error('boom')],
    ['a TypeError thrown by page code', new TypeError("Cannot read properties of null (reading 'items')")],
    ['an unmarked "Failed to fetch" TypeError', new TypeError('Failed to fetch')],
    ['an unmarked "Request timed out" error', new Error('Request timed out')],
    ['a TypeError with a status', Object.assign(new TypeError('x'), { status: 500 })],
    ['nothing', null],
    ['undefined', undefined],
  ])('is false for %s', (_name, err) => {
    expect(isDaemonUnreachable(err)).toBe(false)
  })
})
