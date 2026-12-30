// Destination capacity readout (#882). Every capacity bar derives its numbers
// here, so a partial or malformed probe degrades to "unavailable" instead of
// NaN%, width: NaN% or a 0 B that only means "unknown".
//
// The daemon sends every byte field, using 0 when the probe had no value
// (internal/api/handlers/storage.go), so a 0 is only trusted when the other
// fields agree with it.

/** A finite, non-negative byte count, or null. */
function bytes(value) {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0 ? value : null
}

/**
 * @typedef {object} CapacityUsage
 * @property {boolean} hasQuota  The destination reported a finite total above 0.
 * @property {number|null} totalBytes
 * @property {number|null} usedBytes  null when used space is unavailable.
 * @property {number|null} freeBytes
 * @property {number|null} percent  Used share of the total, clamped to 0–100; null without a quota or used bytes.
 */

/**
 * Derive a Destination's capacity readout from its `capacity` payload.
 * @param {{ total_bytes?: unknown, used_bytes?: unknown, free_bytes?: unknown, error?: unknown } | null | undefined} capacity
 * @returns {CapacityUsage}
 */
export function capacityUsage(capacity) {
  const total = bytes(capacity?.total_bytes)
  let used = bytes(capacity?.used_bytes)
  let free = bytes(capacity?.free_bytes)
  const hasQuota = total !== null && total > 0

  if (hasQuota) {
    // used 0 with free 0 says nothing was measured; used 0 with free below
    // the total means the probe had no used figure, so derive it.
    if (used === 0 && free === 0) used = free = null
    if (free !== null && (used === null || (used === 0 && free < total))) used = Math.max(0, total - free)
    if (free === null && used !== null) free = Math.max(0, total - used)
  } else if (used === 0 && (capacity?.error || capacity?.source === 'pbs-status')) {
    // A quota-less probe that failed reports 0 used; that is unknown, not empty.
    // So are the zeros of Proxmox Backup Server for a token that may not see the space.
    used = null
  }

  const percent = hasQuota && used !== null ? Math.min(100, Math.max(0, (used / total) * 100)) : null
  return { hasQuota, totalBytes: total, usedBytes: used, freeBytes: free, percent }
}
