// Whether a failed request means the Vault daemon can't be reached (#885).
//
// The Unraid proxy (plugin/pages/include/proxy.php) answers 502 when the
// daemon is down and 504 when it stops answering. A browser talking to the
// daemon directly sees fetch reject, or our own request timeout fire; api.js
// request() marks exactly those errors with markUnreachable(). Anything else,
// including a 503 the daemon returned itself ("runner not configured") or a
// TypeError thrown by page code, is not an outage.

const UNREACHABLE_STATUSES = new Set([502, 504])

/**
 * Mark an error as "the request never reached the daemon". Only the API
 * client's transport (a rejected fetch or its own timeout) calls this.
 * @template E
 * @param {E} err
 * @returns {E}
 */
export function markUnreachable(err) {
  if (err && typeof err === 'object') Object.assign(err, { unreachable: true })
  return err
}

/** @param {unknown} err */
export function isDaemonUnreachable(err) {
  if (!err || typeof err !== 'object') return false
  const { status, unreachable } = /** @type {{ status?: number, unreachable?: boolean }} */ (err)
  if (typeof status === 'number') return UNREACHABLE_STATUSES.has(status)
  return unreachable === true
}
