import { parseConfig } from './utils.js'

function normalizePath(p) {
  const trimmed = (p || '').trim()
  if (!trimmed) return ''
  const stripped = trimmed.replace(/\/+$/, '')
  return stripped || '/'
}

export function pathsOverlap(a, b) {
  const ca = normalizePath(a)
  const cb = normalizePath(b)
  if (!ca || !cb) return false
  if (ca === cb) return true
  if (ca === '/') return cb.startsWith('/')
  if (cb === '/') return ca.startsWith('/')
  return ca.startsWith(`${cb}/`) || cb.startsWith(`${ca}/`)
}

export function validateDestPathAgainstRoots(path, roots) {
  const clean = (path || '').trim()
  if (!clean) return ''
  for (const root of roots || []) {
    if (pathsOverlap(clean, root)) {
      return 'Destination path must not overlap the AppData Backup source folder.'
    }
  }
  return ''
}

export function destinationOverlapsRoots(dest, roots) {
  if (!dest || dest.type !== 'local') return false
  const cfg = parseConfig(dest.config)
  const p = (cfg?.path || '').trim()
  if (!p) return false
  return Boolean(validateDestPathAgainstRoots(p, roots))
}

export function sessionHasConfig(session) {
  const schedules = session?.schedules ?? []
  return (
    Boolean(session?.config_path?.trim()) ||
    schedules.some((sc) => (sc.settings_summary?.settings_version ?? 0) > 0)
  )
}

export function buildChecklistItems(sc) {
  if (Array.isArray(sc?.preview_items) && sc.preview_items.length > 0) {
    return sc.preview_items
  }

  const summary = sc?.settings_summary || {}
  const missingSet = new Set(sc?.missing_containers ?? [])
  const items = []
  const seen = Object.create(null)

  const addContainer = (name) => {
    const clean = (name || '').trim()
    if (!clean || clean.startsWith('__grp__') || seen[clean]) return
    seen[clean] = true
    const ov = summary.container_overrides?.[clean]
    const stale = missingSet.has(clean)
    items.push({
      key: `container:${clean}`,
      item_type: 'container',
      item_name: clean,
      group: (ov?.group || '').trim(),
      stale,
      pre_checked: !stale,
    })
  }

  if (Array.isArray(sc?.preview_containers) && sc.preview_containers.length > 0) {
    for (const name of sc.preview_containers) addContainer(name)
  } else {
    const isSkipped = (name) => {
      const ov = summary.container_overrides?.[name]
      if (ov?.skip) return ov.skip.toLowerCase() === 'yes'
      return Boolean(summary.default_skip)
    }
    if (sc?.schedule_key === 'extra') {
      const allowed = new Set((summary.extra_containers ?? []).map((c) => (c || '').trim()).filter(Boolean))
      for (const name of summary.container_order ?? []) {
        if (allowed.has((name || '').trim())) addContainer(name)
      }
      for (const name of summary.extra_containers ?? []) addContainer(name)
    } else {
      for (const name of summary.container_order ?? []) {
        const clean = (name || '').trim()
        if (clean && !isSkipped(clean)) addContainer(clean)
      }
      for (const name of Object.keys(summary.container_overrides ?? {}).sort()) {
        if (!isSkipped(name)) addContainer(name)
      }
    }
  }

  for (const missing of sc?.missing_containers ?? []) {
    addContainer(missing)
  }

  if (summary.flash_backup) {
    items.push({
      key: 'flash:/boot',
      item_type: 'folder',
      item_name: 'Flash Drive',
      path: '/boot',
      preset: 'flash',
      pre_checked: true,
    })
  }

  for (const rawPath of summary.include_files ?? []) {
    const clean = (rawPath || '').trim().replace(/\/+$/, '')
    if (!clean || !clean.startsWith('/')) continue
    if (sc?.source_root && pathsOverlap(clean, sc.source_root)) continue
    const base = clean.split('/').filter(Boolean).pop() || clean
    items.push({
      key: `folder:${clean}`,
      item_type: 'folder',
      item_name: base,
      path: clean,
      preset: '',
      pre_checked: true,
    })
  }

  return items
}

export function defaultCheckedMap(sc) {
  const map = {}
  for (const item of buildChecklistItems(sc)) {
    map[item.key] = Boolean(item.pre_checked)
  }
  return map
}

export function getSelectedItemKeys(sc, checkedItems) {
  const items = buildChecklistItems(sc)
  if (items.length === 0) return null
  const checked = checkedItems || {}
  return items.filter((it) => Boolean(checked[it.key])).map((it) => it.key)
}
