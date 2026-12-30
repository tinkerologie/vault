// Pure helpers for the job editor (Jobs.svelte).

import { plural } from './utils.js'

/** @param {{ settings?: unknown }} item */
function itemSettings(item) {
  if (!item?.settings) return {}
  if (typeof item.settings === 'object') return /** @type {Record<string, any>} */ (item.settings)
  try {
    return JSON.parse(/** @type {string} */ (item.settings)) || {}
  } catch {
    return {}
  }
}

const nonEmpty = (v) => Array.isArray(v) && v.length > 0

/**
 * The longest graceful container stop timeout, in seconds (#798). It must
 * equal internal/engine.MaxStopTimeoutSeconds; a Go test checks this line.
 */
export const MAX_STOP_TIMEOUT_SECONDS = 600

/** The one-click weekly Restore Drill preset: Sundays at 05:00 (#795). */
export const WEEKLY_DRILL_SCHEDULE = '0 5 * * 0'

/**
 * Which collapsed advanced sections hold something other than the defaults, so
 * the editor can mark them "Configured" (#712). Keys match the sections in
 * Jobs.svelte step 3.
 *
 * @param {Record<string, any>} form
 * @returns {Record<string, boolean>}
 */
export function configuredSections(form) {
  const items = Array.isArray(form.items) ? form.items : []
  const settingsOf = (type) => items.filter((i) => i.item_type === type).map(itemSettings)
  const blank = (v) => String(v ?? '').trim() === ''
  return {
    retention: Number(form.retention_count) !== 5 || Number(form.retention_days) !== 30,
    ltr: ['keep_latest', 'keep_daily', 'keep_weekly', 'keep_monthly', 'keep_yearly'].some((k) => Number(form[k] || 0) > 0),
    verifySchedule: !blank(form.verify_schedule),
    drillSchedule: !blank(form.drill_schedule),
    fullSchedule: !blank(form.full_backup_schedule),
    scripts: !blank(form.pre_script) || !blank(form.post_script),
    notifications: (form.notify_on || 'failure') !== 'failure' || nonEmpty(form.notification_channel_ids),
    verification: form.verify_backup === false,
    retry: !blank(form.retry_max_override) || !blank(form.retry_delays_override),
    anomaly: !blank(form.anomaly_sensitivity),
    concurrency: Number(form.max_parallel_uploads || 3) !== 3,
    adaptive: !!form.adaptive_enabled,
    autoInclude: !!form.auto_include_containers,
    vmShutdown:
      Number(form.vm_shutdown_timeout_seconds || 300) !== 300 || (form.vm_shutdown_failure_policy || 'force') !== 'force',
    vmVerify: settingsOf('vm').some((s) => s.restore_verify_mode && s.restore_verify_mode !== 'running'),
    containers: settingsOf('container').some(
      (s) =>
        nonEmpty(s.exclude_paths) ||
        nonEmpty(s.excluded_mounts) ||
        nonEmpty(s.included_mounts) ||
        s.database_dump === true ||
        s.no_stop === true ||
        s.skip_backup === true ||
        s.auto_update === 'on' ||
        s.auto_update === 'off' ||
        s.snapshot_resume === 'on' ||
        s.snapshot_resume === 'off' ||
        typeof s.sqlite_online_backup === 'boolean' ||
        Number(s.stop_timeout_seconds) > 0,
    ),
    folders: settingsOf('folder').some(
      (s) => nonEmpty(s.exclude_paths) || s.sqlite_online_backup === true || s.flash_scope === 'config' || s.include_logs === true,
    ),
  }
}

const onOff = (v) => (v ? 'On' : 'Off')

/**
 * A Keep Last / Keep For value as the daemon stores it. 0 is no limit (the
 * runner skips that dimension; both at 0 keep every backup, see
 * internal/retention), so an emptied or invalid field becomes 0 (#899).
 *
 * @param {unknown} value
 * @returns {number}
 */
export function retentionLimit(value) {
  const n = Math.trunc(Number(value))
  return Number.isFinite(n) && n > 0 ? n : 0
}

/**
 * The Retention Policy wording shared by the Step 3 summary row and the Step 4
 * review line (#886, #899).
 *
 * @param {Record<string, any>} form
 * @returns {string}
 */
export function retentionSummary(form) {
  const count = retentionLimit(form.retention_count)
  const days = retentionLimit(form.retention_days)
  if (count <= 0 && days <= 0) return 'Keeps every backup'
  return `${count > 0 ? `Last ${count}` : 'No count limit'} · ${days > 0 ? `${days} days` : 'No age limit'}`
}

/** The most a retention number can be; the daemon refuses more. */
export const MAX_RETENTION = 100000

const RETENTION_FIELDS = [
  ['retention_count', 'Keep Last'],
  ['retention_days', 'Keep For'],
  ['keep_latest', 'Latest'],
  ['keep_daily', 'Daily'],
  ['keep_weekly', 'Weekly'],
  ['keep_monthly', 'Monthly'],
  ['keep_yearly', 'Yearly'],
]

/**
 * The numbers of the Job form that cannot be saved as typed, by field name, so
 * that the editor names them instead of changing them (#1048). An emptied
 * retention field is not an error: it means no limit (#899).
 *
 * @param {Record<string, any>} form
 * @returns {Record<string, string>}
 */
export function numberErrors(form) {
  /** @type {Record<string, string>} */
  const errors = {}
  const check = (key, label, value, min, max) => {
    const n = Number(value)
    if (!Number.isInteger(n) || n < min || n > max) errors[key] = `${label} must be a whole number from ${min} to ${max}`
  }
  const blank = (v) => v === null || v === undefined || v === ''
  for (const [key, label] of RETENTION_FIELDS) {
    if (!blank(form[key])) check(key, label, form[key], 0, MAX_RETENTION)
  }
  for (const d of form.secondary_destinations || []) {
    if (d.inherit_retention !== false) continue
    for (const [key, label] of RETENTION_FIELDS) {
      if (!blank(d[key])) check(`secondary-${d.storage_dest_id}-${key}`, `${label} for ${d.storage_dest_name || 'the additional destination'}`, d[key], 0, MAX_RETENTION)
    }
  }
  if (!blank(form.retry_max_override)) check('retry_max_override', 'Max retries', form.retry_max_override, 0, 10)
  if (form.max_parallel_uploads !== undefined) check('max_parallel_uploads', 'Max parallel uploads', form.max_parallel_uploads ?? '', 1, 16)
  return errors
}

const NOTIFY_LABELS = { always: 'All backups', failure: 'Failures only', never: 'Never' }
const LTR_KEYS = [
  ['keep_latest', 'latest'],
  ['keep_daily', 'daily'],
  ['keep_weekly', 'weekly'],
  ['keep_monthly', 'monthly'],
  ['keep_yearly', 'yearly'],
]

/**
 * A short value for each advanced section's collapsed summary row, so the
 * current settings show without opening it (#886). Keys match
 * configuredSections.
 *
 * @param {Record<string, any>} form
 * @returns {Record<string, string>}
 */
export function sectionSummaries(form) {
  const items = Array.isArray(form.items) ? form.items : []
  const settingsOf = (type) => items.filter((i) => i.item_type === type).map(itemSettings)
  const blank = (v) => String(v ?? '').trim() === ''
  const done = configuredSections(form)
  const ltr = LTR_KEYS.filter(([k]) => Number(form[k] || 0) > 0).map(([k, label]) => `${Number(form[k])} ${label}`)
  const script = [!blank(form.pre_script) && 'pre', !blank(form.post_script) && 'post'].filter(Boolean)
  const channels = Array.isArray(form.notification_channel_ids) ? form.notification_channel_ids.length : 0
  const retry = []
  if (!blank(form.retry_max_override)) retry.push(plural(Number(form.retry_max_override), 'retry', 'retries'))
  if (!blank(form.retry_delays_override)) retry.push('custom delays')
  const anomaly = String(form.anomaly_sensitivity ?? '').trim()
  const customVMs = settingsOf('vm').filter((s) => s.restore_verify_mode && s.restore_verify_mode !== 'running').length
  const customised = (type) => {
    const n = settingsOf(type).filter((s) => configuredSections({ ...form, items: [{ item_type: type, settings: s }] })[`${type}s`]).length
    return n ? `${n} customised` : 'Defaults'
  }
  return {
    retention: done.ltr ? 'Replaced by LTR' : retentionSummary(form),
    ltr: ltr.length ? ltr.join(' · ') : 'Off',
    verifySchedule: done.verifySchedule ? `On · ${form.verify_mode === 'deep' ? 'Deep' : 'Quick'}` : 'Off',
    drillSchedule: !done.drillSchedule
      ? 'Manual only'
      : String(form.drill_schedule).trim() === WEEKLY_DRILL_SCHEDULE
        ? 'Weekly'
        : 'Custom schedule',
    fullSchedule: onOff(done.fullSchedule),
    scripts:
      script.length === 2 ? 'Pre + post' : script[0] === 'pre' ? 'Pre-backup' : script[0] === 'post' ? 'Post-backup' : 'None',
    notifications: [NOTIFY_LABELS[form.notify_on || 'failure'] ?? 'Failures only', channels && plural(channels, 'channel')]
      .filter(Boolean)
      .join(' · '),
    verification: onOff(form.verify_backup !== false),
    retry: retry.length ? retry.join(' · ') : 'Global default',
    anomaly: anomaly ? anomaly[0].toUpperCase() + anomaly.slice(1) : 'Global default',
    concurrency: `${Number(form.max_parallel_uploads || 3)} at once`,
    adaptive: onOff(done.adaptive),
    autoInclude: onOff(done.autoInclude),
    vmShutdown: `${Number(form.vm_shutdown_timeout_seconds || 300)} s · ${form.vm_shutdown_failure_policy === 'abort' ? 'abort' : 'force off'}`,
    vmVerify: customVMs ? plural(customVMs, 'custom check') : 'Running state',
    containers: customised('container'),
    folders: customised('folder'),
  }
}

const FORM_MODE_KEY = 'vault.jobForm'

/**
 * The editor layout the user last picked: 'full' or 'steps', or '' when they
 * never chose. Storage can be unavailable (private windows, blocked site data).
 * @param {Storage | undefined} [store]
 */
export function readFormMode(store) {
  try {
    // Reading localStorage itself throws when site data is blocked.
    const v = (store ?? globalThis.localStorage)?.getItem(FORM_MODE_KEY)
    return v === 'full' || v === 'steps' ? v : ''
  } catch {
    return ''
  }
}

/** @param {'full' | 'steps'} mode @param {Storage | undefined} [store] */
export function writeFormMode(mode, store) {
  try {
    ;(store ?? globalThis.localStorage)?.setItem(FORM_MODE_KEY, mode)
  } catch {
    // A convenience only: the editor still works without it.
  }
}

/**
 * Maps a save error about the name to a message for under the Name field, so
 * it isn't only a toast (#688). Returns null for any other error. Matches the
 * server's "a job with this name already exists" and "name is required".
 * @param {string} message
 * @param {string} noun e.g. "job" or "destination"
 * @returns {string | null}
 */
export function nameFieldError(message, noun = 'job') {
  const text = String(message || '')
  if (!/name/i.test(text)) return null
  if (/(already exists|duplicate|unique|taken)/i.test(text)) {
    return `A ${noun} with this name already exists. Choose a different name.`
  }
  if (/(required|empty|blank)/i.test(text)) return `Enter a ${noun} name.`
  return null
}

/**
 * Hash path that opens a job's editor, optionally at one item's exclusions,
 * e.g. from a History error that suggests excluding a path (#711).
 * @param {number} jobId
 * @param {string} [item]
 */
export function editLinkFor(jobId, item = '') {
  const params = new URLSearchParams({ edit: String(jobId) })
  if (item) params.set('item', item)
  return `/jobs?${params}`
}

/**
 * Reads an edit link written by editLinkFor. Returns null for anything that
 * isn't a Jobs page link with a positive whole job id.
 * @param {string | undefined} rawHash
 * @returns {{ jobId: number, item: string } | null}
 */
export function parseEditLink(rawHash) {
  if (!rawHash) return null
  const [path, query = ''] = rawHash.split('?')
  if (path !== '/jobs') return null
  const params = new URLSearchParams(query)
  const edit = params.get('edit') || ''
  if (!/^[1-9]\d*$/.test(edit)) return null
  return { jobId: Number(edit), item: params.get('item') || '' }
}

/**
 * The hash path of a Job's Restore Points list on the Jobs page (#936).
 * @param {number | string} jobId
 */
export function restorePointsLinkFor(jobId) {
  return `/jobs?${new URLSearchParams({ 'restore-points': String(jobId) })}`
}

/**
 * Reads a link written by restorePointsLinkFor. Returns null for anything
 * that isn't a Jobs page link with a positive whole job id.
 * @param {string | undefined} rawHash
 * @returns {{ jobId: number } | null}
 */
export function parseRestorePointsLink(rawHash) {
  if (!rawHash) return null
  const [path, query = ''] = rawHash.split('?')
  if (path !== '/jobs') return null
  const id = new URLSearchParams(query).get('restore-points') || ''
  return /^[1-9]\d*$/.test(id) ? { jobId: Number(id) } : null
}

/**
 * Classifies the Destinations selected on a Job form (Primary + Secondary) into
 * Classic, Deduplicated and PBS so Classic-only container options (such as
 * Digest-Only Container Backups, #665 / #878) can appear only when relevant.
 *
 * @param {number | string | null | undefined} storageDestId
 * @param {Array<{ storage_dest_id?: number | string }> | null | undefined} secondaryDestinations
 * @param {Array<{ id?: number | string, type?: string, dedup_enabled?: boolean }> | null | undefined} storageList
 * @returns {{ hasSelected: boolean, hasClassic: boolean, allDedup: boolean, hasPBS: boolean }}
 */
export function classifyJobDestinations(storageDestId, secondaryDestinations, storageList) {
  const list = Array.isArray(storageList) ? storageList : []
  if (list.length === 0) return { hasSelected: false, hasClassic: false, allDedup: false, hasPBS: false }
  const byId = new Map(list.map((d) => [Number(d?.id || 0), d]))
  const ids = new Set()
  const primaryId = Number(storageDestId || 0)
  if (primaryId > 0) ids.add(primaryId)
  for (const sd of Array.isArray(secondaryDestinations) ? secondaryDestinations : []) {
    const id = Number(sd?.storage_dest_id || 0)
    if (id > 0) ids.add(id)
  }
  const resolved = [...ids].map((id) => byId.get(id)).filter(Boolean)
  if (resolved.length === 0) return { hasSelected: false, hasClassic: false, allDedup: false, hasPBS: false }
  const hasClassic = resolved.some((d) => !d.dedup_enabled && d.type !== 'pbs')
  return {
    hasSelected: true,
    hasClassic,
    allDedup: resolved.every((d) => d.dedup_enabled),
    hasPBS: resolved.some((d) => d.type === 'pbs'),
  }
}
