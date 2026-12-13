// Restore Drill state for the Restore Points list (#793): which Jobs have
// Database Dumps to drill, each point's newest drill, and the drill running
// now. It refreshes on the daemon's restore_drill_* events; it never polls.
import { SvelteMap } from 'svelte/reactivity'
import { api, isReplicaMode } from './api.js'
import { DRILL_RUNNING, DRILLS_DISABLED, latestDrillByPoint, pointDrillBadge } from './drills.js'

export class DrillTracker {
  /** Job ID → SvelteMap(Restore Point ID → newest finished drill). */
  byJob = new SvelteMap()
  /** The drill running on this server, or null. */
  running = $state(null)
  /** False while the Restore Drills switch is off (#855): no drill starts. */
  enabled = $state(true)
  /** Restore Point ID whose start request is in flight. */
  startingId = $state(null)
  error = $state('')
  #loadedKey = null

  /**
   * Loads drill history for the Jobs that have Database Dumps. The same set
   * of Jobs is loaded once; drill events keep it current afterwards.
   */
  async load(jobIds) {
    const ids = jobIds.filter((id, i) => jobIds.indexOf(id) === i).sort((a, b) => a - b)
    const key = ids.join(',')
    if (key === this.#loadedKey) return
    this.#loadedKey = key
    let card
    try {
      card = await api.getRecoveryDrills()
    } catch {
      this.#loadedKey = null // drills stay hidden; the list itself still works
      return
    }
    this.running = card?.active || null
    this.enabled = card?.enabled !== false
    const drillable = (card?.items || []).map(it => it.job_id)
    this.byJob.clear()
    await Promise.all(ids.filter(id => drillable.includes(id)).map(async (id) => {
      try {
        const res = await api.listJobDrills(id)
        this.byJob.set(id, new SvelteMap(latestDrillByPoint(res?.drills)))
      } catch {
        this.byJob.set(id, new SvelteMap())
      }
    }))
  }

  /** True when the point's Job has Database Dumps and drills may start. */
  canDrill(rp) {
    return !isReplicaMode() && this.enabled && this.byJob.has(jobOf(rp))
  }

  badgeFor(rp) {
    return pointDrillBadge(this.byJob.get(jobOf(rp))?.get(rp.id))
  }

  isRunning(rp) {
    return this.running?.restore_point_id === rp.id
  }

  async start(rp) {
    if (this.startingId != null) return
    this.startingId = rp.id
    this.error = ''
    try {
      this.running = await api.startRestorePointDrill(jobOf(rp), rp.id)
    } catch (e) {
      if (e?.code === DRILLS_DISABLED) this.enabled = false
      if (e?.code === DRILL_RUNNING) this.error = 'Another Restore Drill is running. Try again when it finishes.'
      else if (e?.status === 422) this.error = `Nothing to drill: ${e.message}.`
      else this.error = `Could not start the Restore Drill: ${e?.message || 'request failed'}`
    } finally {
      this.startingId = null
    }
  }

  /** Applies a WebSocket event; returns true when it was a drill event. */
  handle(msg) {
    if (msg?.type === 'restore_drill_started') {
      this.running = { id: msg.drill_run_id, job_id: msg.job_id, restore_point_id: msg.restore_point_id }
      return true
    }
    if (msg?.type === 'restore_drill_completed') {
      this.running = null
      if (msg.restore_point_id != null && this.byJob.has(msg.job_id)) {
        this.byJob.get(msg.job_id).set(msg.restore_point_id, { status: msg.status, items_passed: msg.items_passed, items_failed: msg.items_failed })
      }
      return true
    }
    return false
  }
}

function jobOf(rp) {
  return rp.job_id ?? rp.jobId
}
