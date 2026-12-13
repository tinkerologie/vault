import { describe, expect, it } from 'vitest'
import { detectMode, lastPing, MODE_OPTIONS, INTERVAL_OPTIONS, pingResult } from './deadMansSwitch.js'

describe('detectMode', () => {
  it.each([
    ['https://hc-ping.com/5bf66975-d4c7-4bf5-bcc8-b8d8a82ea278', 'healthchecks'],
    ['https://hc-ping.com/fqOOd6-F4MMNuCEnzTU01w/db-backup', 'healthchecks'],
    ['https://hc.example.lan/ping/5bf66975-d4c7-4bf5-bcc8-b8d8a82ea278', 'healthchecks'],
    ['http://192.168.1.20:3001/api/push/AbCdEf123?status=up&msg=OK&ping=', 'uptime_kuma'],
    ['https://status.example.com/api/push/xyz', 'uptime_kuma'],
    ['https://example.com/heartbeat', null],
    ['not a url', null],
    ['', null],
  ])('%s → %s', (url, want) => {
    expect(detectMode(url)).toBe(want)
  })
})

describe('lastPing', () => {
  const fmt = (t) => `at ${t}`
  it('is quiet before the first check-in', () => {
    expect(lastPing({ last_status: '' }, fmt)).toEqual({ kind: 'none', label: 'Never', text: 'No check-in yet' })
  })
  it('reports OK with its time', () => {
    expect(lastPing({ last_status: 'ok', last_ping_at: 'T1' }, fmt)).toEqual({ kind: 'ok', label: 'OK', text: 'Last ping at T1' })
  })
  it('reports Unhealthy', () => {
    expect(lastPing({ last_status: 'unhealthy', last_ping_at: 'T1' }, fmt).label).toBe('Unhealthy')
    expect(lastPing({ last_status: 'unhealthy', last_ping_at: null }, fmt).text).toBe('Unhealthy check-in withheld')
  })
  it('reports Delivery Error with the error', () => {
    expect(lastPing({ last_status: 'delivery_error', last_error: 'endpoint returned HTTP 500', last_error_at: 'T2' }, fmt))
      .toEqual({ kind: 'error', label: 'Delivery Error', text: 'endpoint returned HTTP 500 (at T2)' })
  })
})

describe('pingResult', () => {
  it('describes a sent ping', () => {
    expect(pingResult({ status_code: 200, latency_ms: 84 })).toBe('HTTP 200 in 84 ms')
  })
  it('describes a ping that got no answer', () => {
    expect(pingResult({ status_code: 0, latency_ms: 10012 })).toBe('No HTTP answer after 10012 ms')
  })
})

describe('choices', () => {
  it('lists three modes and six intervals', () => {
    expect(MODE_OPTIONS.map((o) => o.value)).toEqual(['healthchecks', 'uptime_kuma', 'generic'])
    expect(INTERVAL_OPTIONS.map((o) => o.value)).toEqual(['5m', '15m', '30m', '1h', '6h', '24h'])
  })
})
