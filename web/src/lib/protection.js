// One protection classification for the Dashboard and Disaster Recovery, so both
// pages count the same items the same way (#708, #694). The server decides which
// job items are protected, out of date or pending (GET /health/summary); this
// adds discovered items in no job, which only discovery knows about.
//
//   protected    a recent enough Restore Point holds it (green)
//   out_of_date  its newest Restore Point is older than its schedule allows
//   pending      in a job, waiting for its first backup
//   unprotected  discovered, in no job, not ignored
//   ignored      explicitly excluded by the operator from tracking (#834)
//   unknown      the summary failed to load, so nothing is known (never green)

import { formatInt } from './utils.js'

/** @typedef {'protected'|'out_of_date'|'pending'|'unprotected'|'ignored'|'unknown'} ProtectionState */
/** @typedef {{ key: string, type: string, name: string, group: 'container'|'vm'|'folder'|'flash', source: any, state: ProtectionState, lastBackupAt: string|null }} ProtectedItem */

/**
 * The state of one item key ("type:name") in the health summary.
 * Active states (protected, out_of_date, pending) always win over ignored.
 * @param {string} key
 * @param {any} summary GET /health/summary, or null when it failed.
 * @param {string[]} [ignoredKeys] Optional override for summary.ignored_keys.
 * @returns {ProtectionState}
 */
export function protectionState(key, summary, ignoredKeys) {
  if (!summary) return 'unknown'
  if ((summary.protected_keys || []).includes(key)) {
    return (summary.out_of_date_keys || []).includes(key) ? 'out_of_date' : 'protected'
  }
  if ((summary.pending_keys || []).includes(key)) return 'pending'
  const ignored = ignoredKeys ?? summary.ignored_keys ?? []
  if (ignored.includes(key)) return 'ignored'
  return 'unprotected'
}

const nameOf = (key) => key.slice(key.indexOf(':') + 1)

// Ignored Items are containers or VMs (the API accepts no other type).
const DISCOVERY_LIST = { container: 'containers', vm: 'vms' }

/**
 * Splits Ignored Item keys ("type:name") by whether the item is on this server
 * (#929). An Ignored Item outlives its container or VM, so Settings lists every
 * row while the protection counts only see discovered items. An item is "not
 * found" only when its type is tracked and its discovery succeeded and does
 * not list it; when tracking is off, discovery failed, or the type has no
 * discovery, it is unchecked. Settings, the Dashboard and Disaster Recovery
 * all use this rule, so they agree.
 * @param {string[] | undefined} keys
 * @param {{ discovered?: { containers?: any[], vms?: any[] }, available?: { containers?: boolean, vms?: boolean }, enabled?: { containers?: boolean, vms?: boolean } }} [input]
 * @returns {{ present: string[], notFound: string[], unchecked: string[] }}
 */
export function splitIgnoredItems(keys, { discovered = {}, available = {}, enabled = {} } = {}) {
  /** @type {{ present: string[], notFound: string[], unchecked: string[] }} */
  const out = { present: [], notFound: [], unchecked: [] }
  const names = {}
  for (const key of keys || []) {
    const sep = key.indexOf(':')
    const list = sep > 0 ? DISCOVERY_LIST[key.slice(0, sep)] : undefined
    if (!list || !available[list] || enabled[list] === false) {
      out.unchecked.push(key)
      continue
    }
    names[list] ??= new Set((discovered[list] || []).map((src) => src?.name))
    ;(names[list].has(key.slice(sep + 1)) ? out.present : out.notFound).push(key)
  }
  return out
}

/**
 * @param {object} input
 * @param {any} input.summary GET /health/summary, or null when it failed.
 * @param {{ containers?: any[], vms?: any[], folders?: any[] }} [input.discovered] Discovery results.
 * @param {{ containers?: boolean, vms?: boolean, folders?: boolean }} [input.available] Whether each discovery succeeded.
 * @param {{ containers?: boolean, vms?: boolean, folders?: boolean, flash?: boolean }} [input.enabled] Which item types are tracked (Settings).
 * @param {string[]} [input.ignoredKeys] Optional override for summary.ignored_keys.
 */
export function classifyProtection({ summary, discovered = {}, available = {}, enabled = {}, ignoredKeys }) {
  const on = { containers: true, vms: true, folders: true, flash: true, ...enabled }
  const jobKeys = summary ? [...(summary.protected_keys || []), ...(summary.pending_keys || [])] : []
  const keysOfType = (type) => [...new Set(jobKeys.filter((key) => key.startsWith(`${type}:`)))]
  const lastBackups = summary?.item_last_backup_at || {}

  /** @returns {ProtectedItem} */
  const item = (type, group, name, source) => {
    const key = `${type}:${name}`
    return { key, type, name, group, source, state: protectionState(key, summary, ignoredKeys), lastBackupAt: lastBackups[key] ?? null }
  }
  const unique = (items) => [...new Map(items.map((it) => [it.key, it])).values()]

  // Discovery is the list of what exists, when it worked. When it didn't, the
  // job items are the best record left, so they still count.
  const byDiscovery = (type, list, isAvailable, isOn) => {
    if (!isOn) return []
    if (isAvailable) return unique((list || []).map((src) => item(type, type, src.name, src)))
    return keysOfType(type).map((key) => item(type, type, nameOf(key), { name: nameOf(key) }))
  }
  const container = byDiscovery('container', discovered.containers, available.containers, on.containers)
  const vm = byDiscovery('vm', discovered.vms, available.vms, on.vms)

  // Folder discovery only lists presets such as the Flash Drive; custom folders
  // exist only as job items, so those always count.
  const folder = []
  const flash = []
  const seenFolders = new Set()
  // Flash Drive names stay out of the folder fallback even when flash tracking
  // is off, so turning it off removes their counts and warnings.
  const flashNames = new Set()
  if (available.folders) {
    for (const src of discovered.folders || []) {
      const isFlash = src.settings?.preset === 'flash'
      if (isFlash) flashNames.add(src.name)
      if (!(isFlash ? on.flash : on.folders) || seenFolders.has(src.name)) continue
      seenFolders.add(src.name)
      ;(isFlash ? flash : folder).push(item('folder', isFlash ? 'flash' : 'folder', src.name, src))
    }
  }
  if (on.folders || (!available.folders && on.flash)) {
    for (const key of keysOfType('folder')) {
      const name = nameOf(key)
      if (seenFolders.has(name) || flashNames.has(name)) continue
      seenFolders.add(name)
      folder.push(item('folder', 'folder', name, { name }))
    }
  }

  const all = [...container, ...vm, ...folder, ...flash]
  // Ignored Items whose container or VM is gone are not counted above; name
  // them so a page can explain why Settings lists more (#929).
  const ignoredNotFound = summary
    ? splitIgnoredItems(ignoredKeys ?? summary.ignored_keys, { discovered, available, enabled: on }).notFound
    : []
  const ignored = all.filter((it) => it.state === 'ignored')
  const tracked = (list) => list.filter((it) => it.state !== 'ignored')
  const trackedAll = tracked(all)
  const count = (state) => trackedAll.filter((it) => it.state === state).length
  return {
    known: Boolean(summary),
    groups: {
      container: tracked(container),
      vm: tracked(vm),
      folder: tracked(folder),
      flash: tracked(flash),
    },
    items: all,
    ignored,
    ignoredNotFound,
    counts: {
      total: trackedAll.length,
      protected: count('protected'),
      outOfDate: count('out_of_date'),
      pending: count('pending'),
      unprotected: count('unprotected'),
      ignored: ignored.length,
    },
  }
}

/**
 * The Ignored Item count for a status pill (#929). It names the Ignored Items
 * that are not on this server, so it adds up to the Settings list.
 * @param {number} present Ignored Items counted on this server.
 * @param {number} notFound Ignored Items whose container or VM is gone.
 */
export function ignoredCountLabel(present, notFound) {
  if (present > 0 && notFound > 0) return `${formatInt(present)} ignored on this server · ${formatInt(notFound)} more not found`
  if (present > 0) return `${formatInt(present)} ignored`
  if (notFound > 0) return `${formatInt(notFound)} ignored, not found on this server`
  return ''
}

/**
 * One sentence about the Ignored Items not on this server (#929).
 * @param {number} notFound
 */
export function ignoredNotFoundNote(notFound) {
  if (notFound <= 0) return ''
  return notFound === 1
    ? '1 more Ignored Item is not found on this server.'
    : `${formatInt(notFound)} more Ignored Items are not found on this server.`
}

/** Whole-number share of items that are protected and up to date. */
export function protectedPercent(counts) {
  return counts.total > 0 ? Math.round((counts.protected / counts.total) * 100) : 0
}

/**
 * Status dot colour per protection state (#710), shared by the Dashboard and
 * Disaster Recovery so a state looks the same on both. Unprotected, ignored and
 * unknown are neutral: green is only for verified protection, and an item
 * waiting to be added to a job is not yet a failure. Every dot sits beside its
 * state's word.
 * @type {Readonly<Record<ProtectionState, string>>}
 */
export const PROTECTION_DOT = Object.freeze({
  protected: 'bg-success',
  out_of_date: 'bg-warning',
  pending: 'bg-info',
  unprotected: 'bg-surface-5',
  ignored: 'bg-surface-5',
  unknown: 'bg-surface-5',
})

/**
 * @param {ProtectionState | string} state
 * @returns {string}
 */
export function protectionDot(state) {
  return PROTECTION_DOT[/** @type {ProtectionState} */ (state)] || PROTECTION_DOT.unknown
}
