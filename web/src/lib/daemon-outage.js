// Whether a failed request means the Vault daemon can't be reached (#885): the
// Unraid proxy (plugin/pages/include/proxy.php) answers 502 when the daemon is
// down and 504 when it stops answering, and a direct browser gets a network
// TypeError or our own request timeout. An error the daemon itself returned,
// such as a 500, is not an outage.

const UNREACHABLE_STATUSES = new Set([502, 503, 504])

/** @param {unknown} err */
export function isDaemonUnreachable(err) {
  if (!err || typeof err !== 'object') return false
  const { status, message, name } = /** @type {{ status?: number, message?: string, name?: string }} */ (err)
  if (typeof status === 'number') return UNREACHABLE_STATUSES.has(status)
  return name === 'TypeError' || message === 'Request timed out'
}
