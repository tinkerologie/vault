/**
 * Shared anomaly state – rune-backed, survives page navigations.
 *
 * WS handlers call the mutators below; components import getAnomalies()
 * and read reactive state via the returned getters.
 */

import { api } from './api.js'

/** @type {any[]} */
let openList = $state([])

// States that take an anomaly out of the open list. The server's open list
// holds only state 'open', so a dismissed (acknowledged) row leaves it too.
const CLOSED_STATES = new Set(['resolved', 'expected', 'acknowledged'])

export function getAnomalies() {
  return {
    get openList() { return openList },
  }
}

const OPEN_PAGE_LIMIT = 500
const OPEN_MAX_PAGES = 20

/**
 * Every open anomaly, read page by page (#889). One page could leave an older
 * critical anomaly behind 100 newer ones and let the Dashboard look healthy.
 * Throws rather than return a partial list, so a caller shows "unavailable"
 * instead of an undercount.
 * @param {{ listAnomalies: (filter: object) => Promise<any> }} client
 * @returns {Promise<any[]>}
 */
export async function listAllOpenAnomalies(client) {
  const list = []
  let cursor = ''
  for (let page = 0; page < OPEN_MAX_PAGES; page++) {
    const res = await client.listAnomalies({ state: 'open', limit: OPEN_PAGE_LIMIT, order: 'id', cursor })
    list.push(...(res?.anomalies ?? []))
    cursor = res?.next_cursor ?? ''
    if (!cursor) return list
  }
  throw new Error(`more than ${OPEN_PAGE_LIMIT * OPEN_MAX_PAGES} open anomalies`)
}

/** Replace the full open list (called after a refetch). */
export function setOpenList(list) {
  openList = list || []
}

// Live events change the list through these pure steps, so a bulk refetch
// can replay the ones that arrived while it was in flight (#943).

/** @param {any[]} list @param {any} anomaly */
function withRaised(list, anomaly) {
  // Avoid duplicates (idempotent on reconnect).
  return list.some(a => a.id === anomaly.id) ? list : [anomaly, ...list]
}

/** @param {any[]} list @param {any} anomaly */
function withUpdated(list, anomaly) {
  if (CLOSED_STATES.has(anomaly.state)) return list.filter(a => a.id !== anomaly.id)
  return list.some(a => a.id === anomaly.id)
    ? list.map(a => (a.id === anomaly.id ? anomaly : a))
    : [anomaly, ...list]
}

/** @param {any[]} list @param {any[]} ids */
function withAcked(list, ids) {
  const idSet = new Set(ids)
  return list.filter(a => !idSet.has(a.id))
}

/**
 * Live events seen by each refetch still in flight, oldest first.
 * @type {Set<Array<(list: any[]) => any[]>>}
 */
// eslint-disable-next-line svelte/prefer-svelte-reactivity
const refetchJournals = new Set()

/** Apply a live event now, and record it for every refetch in flight. */
function applyLive(step) {
  openList = step(openList)
  for (const journal of refetchJournals) journal.push(step)
}

/** Handle anomaly.raised – prepend to the open list. */
export function handleAnomalyRaised(anomaly) {
  if (!anomaly) return
  applyLive((list) => withRaised(list, anomaly))
}

/** Handle anomaly.updated – replace by id; remove once it is no longer open. */
export function handleAnomalyUpdated(anomaly) {
  if (!anomaly) return
  applyLive((list) => withUpdated(list, anomaly))
}

let bulkRefetchSeq = 0

/**
 * Handle anomaly.bulk_resolved – refetch the open list. The payload names a
 * scope and a count, not the ids, so the shared list (Dashboard count and
 * critical health warning, History badges) reloads to drop what resolved
 * (#943). Live events that arrive while the request is in flight are
 * replayed on the fetched list, so a newly raised alert is never dropped. A
 * failed refetch keeps the current list; only the newest of overlapping
 * refetches is applied.
 * @param {any} _data
 * @param {{ listAnomalies: (filter: object) => Promise<any> }} [client]
 */
export async function handleBulkResolved(_data, client = api) {
  const seq = ++bulkRefetchSeq
  /** @type {Array<(list: any[]) => any[]>} */
  const journal = []
  refetchJournals.add(journal)
  let list
  try {
    list = await listAllOpenAnomalies(client)
  } catch {
    return
  } finally {
    refetchJournals.delete(journal)
  }
  if (seq === bulkRefetchSeq) openList = journal.reduce((acc, step) => step(acc), list)
}

/** Handle anomaly.bulk_acked – remove acknowledged ids from the open list. */
export function handleBulkAcked(data) {
  if (!data?.ids?.length) return
  const ids = data.ids
  applyLive((list) => withAcked(list, ids))
}

/** Handle baseline.updated – no structural change to anomaly list; callers
 *  may subscribe to their own baseline state; here we just expose a hook
 *  so the Jobs page badge can be notified. */
let baselineListeners = []

export function onBaselineUpdated(fn) {
  baselineListeners.push(fn)
  return () => { baselineListeners = baselineListeners.filter(l => l !== fn) }
}

export function notifyBaselineUpdated(data) {
  baselineListeners.forEach(fn => fn(data))
}

/**
 * Compute open anomaly counts per severity level for items matching a filter.
 *
 * @param {((a: any) => boolean) | { scope_kind?: string, scope_id?: number, job_run_id?: number, kind?: string, id?: number, runId?: number } | null} [filter]
 * @param {any[]} [customList] Optional list to evaluate against; defaults to shared openList.
 * @returns {{ critical: number, warning: number, info: number }}
 */
export function getAnomalyCounts(filter, customList) {
  const list = customList ?? openList
  const counts = { critical: 0, warning: 0, info: 0 }
  if (!Array.isArray(list)) return counts

  let predicate = () => true
  if (typeof filter === 'function') {
    predicate = filter
  } else if (filter && typeof filter === 'object') {
    const scopeKind = filter.scope_kind ?? filter.kind
    const scopeId = filter.scope_id ?? filter.id
    const runId = filter.job_run_id ?? filter.runId

    predicate = (a) => {
      if (!a) return false
      if (scopeKind !== undefined && a.scope_kind !== scopeKind) return false
      if (scopeId !== undefined && a.scope_id !== scopeId) return false
      if (runId !== undefined && a.job_run_id !== runId) return false
      return true
    }
  }

  for (const item of list) {
    if (!item) continue
    if (predicate(item)) {
      const sev = item.severity
      if (sev === 'critical' || sev === 'warning' || sev === 'info') {
        counts[sev]++
      }
    }
  }

  return counts
}

/**
 * Format a human-readable tooltip text explaining what the anomaly badges represent
 * and how to act on them.
 *
 * @param {{ critical?: number, warning?: number, info?: number }} counts
 * @returns {string}
 */
export function formatAnomalyTooltip(counts) {
  const parts = []
  if (counts?.critical) parts.push(`${counts.critical} critical`)
  if (counts?.warning) parts.push(`${counts.warning} warning`)
  if (counts?.info) parts.push(`${counts.info} info`)
  const countSummary = parts.join(', ') || '0 anomalies'
  return `Open anomalies (${countSummary}). Review on the Anomalies page to inspect details, mark as expected to update the baseline, or resolve.`
}
