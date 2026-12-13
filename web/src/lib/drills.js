// Restore Drill presentation helpers (#793). Status is always shown as words
// with an icon, never colour alone.
import { formatDate, relTime } from './utils.js'
import { ICONS } from './icons.js'

const STATUS = Object.freeze({
  passed: { label: 'Passed', tone: 'text-success', icon: ICONS.check },
  partial: { label: 'Partly passed', tone: 'text-warning', icon: ICONS.warning },
  failed: { label: 'Failed', tone: 'text-danger', icon: ICONS.error },
  skipped: { label: 'Skipped', tone: 'text-text-muted', icon: ICONS.minus },
  skipped_image_missing: { label: 'Skipped', tone: 'text-text-muted', icon: ICONS.minus },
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
 * latest passed drill, or '' when no drill has passed.
 */
export function provenText(lastPassed) {
  if (!lastPassed) return ''
  const asOf = lastPassed.restore_point_created_at ? formatDate(lastPassed.restore_point_created_at) : 'a removed Restore Point'
  return `Proven restorable as of ${asOf} (drilled ${relTime(lastPassed.drilled_at)})`
}

/**
 * The Restore Points list badge for a finished drill: "Drill Failed" when any
 * item failed, "Drilled" when at least one passed and none failed, else none.
 */
export function pointDrillBadge(run) {
  if (!run || run.status === 'running') return null
  if (run.items_failed > 0) return { label: 'Drill Failed', tone: 'bg-danger/15 text-danger', icon: ICONS.error }
  if (run.items_passed > 0) return { label: 'Drilled', tone: 'bg-success/15 text-success', icon: ICONS.check }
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
