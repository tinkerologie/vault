// Pure helpers for Multi-Destination Job Fan-Out (#803 / ADR 0014).

import { isImportedHistoryJob } from './imported-history.js'

const LTR_KEYS = ['keep_latest', 'keep_daily', 'keep_weekly', 'keep_monthly', 'keep_yearly']

function nonNegInt(value, fallback = 0) {
  const n = Number.parseInt(String(value ?? ''), 10)
  return Number.isFinite(n) && n >= 0 ? n : fallback
}

// A Job's Keep Last / Keep For as the daemon will store it: 0 is no limit and
// an emptied field saves as 0 (#899). Svelte 5 sets a cleared number input to
// undefined, so only a key the Job didn't pass at all takes the fallback.
function jobRetention(jobDefaults, key, fallback) {
  return jobDefaults && Object.hasOwn(jobDefaults, key) ? nonNegInt(jobDefaults[key], 0) : fallback
}

/**
 * Returns true when a Job may attach Secondary Destinations.
 * Replicated Jobs (source_id != 0) and Imported History Jobs are excluded per ADR 0014.
 *
 * @param {Record<string, any> | null | undefined} job
 * @returns {boolean}
 */
export function supportsSecondaryDestinations(job) {
  if (!job) return true
  if (Number(job.source_id || 0) !== 0) return false
  if (isImportedHistoryJob(job)) return false
  return true
}

/**
 * Creates a fresh Secondary Destination row with Inherit Retention enabled.
 *
 * @param {number} storageDestId
 * @param {number} [sortOrder]
 */
export function emptySecondaryDestination(storageDestId, sortOrder = 0) {
  return {
    storage_dest_id: Number(storageDestId) || 0,
    inherit_retention: true,
    retention_count: 0,
    retention_days: 0,
    keep_latest: 0,
    keep_daily: 0,
    keep_weekly: 0,
    keep_monthly: 0,
    keep_yearly: 0,
    sort_order: sortOrder,
  }
}

/**
 * Hydrates a Job's saved `secondary_destinations` into editable form entries.
 *
 * @param {Record<string, any> | null | undefined} job
 */
export function hydrateSecondaryDestinations(job) {
  const list = Array.isArray(job?.secondary_destinations) ? job.secondary_destinations : []
  return list
    .filter((d) => Number(d?.storage_dest_id || 0) > 0)
    .map((d, idx) => {
      const inherit = d.inherit_retention !== false
      return {
        storage_dest_id: Number(d.storage_dest_id),
        storage_dest_name: d.storage_dest_name || '',
        inherit_retention: inherit,
        retention_count: inherit ? 0 : nonNegInt(d.retention_count, 0),
        retention_days: inherit ? 0 : nonNegInt(d.retention_days, 0),
        keep_latest: inherit ? 0 : nonNegInt(d.keep_latest, 0),
        keep_daily: inherit ? 0 : nonNegInt(d.keep_daily, 0),
        keep_weekly: inherit ? 0 : nonNegInt(d.keep_weekly, 0),
        keep_monthly: inherit ? 0 : nonNegInt(d.keep_monthly, 0),
        keep_yearly: inherit ? 0 : nonNegInt(d.keep_yearly, 0),
        sort_order: Number.isFinite(Number(d.sort_order)) ? Number(d.sort_order) : idx,
      }
    })
}

/**
 * Returns whether LTR buckets are active on a Secondary Destination override.
 *
 * @param {Record<string, any>} entry
 */
export function isSecondaryLtrActive(entry) {
  return LTR_KEYS.some((k) => nonNegInt(entry?.[k], 0) > 0)
}

/**
 * Updates a Secondary Destination entry when toggling `inherit_retention`.
 * When switching to custom retention (`inherit = false`), seeds simple retention
 * fields from the Job's current defaults if no override values are set yet.
 *
 * @param {Record<string, any>} entry
 * @param {boolean} inherit
 * @param {Record<string, any>} [jobDefaults]
 */
export function toggleSecondaryInheritRetention(entry, inherit, jobDefaults = {}) {
  if (inherit) {
    return {
      ...entry,
      inherit_retention: true,
      retention_count: 0,
      retention_days: 0,
      keep_latest: 0,
      keep_daily: 0,
      keep_weekly: 0,
      keep_monthly: 0,
      keep_yearly: 0,
    }
  }
  const hasAny =
    nonNegInt(entry?.retention_count, 0) > 0 ||
    nonNegInt(entry?.retention_days, 0) > 0 ||
    isSecondaryLtrActive(entry)
  return {
    ...entry,
    inherit_retention: false,
    retention_count: hasAny ? nonNegInt(entry.retention_count, 0) : jobRetention(jobDefaults, 'retention_count', 5),
    retention_days: hasAny ? nonNegInt(entry.retention_days, 0) : jobRetention(jobDefaults, 'retention_days', 30),
    keep_latest: nonNegInt(entry?.keep_latest, 0),
    keep_daily: nonNegInt(entry?.keep_daily, 0),
    keep_weekly: nonNegInt(entry?.keep_weekly, 0),
    keep_monthly: nonNegInt(entry?.keep_monthly, 0),
    keep_yearly: nonNegInt(entry?.keep_yearly, 0),
  }
}

/**
 * Removes any Secondary Destination that collides with a newly selected Primary Destination.
 *
 * @param {Array<Record<string, any>>} secondaryDestinations
 * @param {number} newPrimaryDestId
 */
export function reconcilePrimaryChange(secondaryDestinations, newPrimaryDestId) {
  const primaryId = Number(newPrimaryDestId || 0)
  const list = Array.isArray(secondaryDestinations) ? secondaryDestinations : []
  if (primaryId <= 0) return list
  return list.filter((d) => Number(d?.storage_dest_id || 0) !== primaryId)
}

/**
 * Returns writable Destinations eligible to be added as a Secondary Destination
 * (excludes the Primary Destination and already-attached Secondary Destinations).
 *
 * @param {Array<Record<string, any>>} writableStorageList
 * @param {number} primaryDestId
 * @param {Array<Record<string, any>>} secondaryDestinations
 */
export function availableSecondaryDestinations(writableStorageList, primaryDestId, secondaryDestinations) {
  const primaryId = Number(primaryDestId || 0)
  const taken = new Set(
    (Array.isArray(secondaryDestinations) ? secondaryDestinations : [])
      .map((d) => Number(d?.storage_dest_id || 0))
      .filter((id) => id > 0),
  )
  if (primaryId > 0) taken.add(primaryId)
  return (Array.isArray(writableStorageList) ? writableStorageList : []).filter(
    (d) => Number(d?.id || 0) > 0 && !taken.has(Number(d.id)),
  )
}

/**
 * Normalizes `secondary_destinations` for `POST/PUT /api/v1/jobs`.
 * Always returns an array (empty `[]` when none attached) so `PUT` explicitly
 * detaches removed Secondary Destinations.
 *
 * @param {Array<Record<string, any>>} secondaryDestinations
 * @param {number} primaryDestId
 */
export function normalizeSecondaryDestinations(secondaryDestinations, primaryDestId) {
  const primaryId = Number(primaryDestId || 0)
  const seen = new Set()
  const out = []
  for (const raw of Array.isArray(secondaryDestinations) ? secondaryDestinations : []) {
    const destId = Number(raw?.storage_dest_id || 0)
    if (destId <= 0 || destId === primaryId || seen.has(destId)) continue
    seen.add(destId)
    const inherit = raw.inherit_retention !== false
    out.push({
      storage_dest_id: destId,
      inherit_retention: inherit,
      retention_count: inherit ? 0 : nonNegInt(raw.retention_count, 0),
      retention_days: inherit ? 0 : nonNegInt(raw.retention_days, 0),
      keep_latest: inherit ? 0 : nonNegInt(raw.keep_latest, 0),
      keep_daily: inherit ? 0 : nonNegInt(raw.keep_daily, 0),
      keep_weekly: inherit ? 0 : nonNegInt(raw.keep_weekly, 0),
      keep_monthly: inherit ? 0 : nonNegInt(raw.keep_monthly, 0),
      keep_yearly: inherit ? 0 : nonNegInt(raw.keep_yearly, 0),
      sort_order: out.length,
    })
  }
  return out
}

/**
 * Reports whether `destId` is used by `job` as either Primary or Secondary Destination.
 *
 * @param {Record<string, any>} job
 * @param {number} destId
 */
export function jobUsesStorageDest(job, destId) {
  const id = Number(destId || 0)
  if (id <= 0 || !job) return false
  if (Number(job.storage_dest_id || 0) === id) return true
  return Array.isArray(job.secondary_destinations) &&
    job.secondary_destinations.some((sd) => Number(sd?.storage_dest_id || 0) === id)
}

/**
 * Resolves display names for a Job's attached Secondary Destinations.
 *
 * @param {Record<string, any>} job
 * @param {Array<Record<string, any>>} [storageList]
 * @returns {string[]}
 */
export function secondaryDestinationNames(job, storageList = []) {
  const list = Array.isArray(job?.secondary_destinations) ? job.secondary_destinations : []
  if (list.length === 0) return []
  const byId = new Map((storageList || []).map((s) => [Number(s.id), s.name]))
  return list
    .filter((sd) => Number(sd?.storage_dest_id || 0) > 0)
    .map((sd) => sd.storage_dest_name || byId.get(Number(sd.storage_dest_id)) || `Destination #${sd.storage_dest_id}`)
}

/**
 * Returns true when a Backup Run carries multi-Destination outcomes worth rendering
 * as a per-Destination breakdown.
 *
 * @param {Record<string, any> | null | undefined} run
 */
export function hasMultiDestRunDetails(run) {
  const dests = run?.destinations
  if (!Array.isArray(dests) || dests.length === 0) return false
  return dests.length > 1 || dests.some((d) => d?.role === 'secondary')
}

/**
 * Display label for a `JobRunDestination` entry.
 *
 * @param {Record<string, any>} dest
 * @param {Array<Record<string, any>>} [storageList]
 */
export function runDestinationLabel(dest, storageList = []) {
  if (dest?.storage_dest_name) return dest.storage_dest_name
  const id = Number(dest?.storage_dest_id || 0)
  const found = (storageList || []).find((s) => Number(s.id) === id)
  if (found?.name) return found.name
  return id > 0 ? `Destination #${id}` : 'Unknown destination'
}

/**
 * Builds a Map<jobId, job> from either an array of Jobs or an existing Map.
 *
 * @param {Map<number, any> | Array<Record<string, any>> | null | undefined} jobs
 * @returns {Map<number, Record<string, any>>}
 */
function toJobMap(jobs) {
  if (jobs instanceof Map) return jobs
  const map = new Map()
  for (const j of Array.isArray(jobs) ? jobs : []) {
    if (j?.id != null) map.set(Number(j.id), j)
  }
  return map
}

/**
 * Returns the effective Storage Destination ID for a Restore Point,
 * falling back to its Job's Primary Destination ID for legacy rows.
 *
 * @param {Record<string, any>} point
 * @param {Map<number, any> | Array<Record<string, any>>} [jobs]
 * @returns {number}
 */
export function resolveRestorePointDestId(point, jobs = []) {
  const direct = Number(point?.storage_dest_id || 0)
  if (direct > 0) return direct
  const jobId = Number(point?.jobId ?? point?.job_id ?? 0)
  const job = toJobMap(jobs).get(jobId)
  return Number(job?.storage_dest_id || 0)
}

/**
 * Resolves the human-readable Destination name for a Restore Point.
 *
 * @param {Record<string, any>} point
 * @param {Array<Record<string, any>>} [storageList]
 * @param {Map<number, any> | Array<Record<string, any>>} [jobs]
 * @returns {string}
 */
export function resolveRestorePointDestName(point, storageList = [], jobs = []) {
  if (point?.storage_dest_name) return point.storage_dest_name
  const destId = resolveRestorePointDestId(point, jobs)
  if (destId <= 0) return ''
  const found = (storageList || []).find((s) => Number(s.id) === destId)
  if (found?.name) return found.name
  const jobId = Number(point?.jobId ?? point?.job_id ?? 0)
  const job = toJobMap(jobs).get(jobId)
  const sec = (job?.secondary_destinations || []).find((sd) => Number(sd.storage_dest_id) === destId)
  if (sec?.storage_dest_name) return sec.storage_dest_name
  return `Destination #${destId}`
}

/**
 * Reports whether a Restore Point lives on its Job's Primary Destination.
 *
 * @param {Record<string, any>} point
 * @param {Record<string, any> | null | undefined} job
 * @returns {boolean}
 */
export function isPrimaryRestorePoint(point, job) {
  const jobPrimary = Number(job?.storage_dest_id || 0)
  const rpDest = Number(point?.storage_dest_id || 0)
  if (jobPrimary <= 0 || rpDest <= 0) return true
  return rpDest === jobPrimary
}

/**
 * Sorts Restore Points newest-first while preferring the Primary Destination
 * copy over Secondary copies when multiple Restore Points come from the same
 * Backup Run (`job_run_id`) or share the same timestamp for a Job.
 *
 * @param {Array<Record<string, any>>} points
 * @param {Map<number, any> | Array<Record<string, any>>} [jobs]
 */
export function sortRestorePointsForDisplay(points, jobs = []) {
  const jobMap = toJobMap(jobs)
  const list = Array.isArray(points) ? points : []

  const toTimestamp = (p) => {
    const ms = new Date(p?.created_at || 0).getTime()
    return Number.isFinite(ms) ? ms : 0
  }
  const groupKey = (p) => {
    const jobId = Number(p?.jobId ?? p?.job_id ?? 0)
    const runId = Number(p?.job_run_id || 0)
    return jobId > 0 && runId > 0 ? `${jobId}:${runId}` : ''
  }

  // Precompute each (jobId, job_run_id) group's canonical timestamp (max created_at
  // in that group) so the comparator is strictly transitive across all pairs.
  const groupMaxTime = new Map()
  for (const p of list) {
    const key = groupKey(p)
    if (!key) continue
    const ts = toTimestamp(p)
    const prev = groupMaxTime.get(key)
    if (prev === undefined || ts > prev) {
      groupMaxTime.set(key, ts)
    }
  }

  const canonicalTime = (p) => {
    const key = groupKey(p)
    return key ? (groupMaxTime.get(key) ?? toTimestamp(p)) : toTimestamp(p)
  }

  return [...list].sort((a, b) => {
    const timeDiff = canonicalTime(b) - canonicalTime(a)
    if (timeDiff !== 0) return timeDiff

    const runDiff = Number(b?.job_run_id || 0) - Number(a?.job_run_id || 0)
    if (runDiff !== 0) return runDiff

    const jobA = jobMap.get(Number(a?.jobId ?? a?.job_id ?? 0))
    const jobB = jobMap.get(Number(b?.jobId ?? b?.job_id ?? 0))
    const aPrimary = isPrimaryRestorePoint(a, jobA)
    const bPrimary = isPrimaryRestorePoint(b, jobB)
    if (aPrimary !== bPrimary) return aPrimary ? -1 : 1

    const nameDiff = String(a?.storage_dest_name || '').localeCompare(String(b?.storage_dest_name || ''))
    if (nameDiff !== 0) return nameDiff
    return Number(b?.id || 0) - Number(a?.id || 0)
  })
}

/**
 * Collects distinct Destinations present across a list of Restore Points,
 * ordered Primary-first then alphabetically by name.
 *
 * @param {Array<Record<string, any>>} points
 * @param {Array<Record<string, any>>} [storageList]
 * @param {Map<number, any> | Array<Record<string, any>>} [jobs]
 * @returns {Array<{ id: number, name: string, isPrimary: boolean }>}
 */
export function collectRestorePointDestinations(points, storageList = [], jobs = []) {
  const jobMap = toJobMap(jobs)
  const byId = new Map()
  for (const rp of Array.isArray(points) ? points : []) {
    const id = resolveRestorePointDestId(rp, jobMap)
    if (id <= 0) continue
    const name = resolveRestorePointDestName(rp, storageList, jobMap)
    const job = jobMap.get(Number(rp?.jobId ?? rp?.job_id ?? 0))
    const primary = isPrimaryRestorePoint(rp, job)
    const existing = byId.get(id)
    if (!existing) {
      byId.set(id, { id, name, isPrimary: primary })
    } else if (primary && !existing.isPrimary) {
      existing.isPrimary = true
    }
  }
  return Array.from(byId.values()).sort((a, b) => {
    if (a.isPrimary !== b.isPrimary) return a.isPrimary ? -1 : 1
    return a.name.localeCompare(b.name, undefined, { sensitivity: 'base' })
  })
}

/**
 * Lists the Destinations that would keep a Job's Restore Points after the
 * edit (#857): those the Job targeted when the form opened (`savedDestIds`)
 * that are neither the edited Primary nor an edited Secondary. Destinations
 * the Job had already left are not news to this edit and are skipped.
 *
 * @param {Array<{storage_dest_id: number, storage_dest_name?: string, restore_point_count: number}> | null | undefined} held
 *   `restore_point_destinations` from `GET /jobs/{id}`
 * @param {number} primaryId edited Primary Destination
 * @param {Array<{storage_dest_id: number}> | null | undefined} secondaries edited Secondary Destinations
 * @param {Array<{id: number, name: string}> | null | undefined} storageList
 * @param {number[] | null | undefined} savedDestIds the Job's saved Primary and Secondary ids
 * @returns {Array<{id: number, name: string, count: number}>}
 */
export function restorePointsLeftBehind(held, primaryId, secondaries, storageList, savedDestIds) {
  if (!Array.isArray(held) || !Array.isArray(savedDestIds)) return []
  const saved = new Set(savedDestIds.map(Number))
  const kept = new Set([Number(primaryId) || 0, ...(secondaries || []).map((s) => Number(s?.storage_dest_id) || 0)])
  const out = []
  for (const h of held) {
    const id = Number(h?.storage_dest_id) || 0
    const count = Number(h?.restore_point_count) || 0
    if (id <= 0 || count <= 0 || !saved.has(id) || kept.has(id)) continue
    const name = h.storage_dest_name || (storageList || []).find((s) => s.id === id)?.name || `Destination ${id}`
    out.push({ id, name, count })
  }
  return out
}
