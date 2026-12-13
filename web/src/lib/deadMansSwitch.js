// Dead Man's Switch form helpers (#788). The server owns validation; these
// suggest a protocol mode from a pasted URL and describe check-in status.

export const MODE_OPTIONS = [
  { value: 'healthchecks', label: 'Healthchecks.io', help: 'POSTs a short summary; adds /start when a run begins and /fail when unhealthy.' },
  { value: 'uptime_kuma', label: 'Uptime Kuma', help: 'GETs the push URL with status=up or status=down and a short msg.' },
  { value: 'generic', label: 'Generic URL', help: 'GETs the URL exactly as entered, only when healthy. Unhealthy check-ins are withheld.' },
]

export const INTERVAL_OPTIONS = [
  { value: '5m', label: 'Every 5 minutes' },
  { value: '15m', label: 'Every 15 minutes' },
  { value: '30m', label: 'Every 30 minutes' },
  { value: '1h', label: 'Every hour' },
  { value: '6h', label: 'Every 6 hours' },
  { value: '24h', label: 'Every 24 hours' },
]

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i

/**
 * Suggests a protocol mode for a pasted push URL, or null when unsure.
 * @param {string} raw
 * @returns {'healthchecks' | 'uptime_kuma' | null}
 */
export function detectMode(raw) {
  let u
  try {
    u = new URL(String(raw || '').trim())
  } catch {
    return null
  }
  if (u.pathname.includes('/api/push/')) return 'uptime_kuma'
  if (u.hostname === 'hc-ping.com' || u.hostname.endsWith('.hc-ping.com')) return 'healthchecks'
  const segments = u.pathname.split('/').filter(Boolean)
  if (segments.length >= 2 && segments[segments.length - 2] === 'ping' && UUID.test(segments[segments.length - 1])) return 'healthchecks'
  return null
}

/**
 * The Last ping status shown in Settings and the Job Editor. kind is for
 * styling; label and text always carry the meaning, never colour alone.
 * @param {{ last_status?: string, last_ping_at?: string | null, last_error?: string, last_error_at?: string | null }} sw
 * @param {(t: string) => string} formatDate
 */
export function lastPing(sw, formatDate) {
  switch (sw?.last_status) {
    case 'ok':
      return { kind: 'ok', label: 'OK', text: `Last ping ${formatDate(sw.last_ping_at)}` }
    case 'unhealthy':
      return { kind: 'unhealthy', label: 'Unhealthy', text: sw.last_ping_at ? `Reported unhealthy ${formatDate(sw.last_ping_at)}` : 'Unhealthy check-in withheld' }
    case 'delivery_error':
      return { kind: 'error', label: 'Delivery Error', text: `${sw.last_error} (${formatDate(sw.last_error_at)})` }
    default:
      return { kind: 'none', label: 'Never', text: 'No check-in yet' }
  }
}

/**
 * Describes a Test Ping's HTTP status and latency.
 * @param {{ status_code?: number, latency_ms?: number }} r
 */
export function pingResult(r) {
  if (!r?.status_code) return `No HTTP answer after ${r?.latency_ms ?? 0} ms`
  return `HTTP ${r.status_code} in ${r.latency_ms} ms`
}
