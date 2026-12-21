// Restore Drill presentation helpers (#793). Status is always shown as words
// with an icon, never colour alone.
import { formatDate, relTime } from './utils.js'
import { ICONS } from './icons.js'

const STATUS = Object.freeze({
  passed: { label: 'Passed', tone: 'text-success', icon: ICONS.check },
  partial: { label: 'Partly passed', tone: 'text-warning', icon: ICONS.warning },
  failed: { label: 'Failed', tone: 'text-danger', icon: ICONS.error },
  incomplete: { label: 'Incomplete', tone: 'text-warning', icon: ICONS.warning },
  skipped: { label: 'Skipped', tone: 'text-text-muted', icon: ICONS.minus },
  // The recorded image is gone from this server (#794): a warning the
  // operator can act on, never a failed backup.
  skipped_image_missing: { label: 'Skipped: image missing', tone: 'text-warning', icon: ICONS.warning },
  cancelled: { label: 'Cancelled', tone: 'text-text-muted', icon: ICONS.close },
  running: { label: 'Running', tone: 'text-info', icon: ICONS.clock },
})

const NEVER = Object.freeze({ label: 'Not drilled yet', tone: 'text-text-muted', icon: ICONS.info })

/** Label, text colour class and icon path for a drill or item status. */
export function drillStatus(status) {
  return STATUS[status] || NEVER
}

/**
 * "Proven restorable as of <Restore Point time> (drilled <ago>)" for an item's
 * latest fully passed drill, or '' when no drill has passed. When the latest
 * drill did not pass, the proof is older and says so: it is shown after the
 * latest status, never as the item's current state.
 */
export function provenText(lastPassed, latest) {
  if (!lastPassed) return ''
  const asOf = lastPassed.restore_point_created_at ? formatDate(lastPassed.restore_point_created_at) : 'a removed Restore Point'
  const proof = `as of ${asOf} (drilled ${relTime(lastPassed.drilled_at)})`
  if (latest && latest.status !== 'passed') {
    return `Last proven restorable ${proof}, an older drill: the latest drill did not pass`
  }
  return `Proven restorable ${proof}`
}

/**
 * The Restore Points list badge for a finished drill: "Drilled" only when the
 * whole drill passed, "Drill Failed" when any item failed, "Partly drilled"
 * when some items passed and the rest were skipped or incomplete, else none.
 */
export function pointDrillBadge(run) {
  if (!run || run.status === 'running') return null
  if (run.status === 'passed') return { label: 'Drilled', tone: 'bg-success/15 text-success', icon: ICONS.check }
  if (run.items_failed > 0) return { label: 'Drill Failed', tone: 'bg-danger/15 text-danger', icon: ICONS.error }
  if (run.items_passed > 0) return { label: 'Partly drilled', tone: 'bg-warning/15 text-warning', icon: ICONS.warning }
  return null
}

/** Newest finished drill per Restore Point from a newest-first history. */
export function latestDrillByPoint(runs) {
  const out = new Map()
  for (const run of runs || []) {
    if (run?.restore_point_id == null || run.status === 'running') continue
    if (!out.has(run.restore_point_id)) out.set(run.restore_point_id, run)
  }
  return out
}

/**
 * Notes about a Docker drill's container (#794): the image it ran, or the
 * drill target it ran in (#856), and whether it replaced that target's data,
 * a local tag standing in for the recorded image, and an out-of-memory kill.
 * Each note has `text` and `warn` (shown with a warning tone).
 */
export function containerNotes(outcome) {
  const out = []
  if (!outcome) return out
  if (outcome.designated_container) {
    const target = `Drill target ${outcome.designated_container}${outcome.image_ref ? ` (${outcome.image_ref})` : ''}`
    out.push({ text: `${target}: ${outcome.target_changed ? 'the drill replaced its data' : 'its data was not changed'}`, warn: false })
  } else if (outcome.image_ref) {
    out.push({ text: outcome.custom_image ? `Drill image chosen for this item: ${outcome.image_ref}` : `Image: ${outcome.image_ref}`, warn: false })
  }
  if (outcome.used_tag_fallback) {
    out.push({ text: 'The image the backup recorded is no longer on this server, so the local image with the same tag was used. It may be a newer version.', warn: true })
  }
  if (outcome.oom_killed) {
    out.push({ text: 'The drill container ran out of memory. Raise the memory limit in Drill settings on the Disaster Recovery page if this database needs more.', warn: true })
  }
  return out
}

// Error codes of a refused drill start (#855): one drill at a time, and the
// Restore Drills switch turned off.
export const DRILL_RUNNING = 'restore_drill_running'
export const DRILLS_DISABLED = 'restore_drills_disabled'
