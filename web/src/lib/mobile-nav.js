// Mobile navigation: the bottom bar plus the More sheet (#530). The sheet is
// derived from the sidebar's filtered inventory, so a page can't be missing from
// both places, and feature flags and replica mode apply to it the same way.

// Flows started from a page, not destinations of their own (#938): Recover
// Vault opens from Disaster Recovery, and Migration from Storage. One mapping,
// so the sidebar and the mobile nav highlight the same entry.
const CHILD_ROUTES = { '/recover': '/recovery', '/migration': '/storage' }

/**
 * The navigation entry's route that owns this route.
 * @param {string} route
 * @returns {string}
 */
export function navOwner(route) {
  return Object.hasOwn(CHILD_ROUTES, route) ? CHILD_ROUTES[route] : route
}

/**
 * Whether a navigation entry (sidebar, bottom bar or More sheet) owns the route.
 * @param {string} path
 * @param {string} route
 */
export function isNavActive(path, route) {
  const owner = navOwner(route)
  return path === '/' ? owner === '/' : owner.startsWith(path)
}

/**
 * Entries the bottom bar doesn't show, in sidebar order.
 * @template {{ path: string }} T
 * @param {T[]} nav The already-filtered inventory.
 * @param {string[]} barPaths
 * @returns {T[]}
 */
export function moreNavItems(nav, barPaths) {
  return nav.filter((item) => !barPaths.includes(item.path))
}

/**
 * Whether the route belongs to a page in the More sheet.
 * @param {{ path: string, external?: boolean }[]} items
 * @param {string} route
 */
export function isMoreActive(items, route) {
  return items.some((item) => !item.external && isNavActive(item.path, route))
}

/**
 * Groups entries into contiguous sections. A section appears only with at least
 * one visible entry, so hidden pages never leave an empty header behind.
 * @template {{ section?: string }} T
 * @param {T[]} items
 * @returns {{ section: string | null, items: T[] }[]}
 */
export function groupBySection(items) {
  /** @type {{ section: string | null, items: T[] }[]} */
  const groups = []
  /** @type {Record<string, { section: string | null, items: T[] }>} */
  const bySection = {}
  for (const item of items) {
    const key = item.section ?? '__none__'
    if (!bySection[key]) {
      bySection[key] = { section: item.section ?? null, items: [] }
      groups.push(bySection[key])
    }
    bySection[key].items.push(item)
  }
  return groups
}
