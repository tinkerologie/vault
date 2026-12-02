/** WebSocket client with auto-reconnect */

import { buildApiRequest, getLiveMode } from './runtime-config.js'
import { noteUnauthorized } from './api.js'
import { backoffDelay } from './ws-backoff.js'
import { reconcileRunnerStatus, trackRunState } from './runner-status-sync.js'
import {
  handleAnomalyRaised,
  handleAnomalyUpdated,
  handleBulkResolved,
  handleBulkAcked,
  notifyBaselineUpdated,
  setOpenList,
} from './anomalies.svelte.js'
import {
  handleMountStarted,
  handleMountActive,
  handleMountUnmounted,
  handleMountFailed,
  setActiveMounts,
} from './mounts.svelte.js'

let ws = null
let listeners = []
let reconnectTimer = null
let pollTimer = null
let previousStatus = null
let pollEnabled = false
let pollTicks = 0
/** Open anomalies at the last poll, by id, serialized to detect changes. @type {Map<number, string>} */
let knownAnomalies = new Map()
let anomalyPollInFlight = false
let mountPollInFlight = false
/** Storage destination health/breaker snapshots at the last poll, by id. @type {Record<string, string> | null} */
let knownStorageHealth = null
let storageHealthPollInFlight = false
// Mounts are started by hand, so someone is usually watching: every 10 s.
const MOUNT_POLL_EVERY = 5
// /runner/status polls every 2 s, so these check every 30 s.
const ANOMALY_POLL_EVERY = 15
const STORAGE_HEALTH_POLL_EVERY = 15
// The API's largest page, and a default window that would hide older open ones.
const ANOMALY_POLL_LIMIT = 500
const ANOMALY_POLL_MAX_PAGES = 20
const ANOMALY_POLL_SINCE = '1970-01-01T00:00:00Z'
// Records fetched per check for anomalies that left the open list.
const ANOMALY_POLL_MAX_GONE = 20
// Removals queued for those lookups. Past this, listeners reload instead.
const ANOMALY_POLL_MAX_QUEUED = 200
/** Anomalies that left the open list and haven't been reported yet. @type {number[]} */
let goneAnomalies = []
const ANOMALY_POLL_TIMEOUT_MS = 15000
let status = $state('disconnected')

// Counts live run-state transitions (start/completion). resyncRunnerStatus
// samples it around its fetch so an older snapshot cannot overwrite newer live
// state. Deliberately NOT bumped for every message: anomaly, config, and
// storage events are constant background chatter, and invalidating on those
// would suppress the very completion resync this exists to deliver.
let runStateSeq = 0

// Counts live queue changes, tracked separately from runStateSeq. Folding them
// together would let ordinary queue churn discard the whole snapshot and
// suppress the completion resync this exists to deliver; keeping them apart
// lets a stale queue be dropped on its own.
let queueSeq = 0

// Bounded exponential backoff for reconnection. A fixed 3s uncapped loop churned
// silently forever when the daemon was unreachable; jittered, capped backoff
// (see ws-backoff.js) makes persistent failures gentle on the daemon and
// diagnosable via the connection indicator (issue #250).
let reconnectAttempts = 0

function scheduleReconnect() {
  clearTimeout(reconnectTimer)
  const delay = backoffDelay(reconnectAttempts)
  reconnectAttempts++
  reconnectTimer = setTimeout(connectWs, delay)
}

export function getWsStatus() {
  return status
}

export function onWsMessage(fn) {
  listeners.push(fn)
  return () => {
    listeners = listeners.filter((l) => l !== fn)
  }
}

function emitMessage(msg) {
  listeners.forEach((fn) => {
    try {
      fn(msg)
    } catch (err) {
      console.error('ws listener error', err, msg)
    }
  })
  // Dispatch anomaly events directly into the shared reactive state so all
  // components see live updates without subscribing individually.
  switch (msg.type) {
    case 'anomaly.raised':
      handleAnomalyRaised(msg.data)
      break
    case 'anomaly.updated':
      handleAnomalyUpdated(msg.data)
      break
    case 'anomaly.bulk_resolved':
      handleBulkResolved(msg.data)
      break
    case 'anomaly.bulk_acked':
      handleBulkAcked(msg.data)
      break
    case 'baseline.updated':
      notifyBaselineUpdated(msg.data)
      break
    case 'mount.started':
      handleMountStarted(msg.data)
      break
    case 'mount.active':
      handleMountActive(msg.data)
      break
    case 'mount.unmounted':
      handleMountUnmounted(msg.data)
      break
    case 'mount.failed':
      handleMountFailed(msg.data)
      break
  }
}

// Most recently seen first, as a one-page list comes, so the Dashboard card's
// top rows keep an old anomaly that was seen again.
const bySeenNewest = (a, b) => (Date.parse(b.last_seen_at) || 0) - (Date.parse(a.last_seen_at) || 0) || b.id - a.id

/**
 * Every open anomaly, whatever its age. Returns null unless the whole set was
 * read, because replacing the shared list with part of it would drop the rest.
 */
async function fetchOpenAnomalies(signal) {
  const list = []
  let cursor = ''
  for (let page = 0; page < ANOMALY_POLL_MAX_PAGES; page++) {
    const query = `state=open&since=${encodeURIComponent(ANOMALY_POLL_SINCE)}&limit=${ANOMALY_POLL_LIMIT}&order=id` +
      (cursor ? `&cursor=${encodeURIComponent(cursor)}` : '')
    const { url, options } = buildApiRequest('GET', `/anomalies?${query}`)
    const res = await fetch(url, { ...options, signal })
    noteUnauthorized(res)
    if (!res.ok) return null
    const body = await res.json()
    list.push(...(body?.anomalies ?? []))
    cursor = body?.next_cursor ?? ''
    if (!cursor) return list
  }
  return null
}

/**
 * Stands in for the anomaly.* WebSocket events a polling client never gets.
 * Emits what changed since the last check, so pages keep their usual handling.
 */
async function pollAnomalies() {
  // One at a time, so a slow older response can't overwrite a newer one.
  if (anomalyPollInFlight) return
  anomalyPollInFlight = true
  // Covers the body too: a stalled check must not block every later one.
  const controller = new AbortController()
  const timer = setTimeout(() => controller.abort(), ANOMALY_POLL_TIMEOUT_MS)
  try {
    const list = await fetchOpenAnomalies(controller.signal)
    if (!list) return
    const next = new Map(list.map((a) => [a.id, JSON.stringify(a)]))
    for (const anomaly of list) {
      const before = knownAnomalies.get(anomaly.id)
      if (before === undefined) emitMessage({ type: 'anomaly.raised', data: anomaly })
      else if (before !== next.get(anomaly.id)) emitMessage({ type: 'anomaly.updated', data: anomaly })
    }
    // An anomaly that left the open list was resolved, acked or expired. Report
    // its real record, as the live event would: a bulk event would make
    // listeners refetch a smaller page over this complete list.
    // Any beyond the per-check cap wait for the next check rather than being lost.
    const newlyGone = [...knownAnomalies.keys()].filter((id) => !next.has(id) && !goneAnomalies.includes(id))
    goneAnomalies = [...goneAnomalies, ...newlyGone].filter((id) => !next.has(id))
    if (goneAnomalies.length > ANOMALY_POLL_MAX_QUEUED) {
      // Too many to report one by one. bulk_acked makes the Anomalies page
      // reload and drops these ids from the shared list; bulk_resolved would
      // also make the Dashboard card swap this complete list for one page.
      emitMessage({ type: 'anomaly.bulk_acked', data: { ids: goneAnomalies } })
      goneAnomalies = []
    }
    // This batch moves to the back, so a lookup that keeps failing is retried
    // after the rest rather than holding them up.
    const batch = goneAnomalies.slice(0, ANOMALY_POLL_MAX_GONE)
    goneAnomalies = [...goneAnomalies.slice(ANOMALY_POLL_MAX_GONE), ...batch]
    for (const id of batch) {
      const { url: oneUrl, options: oneOptions } = buildApiRequest('GET', `/anomalies/${id}`)
      const one = await fetch(oneUrl, { ...oneOptions, signal: controller.signal })
      noteUnauthorized(one)
      if (one.ok) emitMessage({ type: 'anomaly.updated', data: await one.json() })
      // A deleted row has nothing to report; a failure is retried later.
      if (one.ok || one.status === 404) goneAnomalies = goneAnomalies.filter((g) => g !== id)
    }
    knownAnomalies = next
    setOpenList([...list].sort(bySeenNewest))
  } catch {
    // Best-effort: the next check catches up.
  } finally {
    clearTimeout(timer)
    anomalyPollInFlight = false
  }
}

/** Stands in for the mount.* WebSocket events a polling client never gets. */
async function pollMounts() {
  if (mountPollInFlight) return
  mountPollInFlight = true
  const controller = new AbortController()
  const timer = setTimeout(() => controller.abort(), ANOMALY_POLL_TIMEOUT_MS)
  try {
    const { url, options } = buildApiRequest('GET', '/mounts?active=true')
    const res = await fetch(url, { ...options, signal: controller.signal })
    noteUnauthorized(res)
    if (!res.ok) return
    const list = await res.json()
    if (Array.isArray(list)) setActiveMounts(list)
  } catch {
    // Best-effort: the next check catches up.
  } finally {
    clearTimeout(timer)
    mountPollInFlight = false
  }
}

/** Stands in for storage_health and config_changed WS events in poll mode. */
async function pollStorageHealth() {
  if (storageHealthPollInFlight) return
  storageHealthPollInFlight = true
  const controller = new AbortController()
  const timer = setTimeout(() => controller.abort(), ANOMALY_POLL_TIMEOUT_MS)
  try {
    const { url, options } = buildApiRequest('GET', '/storage')
    const res = await fetch(url, { ...options, signal: controller.signal })
    noteUnauthorized(res)
    if (!res.ok) return
    const list = await res.json()
    if (!Array.isArray(list)) return

    const next = Object.create(null)
    for (const d of list) {
      next[String(d.id)] = JSON.stringify([
        d.last_health_check_status || '',
        d.last_health_check_at || '',
        d.last_health_check_error || '',
        d.breaker_state || '',
      ])
    }
    if (knownStorageHealth === null) {
      knownStorageHealth = next
      return
    }

    const removed = Object.keys(knownStorageHealth).some((id) => !(id in next))
    for (const d of list) {
      const key = String(d.id)
      if (knownStorageHealth[key] !== next[key]) {
        emitMessage({
          type: 'storage_health',
          storage_dest_id: d.id,
          status: d.last_health_check_status || '',
          error: d.last_health_check_error || '',
          last_health_check: d.last_health_check_at || '',
        })
      }
    }
    if (removed) {
      emitMessage({ type: 'config_changed', entity: 'storage' })
    }
    knownStorageHealth = next
  } catch {
    // Best-effort: the next check catches up.
  } finally {
    clearTimeout(timer)
    storageHealthPollInFlight = false
  }
}

async function pollRunnerStatus() {
  if (!pollEnabled) return

  pollTicks++
  if (pollTicks % MOUNT_POLL_EVERY === 0) void pollMounts()
  if (pollTicks % ANOMALY_POLL_EVERY === 0) void pollAnomalies()
  if (pollTicks % STORAGE_HEALTH_POLL_EVERY === 0) void pollStorageHealth()

  try {
    const { url, options } = buildApiRequest('GET', '/runner/status')
    const res = await fetch(url, options)
    noteUnauthorized(res)
    if (!res.ok) throw new Error(`HTTP ${res.status}`)

    const snapshot = await res.json()
    reconcileRunnerStatus(previousStatus, snapshot).forEach(emitMessage)

    previousStatus = snapshot
    status = 'polling'
  } catch {
    status = 'disconnected'
  } finally {
    if (pollEnabled) {
      pollTimer = setTimeout(pollRunnerStatus, 2000)
    } else {
      pollTimer = null
    }
  }
}

/**
 * Reconciles local state against /runner/status after the socket opens.
 *
 * Events are missed whenever the socket is down, and the hub also drops the
 * in-flight message when it evicts a client that cannot keep up — which may be
 * the terminal job_run_completed. The progress UI only clears on that event, so
 * without this a finished job renders as running until the user reloads (the
 * issue #256 symptom). Runs on every open, not just reconnects, so a page
 * loaded mid-run also gets a baseline to detect completion against.
 */
async function resyncRunnerStatus(socket) {
  const seqAtRequest = runStateSeq
  const queueAtRequest = queueSeq
  try {
    const { url, options } = buildApiRequest('GET', '/runner/status')
    const res = await fetch(url, options)
    noteUnauthorized(res)
    if (!res.ok) return
    const snapshot = await res.json()
    // Discard the snapshot if this socket was superseded, or if a live run
    // transition arrived while the request was in flight — the stream is
    // authoritative and an older snapshot would roll the UI backwards.
    if (ws !== socket || runStateSeq !== seqAtRequest) return

    // A queue change during the fetch is newer than the snapshot's queue, but
    // only that part is stale: drop the queue message and keep the live queue
    // in the baseline, rather than throwing away a resync the run state needs.
    const staleQueue = queueSeq !== queueAtRequest
    reconcileRunnerStatus(previousStatus, snapshot)
      .filter((m) => !(staleQueue && m.type === 'queue_update'))
      .forEach(emitMessage)
    previousStatus = staleQueue
      ? { ...snapshot, queue: previousStatus?.queue || [] }
      : snapshot
  } catch {
    // Best-effort: a later reconnect (or the user reloading) resyncs.
  }
}

function startPolling() {
  clearTimeout(reconnectTimer)
  pollEnabled = true
  if (pollTimer) return
  previousStatus = null
  knownStorageHealth = null
  status = 'polling'
  void pollRunnerStatus()
}

export function connectWs() {
  if (getLiveMode() === 'poll') {
    startPolling()
    return
  }

  if (ws && ws.readyState <= 1) return

  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:'
  let url = `${proto}//${location.host}/api/v1/ws`

  // A retry keeps 'reconnecting', so the connection banner doesn't flicker
  // off and on with every attempt (#686). Only a first connect is 'connecting'.
  status = reconnectAttempts > 0 ? 'reconnecting' : 'connecting'
  // Capture this socket locally so a stale handler (from a socket that was
  // replaced) can never mutate shared state for the current connection.
  let socket
  try {
    socket = new WebSocket(url)
  } catch {
    // The WebSocket constructor can throw (blocked API / SecurityError). This
    // runs from the reconnect timer too, so swallow it and keep the bounded
    // retry loop alive instead of letting the exception kill reconnection.
    ws = null
    status = 'reconnecting'
    scheduleReconnect()
    return
  }
  ws = socket

  socket.onopen = () => {
    if (ws !== socket) return
    status = 'connected'
    reconnectAttempts = 0
    clearTimeout(reconnectTimer)
    void resyncRunnerStatus(socket)
  }

  socket.onmessage = (e) => {
    // Drop late messages from a superseded socket so a reconnect race can't
    // emit stale events — same guard as onopen/onclose.
    if (ws !== socket) return
    try {
      const msg = JSON.parse(e.data)
      if (msg.type === 'job_run_started' || msg.type === 'job_run_completed') {
        runStateSeq++
      }
      if (msg.type === 'queue_update') {
        queueSeq++
      }
      // Keep the run-state baseline current from live events too, so a
      // reconnect has something to detect a completed run against.
      previousStatus = trackRunState(previousStatus, msg)
      emitMessage(msg)
    } catch {
      // ignore non-JSON messages
    }
  }

  socket.onclose = () => {
    if (ws !== socket) return
    // Every onclose schedules an automatic retry (disconnectWs detaches this
    // handler for manual/terminal closes), so 'reconnecting' is the honest
    // status — 'disconnected' is reserved for the idle/torn-down state.
    status = 'reconnecting'
    ws = null
    scheduleReconnect()
  }

  socket.onerror = () => {
    socket.close()
  }
}

export function disconnectWs() {
  clearTimeout(reconnectTimer)
  clearTimeout(pollTimer)
  pollTimer = null
  pollEnabled = false
  previousStatus = null
  knownStorageHealth = null
  reconnectAttempts = 0
  if (ws) {
    ws.onclose = null
    ws.close()
    ws = null
  }
  status = 'disconnected'
}
