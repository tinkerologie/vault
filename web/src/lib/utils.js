/** Shared utility functions */

import { getHour12 } from './runtime-config.js'
import { isCustomCron } from './cron.js'
import { ITEM_TYPE_ICONS } from './icons.js'

export function formatBytes(bytes) {
  // Mirrors Bytes() in internal/format exactly, including these guards: a
  // rate computed from a zero duration can arrive as NaN or Infinity, and
  // rendering that as a number would be worse than saying nothing.
  // Missing data (null/undefined) keeps reading as "0 B" — callers pass it
  // for a size that has not been measured yet, and an em dash there would be
  // a behaviour change. NaN/Infinity are different: they mean a computed
  // value went wrong, which is what Go reports as an em dash too.
  if (bytes == null) return '0 B'
  if (!Number.isFinite(bytes)) return '—'
  if (bytes === 0) return '0 B'
  if (bytes < 0) return '-' + formatBytes(-bytes)
  const k = 1024
  // Keep these units and this rounding in step with Bytes() in
  // internal/format — the same number is shown by the daemon (notifications,
  // backup progress, anomaly summaries) and by this interface, and they used
  // to disagree. PB is included and the index is clamped to it: without the
  // clamp a petabyte-scale value indexed past the end of the array and
  // rendered as "1 undefined".
  const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB']
  // Divide rather than index by Math.log: the logarithm is inexact near a
  // boundary and picked a different unit than the daemon for values just
  // under one (1 PB minus a byte came out as '1 PB' here and '1024 TB'
  // there). A value that rounds up to 1024 promotes, so neither side ever
  // prints '1024 TB'.
  let i = 0
  let v = bytes
  while (v >= k && i < units.length - 1) {
    v /= k
    i++
  }
  if (i < units.length - 1 && Math.round(v * 10) / 10 >= k) {
    v /= k
    i++
  }
  if (i === 0) return `${Math.round(v)} ${units[i]}`
  // Round half away from zero, matching Go — see the note there.
  return parseFloat((Math.round(v * 10) / 10).toFixed(1)) + ' ' + units[i]
}

/**
 * "1 copy", "3 copies", "2 channels": a count with the noun that fits it.
 * @param {number} n
 * @param {string} one singular form
 * @param {string} [many] plural form; defaults to the singular plus "s"
 */
export function plural(n, one, many = `${one}s`) {
  return `${n} ${n === 1 ? one : many}`
}

/** Format an integer with thousands separators (e.g. 1234 -> "1,234"). */
export function formatInt(n) {
  return Math.round(n).toString().replace(/\B(?=(\d{3})+(?!\d))/g, ',')
}

// ---- Time formatting (#928) ----
// This is the one place a timestamp becomes a time of day. Every time the
// interface shows (row text, tooltip, accessible name) comes from formatTime or
// formatDateTime, so all three follow Unraid's display time format together.
// The design guard in design-guards.test.js fails on toLocaleTimeString or a
// bare toLocaleString() on a timestamp anywhere else.

/** The hour12 option for the configured time format; absent in auto mode. */
function hourCycle() {
  const hour12 = getHour12()
  return hour12 === undefined ? {} : { hour12 }
}

function toDate(ts) {
  if (ts == null || ts === '') return null
  const d = new Date(ts)
  return Number.isNaN(d.getTime()) ? null : d
}

/**
 * A time of day, such as "01:02 pm" or "13:02:24". The hour always has two
 * digits, so a column of times keeps one width (pair it with tabular-nums).
 * @param {string|number|Date|null|undefined} ts
 * @param {{ seconds?: boolean, locale?: string }} [opts] locale defaults to the browser's
 * @returns {string} '' when the time is missing or unparseable
 */
export function formatTime(ts, { seconds = false, locale } = {}) {
  const d = toDate(ts)
  if (!d) return ''
  return d.toLocaleTimeString(locale, {
    hour: '2-digit',
    minute: '2-digit',
    ...(seconds && { second: '2-digit' }),
    ...hourCycle(),
  })
}

/**
 * A date and time, such as "19 Dec 2026, 01:02 pm". Its time part reads
 * exactly as formatTime does for the same options.
 * @param {string|number|Date|null|undefined} ts
 * @param {{ seconds?: boolean, locale?: string }} [opts] locale defaults to the browser's
 * @returns {string} '–' when the time is missing or unparseable
 */
export function formatDateTime(ts, { seconds = false, locale } = {}) {
  const d = toDate(ts)
  if (!d) return '–'
  return d.toLocaleString(locale, {
    year: 'numeric',
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    ...(seconds && { second: '2-digit' }),
    ...hourCycle(),
  })
}

export function formatDate(str) {
  if (!str) return '–'
  return formatDateTime(str)
}

/**
 * Compact variant of formatDate – drops the year and uses a numeric hour
 * (no leading zero). Roughly 30-40% narrower than formatDate. Useful in
 * tight horizontal rows like card footers where the full date would push
 * adjacent elements to wrap. Pair with `title={formatDate(str)}` so the
 * full date stays available on hover.
 */
export function formatDateCompact(str) {
  if (!str) return '–'
  const d = toDate(str)
  if (!d) return '–'
  return d.toLocaleString(undefined, {
    month: 'short',
    day: 'numeric',
    hour: 'numeric',
    minute: '2-digit',
    ...hourCycle(),
  })
}

/** Format hour + minute into a clock time string respecting the configured time format */
export function formatClockTime(h, m) {
  const hour12 = getHour12()
  if (hour12 === false) {
    return `${String(h).padStart(2, '0')}:${String(m).padStart(2, '0')}`
  }
  if (hour12 === true) {
    const h12 = h === 0 ? 12 : h > 12 ? h - 12 : h
    const ampm = h < 12 ? 'AM' : 'PM'
    return `${h12}:${String(m).padStart(2, '0')} ${ampm}`
  }
  // auto: use browser locale
  const d = new Date()
  d.setHours(h, m, 0, 0)
  return d.toLocaleTimeString(undefined, { hour: 'numeric', minute: '2-digit' })
}

export function relTime(str) {
  if (!str) return '–'
  const d = new Date(str)
  if (isNaN(d.getTime())) return '–'
  const diff = Date.now() - d.getTime()
  const mins = Math.floor(diff / 60000)
  if (mins < 1) return 'just now'
  if (mins < 60) return `${mins}m ago`
  const hrs = Math.floor(mins / 60)
  if (hrs < 24) return `${hrs}h ago`
  const days = Math.floor(hrs / 24)
  if (days < 30) return `${days}d ago`
  return formatDate(str)
}

export function statusColor(status) {
  const map = {
    success: 'text-success',
    completed: 'text-success',
    running: 'text-info',
    partial: 'text-warning',
    pending: 'text-warning',
    failed: 'text-danger',
    error: 'text-danger',
  }
  return map[status?.toLowerCase()] || 'text-text-muted'
}

export function statusBadge(status) {
  const map = {
    success: 'badge-success',
    completed: 'badge-success',
    running: 'badge-info',
    partial: 'badge-warning',
    pending: 'badge-warning',
    failed: 'badge-danger',
    error: 'badge-danger',
  }
  return 'badge ' + (map[status?.toLowerCase()] || 'badge-neutral')
}

/** Parse a storage config JSON string into an object */
export function parseConfig(cfg) {
  if (!cfg) return {}
  if (typeof cfg === 'object') return cfg
  try {
    return JSON.parse(cfg)
  } catch {
    return {}
  }
}

/** Convert a cron expression to human-readable text */
export function describeSchedule(cron) {
  if (!cron) return 'Manual only'
  // An expression outside the picker's presets is shown verbatim. The
  // branches below only understand preset shapes, and run on anything —
  // "0 2 */2 * *" used to come back as "Monthly on 2nd", which is wrong in
  // both the day and the frequency (issue #309).
  if (isCustomCron(cron)) return cron.trim()
  const parts = cron.trim().split(/\s+/)
  if (parts.length !== 5) return cron
  const [min, hr, dom, mon, dow] = parts
  const hrNum = parseInt(hr, 10)
  const minNum = parseInt(min, 10)
  if (isNaN(hrNum) || isNaN(minNum)) return cron
  const time = formatClockTime(hrNum, minNum)
  const monthNames = ['January', 'February', 'March', 'April', 'May', 'June', 'July', 'August', 'September', 'October', 'November', 'December']
  if (mon !== '*' && dom !== '*') {
    const monNum = parseInt(mon, 10)
    if (!Number.isInteger(monNum) || monNum < 1 || monNum > 12) {
      return `Yearly at ${time}`
    }
    if (dom === 'L') return `Yearly on last day of ${monthNames[monNum - 1]} at ${time}`
    const domNum = parseInt(dom, 10)
    if (!Number.isInteger(domNum) || domNum < 1 || domNum > 31) return `Yearly at ${time}`
    return `Yearly on ${monthNames[monNum - 1]} ${ordinal(domNum)} at ${time}`
  }
  if (dom !== '*' && dow === '*') {
    if (dom === 'L') return `Monthly on last day at ${time}`
    const domNum = parseInt(dom, 10)
    if (!Number.isInteger(domNum) || domNum < 1 || domNum > 31) return `Monthly at ${time}`
    return `Monthly on ${ordinal(domNum)} at ${time}`
  }
  if (dow !== '*' && dom === '*') {
    const days = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat']
    const dowParts = dow.split(',')
    if (dowParts.length === 1) return `Weekly on ${days[parseInt(dowParts[0])]} at ${time}`
    return `${dowParts.map(d => days[parseInt(d)]).join(', ')} at ${time}`
  }
  return `Daily at ${time}`
}

function ordinal(n) {
  const s = ['th', 'st', 'nd', 'rd']
  const v = n % 100
  return n + (s[(v - 20) % 10] || s[v] || s[0])
}

/** Format a next-run time string as relative time ("in 2h 15m") */
export function relTimeUntil(dateStr) {
  if (!dateStr) return null
  const d = new Date(dateStr)
  if (isNaN(d.getTime())) return null
  const diff = d.getTime() - Date.now()
  if (diff < 0) return 'overdue'
  const mins = Math.floor(diff / 60000)
  if (mins < 1) return 'in < 1m'
  if (mins < 60) return `in ${mins}m`
  const hrs = Math.floor(mins / 60)
  const remMins = mins % 60
  if (hrs < 24) return remMins > 0 ? `in ${hrs}h ${remMins}m` : `in ${hrs}h`
  const days = Math.floor(hrs / 24)
  return `in ${days}d`
}

/**
 * Extract a failure reason from a job run's log.
 *
 * Surfaces the full per-item error (e.g. the libvirt/QEMU message behind a
 * failed VM backup) rather than a truncated snippet – operators need the whole
 * message to diagnose why a backup failed. Also covers 'partial' runs, where
 * some items succeeded but at least one failed.
 */
export function getFailureReason(run) {
  if (run.status !== 'failed' && run.status !== 'error' && run.status !== 'partial') return null
  if (!run.log) return run.status === 'partial' ? null : 'Unknown error'
  try {
    const items = JSON.parse(run.log)
    if (Array.isArray(items)) {
      const failed = items.filter(i => i.status === 'error' || i.status === 'failed')
      if (failed.length > 0 && failed[0].error) {
        const reason = failed[0].error
        return failed.length > 1 ? `${reason} (+${failed.length - 1} more failed)` : reason
      }
      if (failed.length > 0) return `${failed.length} item(s) failed`
    }
  } catch {
    // Plain-text log (not the structured per-item JSON array). Prefer an
    // explicit error/failure line, but fall back to the first non-empty line
    // so messages that contain neither word – e.g. "All configured backup
    // targets are missing from this server…" – still reach the dashboard
    // instead of the generic placeholder. Capped generously to guard against
    // pathological multi-kilobyte log lines.
    const lines = run.log.split('\n').map(l => l.trim()).filter(Boolean)
    const errLine = lines.find(l => l.toLowerCase().includes('error') || l.toLowerCase().includes('fail'))
    const line = errLine || lines[0]
    if (line) return line.slice(0, 500)
  }
  return run.status === 'partial' ? null : 'Backup failed – see Logs for details'
}

/** Format seconds into human-readable duration (e.g. "11m 4s", "2h 15m") */
export function formatDuration(seconds) {
  if (seconds == null || seconds < 0) return '–'
  // Sub-second work is real work: "<1s" rather than a misleading "0s" (#455).
  if (seconds < 1) return '<1s'
  // Under a minute, keep a fractional second ("2.4s", like the daemon's run
  // logs); whole-second values such as the API's duration_seconds stay "45s".
  const tenths = Math.round(seconds * 10)
  if (tenths < 600) return tenths % 10 ? `${(tenths / 10).toFixed(1)}s` : `${tenths / 10}s`
  const sec = Math.round(seconds)
  if (sec < 3600) return `${Math.floor(sec / 60)}m ${sec % 60}s`
  return `${Math.floor(sec / 3600)}h ${Math.floor((sec % 3600) / 60)}m`
}

/**
 * Humanize the numbers embedded in an anomaly summary string for display.
 * Detectors store summaries like "backup size anomaly: 4258918530 bytes
 * (0.8x median)" and "backup duration anomaly: 326s (0.8x median)"; this
 * rewrites the raw byte counts to KB/MB/GB and bare second durations to
 * m/s/h so the headline reads "4 GB" / "5m 26s". Applied at render time so
 * it fixes anomalies stored before the backend started humanizing summaries.
 * Idempotent: already-friendly summaries ("4 GB", "5m 26s") contain no
 * "<n> bytes" / bare "<n>s" tokens to rewrite.
 */
export function prettyAnomalySummary(summary) {
  if (!summary) return summary
  return summary
    .replace(/This backup grew(?=\s+to\s+.*?,\s*about <1× its usual)/g, 'This backup shrank')
    .replace(/(\d+)\s*bytes/g, (_, n) => formatBytes(Number(n)))
    .replace(/\b(\d+)s\b(?=\s|$|[),.])/g, (_, n) => formatDuration(Number(n)))
}

/** Format a start/end date pair into human-readable duration */
export function formatDurationFromDates(startedAt, completedAt) {
  if (!startedAt || !completedAt) return '–'
  const start = new Date(startedAt)
  const end = new Date(completedAt)
  if (isNaN(start.getTime()) || isNaN(end.getTime())) return '–'
  return formatDuration((end - start) / 1000)
}

/**
 * Shortest duration, in seconds, a transfer rate is shown for. Below it,
 * timer resolution dominates and a tiny restore reads as thousands of GB/s
 * (#455). Matches the daemon's format.MinThroughputDuration.
 */
export const MIN_THROUGHPUT_SECONDS = 1

/** Format bytes/seconds into human-readable speed (e.g. "31.2 MB/s") */
export function formatSpeed(bytes, seconds) {
  if (!(bytes > 0) || !Number.isFinite(bytes) || !Number.isFinite(seconds) || seconds < MIN_THROUGHPUT_SECONDS) return null;
  // Derived from the shared byte contract so speed units and rounding match
  // formatBytes (and the daemon) instead of diverging near unit boundaries.
  return formatBytes(bytes / seconds) + '/s';
}

/**
 * Speed for a finished run. Prefers the precise started/completed timestamps
 * over the API's whole-second duration_seconds, which turns a 1.4s run into
 * 1s and inflates the rate. Returns null when no meaningful rate exists.
 */
export function runSpeed(run) {
  if (!run) return null
  let seconds = run.duration_seconds
  const start = Date.parse(run.started_at)
  const end = Date.parse(run.completed_at)
  if (Number.isFinite(start) && Number.isFinite(end) && end >= start) seconds = (end - start) / 1000
  return formatSpeed(run.size_bytes, seconds)
}

/**
 * Reduce backup runs to the single largest backup per job, sorted largest
 * first. Only "backup" runs with a real size count. `nameByJob` maps a job
 * id to its display name.
 *
 * The Largest-backups dashboard widget must reflect the true largest backup
 * (typically the full), not whatever happens to be in the last handful of
 * runs — an incremental run records only its delta, so once a full ages out
 * of a short recent window the widget would otherwise shrink to a small
 * incremental. Feeding this a broad history window keeps the full in view.
 */
export function largestBackupsByJob(runs, nameByJob, limit = 5) {
  const maxByJob = new Map()
  for (const r of runs || []) {
    if ((r.run_type || 'backup') !== 'backup' || !r.size_bytes) continue
    if (r.size_bytes > (maxByJob.get(r.job_id) || 0)) maxByJob.set(r.job_id, r.size_bytes)
  }
  return Array.from(maxByJob, ([jobId, size]) => ({
    name: (nameByJob && nameByJob.get(jobId)) || 'Unknown',
    size,
  }))
    .sort((a, b) => b.size - a.size)
    .slice(0, Math.max(0, limit))
}

// Describes the outcome of a database location change for the Settings toast,
// so the user is told whether the database actually moved rather than only
// that the setting was saved. A `warning` means the move did not complete —
// the database is still readable at its previous location.
export function snapshotMigrationMessage(info, fallback) {
  const m = info?.migration
  if (!m) return { text: fallback, tone: 'success' }
  if (m.warning) return { text: `Database not migrated — ${m.warning}`, tone: 'error' }
  const count = m.files_retired ?? 0
  const detail =
    count > 0 ? ` — ${count === 1 ? '1 file' : `${count} files`} removed from ${m.from}` : ''
  return { text: `Database migrated to ${m.to}${detail}`, tone: 'success' }
}

/**
 * Derive the human-readable display label for a backup or restore job item.
 *
 * Folder items display their full path (from parsed settings.path or an absolute
 * item_id) rather than just the folder's trailing basename, while discovered presets
 * (e.g. Flash Drive) and non-folder items (containers, VMs, plugins, ZFS) keep
 * their friendly item name.
 *
 * @param {{ item_type?: string, type?: string, item_name?: string, name?: string, item_id?: string, id?: string, settings?: any } | string | null | undefined} item
 * @returns {string}
 */
export function itemDisplayLabel(item) {
  if (!item) return ''
  if (typeof item === 'string') return item
  const itemType = item.item_type || item.type || ''
  const itemName = item.item_name || item.name || ''
  const parsedSettings = parseConfig(item.settings)
  const settings = parsedSettings && typeof parsedSettings === 'object' ? parsedSettings : {}
  if (itemType !== 'folder') {
    if (typeof settings.display_name === 'string' && settings.display_name.trim()) return settings.display_name.trim()
    return itemName
  }
  if (settings.preset) return itemName
  if (typeof settings.path === 'string' && settings.path.trim()) return settings.path.trim()
  const itemId = typeof item.item_id === 'string' ? item.item_id : typeof item.id === 'string' ? item.id : ''
  if (itemId.startsWith('/')) return itemId
  return itemName
}

/**
 * Canonical singular/plural nouns for the backup item types, keyed by the
 * engine's `item_type` values.
 *
 * TypePicker addresses the same concepts by their plural discovery ids
 * ('containers', 'vms', …), so normaliseItemType() accepts both spellings and
 * every caller lands on one vocabulary.
 */
/** @type {Record<string, [string, string]>} */
const ITEM_TYPE_NOUNS = {
  container: ['container', 'containers'],
  vm: ['VM', 'VMs'],
  folder: ['folder', 'folders'],
  flash: ['flash drive', 'flash drives'],
  plugin: ['plugin', 'plugins'],
  zfs: ['dataset', 'datasets'],
}

/**
 * Normalise an item type to its engine `item_type` spelling.
 *
 * Accepts the engine's singular form ('container'), TypePicker's plural
 * discovery id ('containers'), and any casing. Returns '' when the type is
 * absent or unrecognised, so callers can fall back to a generic noun.
 *
 * @param {string | null | undefined} type
 * @returns {string}
 */
export function normaliseItemType(type) {
  if (typeof type !== 'string') return ''
  const t = type.trim().toLowerCase()
  if (!t) return ''
  if (ITEM_TYPE_NOUNS[t]) return t
  // TypePicker plural ids: 'containers' → 'container', 'vms' → 'vm'.
  const singular = t.endsWith('s') ? t.slice(0, -1) : ''
  return ITEM_TYPE_NOUNS[singular] ? singular : ''
}

// Item type icons live in the icon module (#698); re-exported for existing callers.
export { ITEM_TYPE_ICONS }

/**
 * Canonical text color classes for item and backup types across the UI.
 * @type {Record<string, string>}
 */
export const ITEM_TYPE_COLORS = {
  container: 'text-hue-blue',
  vm: 'text-hue-purple',
  folder: 'text-hue-amber',
  flash: 'text-hue-amber',
  plugin: 'text-hue-emerald',
  zfs: 'text-hue-cyan',
}

/**
 * Canonical title labels for item and backup types across the UI.
 * @type {Record<string, string>}
 */
export const ITEM_TYPE_LABELS = {
  all: 'All',
  container: 'Containers',
  vm: 'VMs',
  folder: 'Folders',
  flash: 'Flash Drive',
  plugin: 'Plugins',
  zfs: 'ZFS Datasets',
}

/**
 * Returns the SVG path data for a given item type.
 * @param {string | null | undefined} type
 * @returns {string}
 */
export function itemTypeIcon(type) {
  const t = normaliseItemType(type)
  return ITEM_TYPE_ICONS[t] || 'M4 7v10c0 2.21 3.582 4 8 4s8-1.79 8-4V7'
}

/**
 * Returns the Tailwind text color class for a given item type.
 * @param {string | null | undefined} type
 * @returns {string}
 */
export function itemTypeColor(type) {
  const t = normaliseItemType(type)
  return ITEM_TYPE_COLORS[t] || 'text-text-muted'
}

/**
 * Returns the friendly plural label for an item type.
 * @param {string | null | undefined} type
 * @returns {string}
 */
export function itemTypeLabel(type) {
  if (type === 'all') return 'All'
  const t = normaliseItemType(type)
  return ITEM_TYPE_LABELS[t] || (type ? type + 's' : 'Items')
}

const ITEM_TYPE_SINGULAR_LABELS = {
  container: 'Container',
  vm: 'VM',
  folder: 'Folder',
  flash: 'Flash drive',
  plugin: 'Plugin',
  zfs: 'ZFS dataset',
}

/**
 * The singular label for one item's type badge ("Container", not
 * "CONTAINERS"). Filter tabs keep the plural itemTypeLabel (#705).
 * @param {string | null | undefined} type
 * @returns {string}
 */
export function itemTypeSingularLabel(type) {
  return ITEM_TYPE_SINGULAR_LABELS[normaliseItemType(type)] || 'Item'
}

/**
 * Detects whether an item is specifically the Unraid flash drive backup.
 * @param {{ item_type?: string, type?: string, settings?: any } | null | undefined} item
 * @returns {boolean}
 */
export function isFlashItem(item) {
  if (!item) return false
  const t = item.item_type || item.type
  if (t === 'flash') return true
  if (t === 'folder') {
    const settings = parseConfig(item.settings)
    return settings?.preset === 'flash'
  }
  return false
}

/**
 * Returns the effective item type, distinguishing 'flash' from 'folder'.
 * @param {{ item_type?: string, type?: string, settings?: any } | null | undefined} item
 * @returns {string}
 */
export function effectiveItemType(item) {
  if (!item) return ''
  if (isFlashItem(item)) return 'flash'
  return normaliseItemType(item.item_type || item.type)
}

/**
 * The human-readable noun for an item type, pluralised for `count`.
 *
 * Unknown or absent types degrade to 'item'/'items' rather than echoing a raw
 * type string into the UI.
 *
 * @param {string | null | undefined} type item_type or TypePicker id
 * @param {number} [count] 1 selects the singular; anything else the plural
 * @returns {string}
 */
export function itemTypeNoun(type, count = 1) {
  const nouns = ITEM_TYPE_NOUNS[normaliseItemType(type)] || ['item', 'items']
  return count === 1 ? nouns[0] : nouns[1]
}

/**
 * A count paired with its correctly pluralised item-type noun, e.g.
 * "1 container", "3 VMs", "0 items".
 *
 * @param {number} count
 * @param {string | null | undefined} type item_type or TypePicker id
 * @returns {string}
 */
export function itemTypeCountLabel(count, type) {
  const n = Number.isFinite(count) ? count : 0
  return `${formatInt(n)} ${itemTypeNoun(type, n)}`
}

/**
 * The single item type shared by every entry in a collection, or '' when the
 * collection is empty or mixes types.
 *
 * Lets a caller render "3 containers" for a homogeneous restore and fall back
 * to "3 items" for a mixed one, without each call site re-deriving it.
 *
 * @param {Array<{ item_type?: string, type?: string } | null | undefined> | null | undefined} items
 * @returns {string}
 */
export function commonItemType(items) {
  if (!Array.isArray(items) || items.length === 0) return ''
  let found = ''
  for (const item of items) {
    const t = effectiveItemType(item) || normaliseItemType(item?.item_type || item?.type)
    if (!t) return ''
    if (!found) found = t
    else if (found !== t) return ''
  }
  return found
}

/**
 * How many of a run's per-item results the engine captured no changed content
 * for.
 *
 * A differential or incremental run over idle containers legitimately backs up
 * nothing, and the run log flags those items with `unchanged`. Counting them
 * lets the history show "3/3 containers (2 unchanged)" instead of implying
 * three fresh copies (issue #326).
 *
 * @param {Array<{ unchanged?: boolean } | null | undefined> | null | undefined} items
 * @returns {number}
 */
export function unchangedItemCount(items) {
  if (!Array.isArray(items)) return 0
  return items.filter(item => item?.unchanged === true).length
}

/**
 * Splits a path into non-empty segments, normalizing backslashes and stripping
 * leading and trailing slashes.
 *
 * @param {string | null | undefined} path
 * @returns {string[]}
 */
export function splitPath(path) {
  if (!path || typeof path !== 'string') return []
  return path.replace(/\\/g, '/').split('/').filter(Boolean)
}

/**
 * Normalizes a path by removing leading and trailing slashes and backslashes.
 *
 * @param {string | null | undefined} path
 * @returns {string}
 */
export function normalizePath(path) {
  return splitPath(path).join('/')
}

/**
 * Builds a hierarchical tree from a flat list of TarIndexEntry objects.
 *
 * Folders are sorted before files, and both are sorted alphabetically.
 * Each node includes descendantLeafPaths and descendantLeafCount to support
 * efficient subtree selection and tri-state checkbox derivation.
 *
 * @param {Array<{ path: string, size?: number, mode?: string, modtime?: string, is_dir?: boolean }> | null | undefined} files
 * @returns {Array<{
 *   name: string,
 *   path: string,
 *   isDir: boolean,
 *   size: number,
 *   mode?: string,
 *   modtime?: string,
 *   children: Array<any>,
 *   descendantLeafPaths: string[],
 *   descendantLeafCount: number,
 * }>}
 */
export function buildFileTree(files) {
  if (!Array.isArray(files) || files.length === 0) return []

  const rootNodes = []
  const dirMap = new Map()

  function getOrCreateDir(dirPath, segName) {
    if (dirMap.has(dirPath)) return dirMap.get(dirPath)

    const node = {
      name: segName,
      path: dirPath,
      isDir: true,
      size: 0,
      mode: '',
      modtime: '',
      children: [],
      descendantLeafPaths: [],
      descendantLeafCount: 0,
    }
    dirMap.set(dirPath, node)

    const segments = splitPath(dirPath)
    if (segments.length === 1) {
      rootNodes.push(node)
    } else {
      const parentPath = segments.slice(0, -1).join('/')
      const parent = getOrCreateDir(parentPath, segments[segments.length - 2])
      parent.children.push(node)
    }
    return node
  }

  for (const f of files) {
    if (!f || !f.path) continue
    const segments = splitPath(f.path)
    if (segments.length === 0) continue

    const isExplicitDir = Boolean(f.is_dir) || f.path.endsWith('/')
    const fullNormalizedPath = segments.join('/')

    if (isExplicitDir) {
      const dirNode = getOrCreateDir(fullNormalizedPath, segments[segments.length - 1])
      if (f.mode) dirNode.mode = f.mode
      if (f.modtime) dirNode.modtime = f.modtime
      continue
    }

    const fileNode = {
      name: segments[segments.length - 1],
      path: fullNormalizedPath,
      isDir: false,
      size: Number(f.size) || 0,
      mode: f.mode || '',
      modtime: f.modtime || '',
      children: [],
      descendantLeafPaths: [fullNormalizedPath],
      descendantLeafCount: 1,
    }

    if (segments.length === 1) {
      rootNodes.push(fileNode)
    } else {
      const parentPath = segments.slice(0, -1).join('/')
      const parent = getOrCreateDir(parentPath, segments[segments.length - 2])
      parent.children.push(fileNode)
    }
  }

  function finalize(node) {
    if (!node.isDir) return

    let totalSize = 0
    const leafPaths = []

    node.children.sort((a, b) => {
      if (a.isDir !== b.isDir) {
        return a.isDir ? -1 : 1
      }
      return a.name.localeCompare(b.name, undefined, { sensitivity: 'base' })
    })

    for (const child of node.children) {
      finalize(child)
      totalSize += child.size
      if (child.isDir) {
        leafPaths.push(...child.descendantLeafPaths)
      } else {
        leafPaths.push(child.path)
      }
    }

    node.size = totalSize
    // If a directory had no files or subdirectories, it counts as its own restorable leaf
    if (node.children.length === 0) {
      node.descendantLeafPaths = [node.path]
      node.descendantLeafCount = 1
    } else {
      node.descendantLeafPaths = leafPaths
      node.descendantLeafCount = leafPaths.length
    }
  }

  rootNodes.sort((a, b) => {
    if (a.isDir !== b.isDir) {
      return a.isDir ? -1 : 1
    }
    return a.name.localeCompare(b.name, undefined, { sensitivity: 'base' })
  })

  for (const root of rootNodes) {
    finalize(root)
  }

  return rootNodes
}
