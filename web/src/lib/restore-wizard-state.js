/**
 * Per-job state rules for the restore wizard (#702).
 *
 * A chosen Restore Point, its options and its file selection belong to one
 * job. Going back to change the item selection must keep that state for every
 * job whose selected items are unchanged, and reset only the jobs whose item
 * set changed. Plain JS so it runs under the node Vitest project.
 */

import { parsePointMetadata } from './restore-plan.js'
import { effectiveItemType, itemDisplayLabel } from './utils.js'

/**
 * Every item the wizard can restore: each job's current items plus the items
 * only its retained Restore Points still hold, such as a deleted container
 * (#669). One entry per type and name, linked to every job that has it.
 * `latest` is the item's newest Restore Point across those jobs, from the
 * daemon's latest_restore_point (#927): { created_at, verified, out_of_date }.
 *
 * @param {Array<any>} jobs detailed jobs, optionally with historical_items
 * @returns {Array<any>}
 */
export function gatherRestorableItems(jobs) {
  const byKey = new Map()
  const add = (job, item, historical) => {
    const type = effectiveItemType(item)
    const key = `${type}:${itemDisplayLabel(item)}`
    let entry = byKey.get(key)
    if (!entry) {
      entry = {
        name: item.item_name,
        type,
        item_name: item.item_name,
        item_type: type,
        item_id: item.item_id,
        settings: item.settings,
        jobs: [],
        historicalJobIds: [],
        historical: true,
        lastBackupAt: null,
        latest: null,
        has_icon: false,
      }
      byKey.set(key, entry)
    }
    // Any listing that reports an icon means the daemon serves one (#939).
    if (item.has_icon === true) entry.has_icon = true
    const latest = item.latest_restore_point
    if (latest?.created_at && (!entry.latest || latest.created_at > entry.latest.created_at)) entry.latest = latest
    if (!entry.jobs.some((j) => j.id === job.id)) entry.jobs.push(job)
    if (historical) {
      entry.historicalJobIds.push(job.id)
      if (item.last_backup_at && (!entry.lastBackupAt || item.last_backup_at > entry.lastBackupAt)) entry.lastBackupAt = item.last_backup_at
    } else {
      entry.historical = false
      if (entry.settings == null) entry.settings = item.settings
    }
  }
  for (const job of jobs || []) {
    if (!job) continue
    for (const item of job.items || []) add(job, item, false)
    for (const item of job.historical_items || []) add(job, item, true)
  }
  return Array.from(byKey.values())
}

function jobIdOf(job) {
  return job?.id ?? job
}

/**
 * The sorted selected item keys of each job, joined into one comparable string.
 *
 * @param {Array<{ jobs?: Array<any> }>} selected
 * @param {(item: any) => string} keyFn
 * @returns {Map<any, string>}
 */
export function jobItemSignatures(selected, keyFn) {
  const keys = new Map()
  for (const item of selected || []) {
    for (const job of item.jobs || []) {
      const id = jobIdOf(job)
      if (!keys.has(id)) keys.set(id, [])
      keys.get(id).push(keyFn(item))
    }
  }
  const signatures = new Map()
  for (const [id, list] of keys) signatures.set(id, [...new Set(list)].sort().join('|'))
  return signatures
}

/**
 * Compares the current selection with the item sets recorded when each job's
 * state was made.
 *
 * @param {{ selected: Array<any>, recorded: Map<any, string>, keyFn: (item: any) => string }} input
 * @returns {{ kept: any[], cleared: any[], dropped: any[], added: any[], signatures: Map<any, string> }}
 *   kept: unchanged jobs; cleared: jobs whose item set changed; dropped: jobs
 *   with no selected item left; added: jobs with no recorded state yet.
 */
export function reconcileJobState({ selected, recorded, keyFn }) {
  const signatures = jobItemSignatures(selected, keyFn)
  const kept = []
  const cleared = []
  const added = []
  for (const [id, signature] of signatures) {
    if (!recorded.has(id)) added.push(id)
    else if (recorded.get(id) === signature) kept.push(id)
    else cleared.push(id)
  }
  const dropped = [...recorded.keys()].filter((id) => !signatures.has(id))
  return { kept, cleared, dropped, added, signatures }
}

/**
 * The names of the items a finished Restore Run did not restore, read from
 * its per-item results; null when the run records none (#701).
 *
 * @param {{ log?: string } | null | undefined} run
 * @returns {Set<string> | null}
 */
export function failedRestoreItemNames(run) {
  if (!run?.log) return null
  let items
  try {
    items = JSON.parse(run.log)
  } catch {
    return null
  }
  if (!Array.isArray(items)) return null
  return new Set(items.filter((i) => i && i.status !== 'ok' && i.name).map((i) => i.name))
}

/**
 * Whether a job's restore needs an explicit destination: it includes a folder
 * or ZFS item that has left that job, so its original location isn't
 * recorded (#669). Containers and VMs restore from their saved configuration.
 * @param {{ jobId: number, items: Array<{ type: string, historicalJobIds?: number[] }> } | null | undefined} unit
 */
export function unitNeedsDestination(unit) {
  if (!unit) return false
  return unit.items.some((item) => (item.type === 'folder' || item.type === 'zfs') && (item.historicalJobIds || []).includes(unit.jobId))
}

/** Identifies a restore point across jobs. @param {{ jobId: number, id: number } | null | undefined} point */
export function pointKey(point) {
  return point ? `${point.jobId}:${point.id}` : ''
}

/**
 * Whether a picker entry's loaded file list belongs to this restore point.
 * A list loaded from another job's point must never be sent with this one.
 * @param {{ model?: any, pointKey?: string } | null | undefined} entry
 * @param {{ jobId: number, id: number } | null | undefined} point
 */
export function pickerMatchesPoint(entry, point) {
  return !!entry?.model && !!point && entry.pointKey === pointKey(point)
}

/**
 * Whether a Restore Point holds every named item as deduplicated data, so its
 * repository's key opens them and not the passphrase of the Job (#1013).
 * @param {{ manifest_id?: any, metadata?: any } | null | undefined} point
 * @param {string[]} names
 */
export function itemsAreDeduplicated(point, names) {
  if (!point || names.length === 0) return false
  let manifests
  try {
    manifests = (typeof point.metadata === 'string' ? JSON.parse(point.metadata) : point.metadata)?.item_manifests
  } catch {
    return false
  }
  return manifests ? names.every((name) => !!manifests[name]) : !!point.manifest_id
}

/**
 * Whether a restore of a Restore Point reads encrypted archives: 'age',
 * 'none', or 'unknown' when an older point did not record it and the
 * pre-flight has to tell. The Job's setting can have changed since, so it is
 * only a hint (#1038). An incremental or
 * differential point also reads the points it is based on.
 * @param {{ id?: number, metadata?: any, backup_type?: string, parent_restore_point_id?: number }} point
 * @param {any[]} points the other points of its Job
 * @param {{ encryption?: string } | null | undefined} job
 * @returns {'age' | 'none' | 'unknown'}
 */
export function pointEncryption(point, points, job) {
  const seen = new Set()
  let unknown = false
  for (let step = point; step && !seen.has(step); step = step.backup_type === 'full' ? null : points.find((p) => p.id === step.parent_restore_point_id)) {
    seen.add(step)
    const meta = parsePointMetadata(step.metadata)
    const files = Object.values(meta.checksums || {}).flatMap((item) => Object.keys(item || {}))
    if (meta.encryption ? meta.encryption === 'age' : files.some((name) => name.endsWith('.age'))) return 'age'
    if (!meta.encryption && files.length === 0) unknown = true
  }
  return unknown && job?.encryption === 'age' ? 'unknown' : 'none'
}

/**
 * What the latest pre-flight says about opening the backup:
 * 'passphrase' when a Backup Passphrase opens it, 'no_recovery_copy' when none
 * can, '' when it is not locked. 'passphrase' stays after a check that passes,
 * so the passphrase can still be changed, and a pre-flight that did not get as
 * far as this check changes nothing.
 * @param {{ checks?: { id: string, status: string, code?: string }[] } | null | undefined} result
 * @param {string} current
 */
export function repositoryLockAfter(result, current) {
  const check = result?.checks?.find((c) => c.id === 'decryptable')
  if (!check) return current
  if (check.code === 'passphrase_required' || check.code === 'passphrase_wrong') return 'passphrase'
  if (check.code === 'no_recovery_copy') return 'no_recovery_copy'
  return current === 'passphrase' ? current : ''
}
