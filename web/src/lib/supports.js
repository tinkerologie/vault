// What a Destination supports, as the daemon reports it (#1123). The daemon
// refuses the rest itself; the UI hides or disables it before that.

import { isFlashItem, settingsOf } from './flash.js'
import { hasKeyfile } from './keyfile.js'
import { resolveRestorePointDestId } from './multi-dest.js'
import { parseConfig } from './utils.js'

const ITEM_NEEDS = {
  container: ['backup_container', 'container backups'],
  vm: ['backup_vm', 'VM backups'],
  folder: ['backup_folder', 'folder backups'],
  plugin: ['backup_plugin', 'plugin backups'],
  zfs: ['backup_zfs', 'ZFS dataset backups'],
}
const FLASH_NEED = ['backup_flash', 'Flash Drive Backups']

/**
 * True unless the daemon says that the Destination does not support the action.
 * A Destination that is not known, or comes without the field, is not refused.
 *
 * @param {{ supports?: Record<string, boolean> } | null | undefined} dest
 * @param {string} action
 */
export function supports(dest, action) {
  return dest?.supports?.[action] !== false
}

/**
 * True when Vault deletes old backups on the Destination by each Job's Retention
 * Policy. On Proxmox Backup Server that is a setting of the Destination (#1128).
 * It mirrors deststore.AppliesRetention.
 *
 * @param {{ type?: string, config?: any, supports?: Record<string, boolean> } | null | undefined} dest
 */
export function appliesRetention(dest) {
  return supports(dest, 'delete_backups') && (dest?.type !== 'pbs' || parseConfig(dest.config)?.retention_mode === 'vault')
}

/**
 * True when Proxmox Backup Server deletes the old backups, by the choice of the
 * operator. It mirrors deststore.ServerManagesRetention.
 */
export function serverManagesRetention(dest) {
  return supports(dest, 'delete_backups') && !appliesRetention(dest)
}

/**
 * The first Restore Point of a list, the newest first, whose backup is not known
 * to be gone. It mirrors db.NewestAvailable.
 */
export function newestAvailable(points) {
  return (points || []).find((p) => !p.unavailable_reason)
}

/** The Restore Point's Destination, when it is known. */
export function pointDestination(point, storageList, jobs) {
  const id = resolveRestorePointDestId(point, jobs)
  return (storageList || []).find((d) => d.id === id)
}

/** True when at least one Destination supports the action, or none is known. */
export function anySupports(dests, action) {
  return dests.length === 0 || dests.some((d) => supports(d, action))
}

/** True when the Restore Point's Destination supports the action. */
export function pointSupports(point, action, storageList, jobs) {
  return supports(pointDestination(point, storageList, jobs), action)
}

/** A Job's known Destinations, the Primary first. */
export function jobDestinations(job, storageList) {
  return [job?.storage_dest_id, ...(job?.secondary_destinations || []).map((d) => d.storage_dest_id)]
    .map((id) => (storageList || []).find((d) => d.id === Number(id)))
    .filter(Boolean)
}

/** A container that Vault stops and starts with its group but never stores. */
function isCoordinateOnly(item) {
  const s = settingsOf(item)
  return item.item_type === 'container' && s.skip_backup === true && typeof s.group === 'string' && s.group.trim() !== ''
}

/**
 * Why a Job cannot store its backups on dest, or ''. It mirrors
 * deststore.CheckTarget, which refuses the same when the Job is saved.
 *
 * @param {Record<string, any>} dest
 * @param {'primary' | 'secondary'} role
 * @param {{ encryption?: string, items?: Array<Record<string, any>> }} job
 */
export function targetRefusal(dest, role, job) {
  const needs = [[role, role === 'primary' ? 'being a Primary Destination' : 'being a Secondary Destination']]
  for (const item of job?.items || []) {
    if (isCoordinateOnly(item)) continue
    const need = isFlashItem(item) ? FLASH_NEED : ITEM_NEEDS[item.item_type]
    if (need) needs.push(need)
  }
  const missing = needs.find(([action]) => !supports(dest, action))
  if (missing) return `does not support ${missing[1]}`
  return job?.encryption === 'age' ? encryptionRefusal(dest) : ''
}

/**
 * Why dest cannot hold encrypted backups, or ''. A Destination encrypts with the
 * Backup Passphrase, or with a keyfile of its own (#1126).
 */
export function encryptionRefusal(dest) {
  if (supports(dest, 'encryption') || hasKeyfile(dest)) return ''
  return dest.supports.keyfile_encryption === true
    ? 'has no PBS keyfile to encrypt with'
    : 'does not support Jobs encrypted with the Backup Passphrase'
}

/**
 * True when both Destinations are one place on a Proxmox Backup Server, which
 * takes one backup of a Job at a time. The daemon knows more names of a server
 * and refuses the rest, see deststore.CheckTogether.
 */
function samePlace(a, b) {
  if (a.type !== 'pbs' || b.type !== 'pbs') return false
  const place = (dest) => {
    const c = parseConfig(dest.config) || {}
    const text = (v) => String(v ?? '').trim()
    return [text(c.host).toLowerCase(), Number(c.port) || 8007, text(c.datastore), text(c.namespace).replace(/^\/+|\/+$/g, '')].join('\n')
  }
  return place(a) === place(b)
}

/** The first Destination of the Job that refuses it, as a sentence, or ''. */
export function jobRefusal(job, storageList) {
  const primaryId = Number(job?.storage_dest_id || 0)
  const dests = jobDestinations(job, storageList)
  for (const [i, dest] of dests.entries()) {
    const why = targetRefusal(dest, dest.id === primaryId ? 'primary' : 'secondary', job)
    if (why) return `${dest.name} ${why}`
    const twin = dests.slice(0, i).find((d) => d.id !== dest.id && samePlace(d, dest))
    if (twin) return `${dest.name} is the same datastore and namespace as ${twin.name}. Use only one of them`
  }
  return ''
}
