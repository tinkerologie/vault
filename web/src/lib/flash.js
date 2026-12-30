// Flash Drive Backup helpers for the UI (#796). A Flash Drive item is a folder
// item whose settings carry preset "flash"; the server-side rules live in
// internal/flash and these mirror them for display.

import { hasKeyfile } from './keyfile.js'

export const FLASH_SCOPE_FULL = 'full'
export const FLASH_SCOPE_CONFIG = 'config'

/** An item's settings as an object, whether stored as JSON or not. */
export function settingsOf(item) {
  const raw = item?.settings
  if (!raw) return {}
  if (typeof raw === 'object') return raw
  try {
    const parsed = JSON.parse(raw)
    return parsed && typeof parsed === 'object' ? parsed : {}
  } catch {
    return {}
  }
}

/** True for a folder item that carries the Flash Drive preset. A custom
 *  folder that points at /boot is not one. */
export function isFlashItem(item) {
  if (item?.item_type !== 'folder') return false
  const preset = settingsOf(item).preset
  return typeof preset === 'string' && preset.trim().toLowerCase() === 'flash'
}

/** The item's scope, with the server's defaults: whole drive, logs left out. */
export function flashOptions(item) {
  const s = settingsOf(item)
  return {
    scope: s.flash_scope === FLASH_SCOPE_CONFIG ? FLASH_SCOPE_CONFIG : FLASH_SCOPE_FULL,
    includeLogs: s.include_logs === true,
  }
}

/** Returns a copy of item with the given scope and/or include_logs applied. */
export function withFlashOptions(item, { scope, includeLogs } = {}) {
  const s = { ...settingsOf(item) }
  if (scope !== undefined) s.flash_scope = scope
  if (includeLogs !== undefined) s.include_logs = includeLogs
  return { ...item, settings: JSON.stringify(s) }
}

/** Mirrors flash.UnencryptedDestination: a Flash Drive item on a Job without
 *  age encryption, going to a Destination without deduplication or a keyfile. An unknown
 *  Destination never warns. */
export function flashUnencrypted(job, dest) {
  if (!dest || job?.encryption === 'age' || dest.dedup_enabled || hasKeyfile(dest)) return false
  return (job?.items || []).some(isFlashItem)
}

/** The scope a Restore Point recorded for a Flash Drive item. Points from
 *  before scopes existed hold no record and were whole-drive backups. */
export function flashScopeOfPoint(point, itemName) {
  let meta = point?.metadata
  if (typeof meta === 'string') {
    try { meta = JSON.parse(meta) } catch { meta = null }
  }
  const scope = meta?.flash_items?.[itemName]?.flash_scope
  return scope === FLASH_SCOPE_CONFIG ? FLASH_SCOPE_CONFIG : FLASH_SCOPE_FULL
}
