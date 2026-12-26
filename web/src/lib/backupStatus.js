// The Dashboard's one backup verdict (#527), and the health-tile wording that
// has to agree with it. Pure, so every state is testable without rendering.
//
// The server's health score only weighs items already in a job and recent run
// outcomes, so it can read 100 while discovered items are in no job at all.
// That is why the verdict never comes from the score alone, and why the tile is
// labelled "Job health" and names items in no job as unscored (#694). Below
// HEALTHY_SCORE neither the banner nor the health tile may call backups healthy.

import { plural } from './utils.js'

const HEALTHY_SCORE = 80

// Where vault.key is downloaded: the Settings Security tab (#712, #714).
export const SERVER_KEY_HREF = '/settings/security'

/**
 * Counts the runs that need a look. A failed restore is a failure, but a skipped,
 * cancelled or partial restore says nothing about whether backups are running.
 */
export function countRunOutcomes(runs) {
  const counts = { failed: 0, warnings: 0, skipped: 0, cancelled: 0 }
  for (const run of runs || []) {
    if (run.acknowledged_at) continue
    if (run.status === 'failed' || run.status === 'error') counts.failed++
    else if ((run.run_type || 'backup') !== 'backup') continue
    else if (run.status === 'partial') counts.warnings++
    else if (run.status === 'skipped') counts.skipped++
    else if (run.status === 'cancelled') counts.cancelled++
  }
  return counts
}

/**
 * Unacknowledged failed backups. A failed restore is left out: the 3-2-1 card
 * says backups are failing, and the server's counters count backups only.
 */
export function backupFailures(runs, summary) {
  const sample = (runs || []).filter(
    (run) => !run.acknowledged_at && (run.run_type || 'backup') === 'backup' && (run.status === 'failed' || run.status === 'error'),
  ).length
  return Math.max(sample, summary?.outstanding_failed ?? summary?.recent_failed ?? 0)
}

/**
 * The run counts the verdict uses. The sample is only the newest runs, so
 * the server's counters, which cover every job, decide; the sample can only add.
 */
export function mergeRunCounts(sample, summary) {
  return {
    failures: Math.max(sample.failed, summary?.outstanding_failed ?? summary?.recent_failed ?? 0),
    warnings: Math.max(sample.warnings, summary?.outstanding_partial ?? summary?.recent_partial ?? 0),
    skipped: Math.max(sample.skipped, summary?.outstanding_skipped ?? summary?.recent_skipped ?? 0),
    cancelled: Math.max(sample.cancelled, summary?.outstanding_cancelled ?? summary?.recent_cancelled ?? 0),
  }
}

/**
 * Names of destinations whose health check failed or whose breaker is open.
 * An on-demand destination (#961) may be powered off between backups, so a
 * failed check alone does not count for it; an open breaker still does.
 */
export function unhealthyStorage(storage) {
  return (storage || [])
    .filter((dest) => (dest.last_health_check_status === 'failed' && !dest.health_check_on_demand) || dest.breaker_state === 'open')
    .map((dest) => dest.name)
}

/**
 * True when the item list can't be trusted: a discovery request failed, or
 * returned "unavailable" for a type that jobs back up (Docker is down, say). An
 * unavailable type no job uses is normal, such as a server without VMs.
 */
export function isDiscoveryIncomplete(sources, summary) {
  const keys = [...(summary?.protected_keys || []), ...(summary?.pending_keys || [])]
  return Object.entries(sources).some(([type, source]) =>
    source?.failed || (source?.available === false && keys.some((key) => key.startsWith(`${type}:`))))
}

// Whether the server has any record of a backup having run.
function hasBackupHistory(summary) {
  return Boolean(ranInWindow(summary) || summary.last_success_at || summary.protected_items)
}

// Whether the score has any runs behind it. With run history purged it reflects
// nothing that happened, however low it reads.
function ranInWindow(summary) {
  return Boolean(summary.recent_failed || summary.recent_success || summary.recent_skipped || summary.recent_cancelled)
}

// A score that says something is wrong. Items not yet backed up score low too,
// and those are reported as waiting, not as a low score.
function hasScoredRuns(summary) {
  return Boolean(summary.recent_success ||
    (summary.outstanding_failed ?? summary.recent_failed) ||
    (summary.outstanding_skipped ?? summary.recent_skipped) ||
    (summary.outstanding_cancelled ?? summary.recent_cancelled))
}

function isLowScore(summary) {
  return Boolean(summary?.protected_items) && hasScoredRuns(summary) && (summary.health_score ?? 0) < HEALTHY_SCORE
}

function storageSummary(names) {
  return names.length === 1 ? `Storage "${names[0]}" is unhealthy` : `${names.length} storage destinations are unhealthy`
}

function staleSummary(jobs) {
  if (jobs.length !== 1) return `${jobs.length} jobs have no recent backup`
  const { name, enabled, last_success_at: last } = jobs[0]
  const label = `${enabled ? 'Job' : 'Disabled job'} "${name}"`
  if (!last) return `${label} has never backed up`
  return `${label} last backed up ${String(last).slice(0, 10)}`
}

// notes: what the banner still says beside its issue rows, since the rows
// replace the detail sentence (#920).
function verdict(state, tone, title, detail, issues = [], notes = []) {
  return { state, tone, title, detail, issues, notes, announcement: detail ? `${title}. ${detail}` : title }
}

function setupVerdict({ hasStorage, replica }) {
  if (replica) {
    return verdict('setup', 'info', 'No backup data on this replica yet', 'Backups appear here after replication syncs them.', [
      { key: 'replication', action: 'Open Replication', href: '/replication' },
    ])
  }
  if (!hasStorage) {
    return verdict('setup', 'info', 'Set up your first backup', 'Add a storage destination, then create a backup job.', [
      { key: 'storage', action: 'Add storage', href: '/storage' },
    ])
  }
  return verdict('setup', 'info', 'Create your first backup job', 'Your storage is ready. Choose what to back up and when.', [
    { key: 'jobs', action: 'Create a job', href: '/jobs' },
  ])
}

// Danger first, so the most urgent problem leads the banner (#920). The sort is
// stable, so issues of one severity keep their order. The announced sentence
// keeps the original order.
function bySeverity(issues) {
  return [...issues].sort((a, b) => Number(b.severity === 'danger') - Number(a.severity === 'danger'))
}

function attentionIssues({ failures, warnings, skipped, cancelled, unhealthy, stale, unprotected, outOfDate, total, summary, replica, criticalAnomalies }) {
  const issues = []
  if (failures > 0) {
    issues.push({ key: 'failures', severity: 'danger', summary: plural(failures, 'recent failure'), action: 'Review failures', href: '/history?status=failed&review=outstanding' })
  }
  if (skipped > 0) {
    issues.push({ key: 'skipped', severity: 'warning', summary: `${plural(skipped, 'run')} skipped`, action: 'Review skipped runs', href: '/history?status=skipped&review=outstanding' })
  }
  if (cancelled > 0) {
    issues.push({ key: 'cancelled', severity: 'warning', summary: `${plural(cancelled, 'run')} cancelled`, action: 'Review cancelled runs', href: '/history?status=cancelled&review=outstanding' })
  }
  if (warnings > 0) {
    issues.push({ key: 'warnings', severity: 'warning', summary: `${plural(warnings, 'run')} finished with warnings`, action: 'Review warnings', href: '/history?status=partial&review=outstanding' })
  }
  if (unhealthy.length > 0) {
    issues.push({ key: 'storage', severity: 'danger', summary: storageSummary(unhealthy), action: 'Check storage', href: '/storage' })
  }
  if (stale.length > 0) {
    // A replica has no Jobs page, but its History shows the same dates.
    issues.push({ key: 'stale', severity: 'warning', summary: staleSummary(stale), action: 'Review jobs', href: replica ? '/history' : '/jobs' })
  }
  // Without the summary nothing is known to be protected, so every item would
  // look unprotected. That is unknown, not a problem to report. A replica doesn't
  // discover items (api.js) and has no Jobs page to add them on.
  if (summary && !replica && unprotected > 0) {
    issues.push({ key: 'unprotected', severity: 'warning', summary: `${unprotected} of ${plural(total, 'item')} unprotected`, action: 'Add to a backup job', href: '/jobs' })
  }
  // A Restore Point exists but is older than its schedule allows (#708). A
  // replica has no Disaster Recovery page; its History shows the same dates.
  if (summary && outOfDate > 0) {
    issues.push({ key: 'outOfDate', severity: 'warning', summary: `${outOfDate} of ${plural(total, 'item')} out of date`, action: 'Review out-of-date items', href: replica ? '/history' : '/recovery' })
  }
  // vault.key would be lost with the server it protects (#714).
  if (summary?.server_key_at_risk && !replica) {
    issues.push({ key: 'serverKey', severity: 'warning', summary: 'vault.key is the only key to your deduplicated backups', action: 'Save vault.key', href: SERVER_KEY_HREF })
  }
  // An open critical anomaly stays on the Dashboard until it is handled (#889).
  // Warnings and info stay on the Anomalies page, so the banner stays calm.
  if (criticalAnomalies > 0) {
    issues.push({ key: 'anomalies', severity: 'danger', summary: `${plural(criticalAnomalies, 'critical anomaly', 'critical anomalies')} open`, action: 'Review anomalies', href: '/anomalies?severity=critical' })
  }
  if (isLowScore(summary)) {
    issues.push({ key: 'score', severity: 'warning', summary: `Health score ${summary.health_score ?? 0} of 100`, action: 'View history', href: '/history' })
  }
  return issues
}

/**
 * @param {object} input
 * @param {boolean} [input.loading] First load hasn't finished.
 * @param {boolean} [input.error] The dashboard's data failed to load.
 * @param {boolean} [input.replica] Read-only replica: Jobs, Restore and Recovery are hidden.
 * @param {boolean} [input.hasStorage]
 * @param {boolean} [input.hasJobs]
 * @param {number} [input.failures] Recent failed runs.
 * @param {number} [input.warnings] Recent runs that finished with warnings.
 * @param {number} [input.skipped] Recent runs skipped, such as by an open breaker.
 * @param {number} [input.cancelled] Recent runs cancelled.
 * @param {string[]} [input.unhealthy] Names of unhealthy storage destinations.
 * @param {number} [input.unprotected] Items in no job and no restore point.
 * @param {number} [input.outOfDate] Items whose newest restore point is older than their schedule allows.
 * @param {number} [input.pending] Items in a job, waiting for their first backup.
 * @param {number} [input.protectedCount] Items in a restore point.
 * @param {number} [input.total] Items tracked on this server.
 * @param {object|null} [input.summary] GET /health/summary, or null if it failed.
 * @param {boolean} [input.incomplete] Another source the verdict relies on failed.
 * @param {number} [input.criticalAnomalies] Open critical anomalies (0 when detection is off).
 */
export function deriveBackupStatus({
  loading = false, error = false, replica = false, hasStorage = false, hasJobs = false, failures = 0, warnings = 0,
  skipped = 0, cancelled = 0, unhealthy = [], unprotected = 0, outOfDate = 0, pending = 0, protectedCount = 0, total = 0, summary = null, incomplete = false,
  criticalAnomalies = 0,
}) {
  if (loading) return verdict('loading', 'neutral', 'Checking backup status…', '')
  if (error) {
    return verdict('error', 'danger', "Couldn't load backup status", "Vault can't confirm your backups right now.", [
      { key: 'logs', action: 'Open Logs', href: '/logs' },
    ])
  }
  if (!hasStorage || !hasJobs) return setupVerdict({ hasStorage, replica })

  const waiting = pending > 0 ? plural(pending, 'item') + ' waiting for first backup' : ''
  const unknown = !summary || incomplete
  const stale = summary?.stale_jobs || []
  const issues = attentionIssues({ failures, warnings, skipped, cancelled, unhealthy, stale, unprotected, outOfDate, total, summary, replica, criticalAnomalies })
  if (issues.length > 0) {
    const parts = issues.map((issue) => issue.summary)
    const notes = []
    if (waiting) notes.push(waiting)
    if (unknown) notes.push('Some status data is unavailable')
    if (waiting) parts.push(waiting)
    if (unknown) parts.push('some status data is unavailable')
    return verdict('attention', failures > 0 || unhealthy.length > 0 ? 'danger' : 'warning', 'Needs attention', parts.join(' · '), bySeverity(issues), notes)
  }

  if (unknown) {
    return verdict('unknown', 'neutral', 'Backup health unavailable', "Some status data couldn't be loaded, so Vault can't confirm your backups.", [
      { key: 'history', action: 'View history', href: '/history' },
    ])
  }

  const anyProtected = Math.max(protectedCount, summary.protected_items || 0) > 0
  if (!anyProtected && (total > 0 || !hasBackupHistory(summary))) {
    const title = hasBackupHistory(summary) ? 'No items backed up yet' : 'No backups completed yet'
    const detail = waiting || 'Your first backup will run on schedule, or you can run it now.'
    const actions = replica ? [] : [{ key: 'waiting', action: 'View jobs', href: '/jobs' }]
    return verdict('waiting', 'info', title, detail, actions)
  }

  let detail = 'Recent backups completed.'
  if (waiting) detail = waiting
  else if (total > 0 && protectedCount === total) detail = total === 1 ? 'The 1 tracked item is protected.' : `All ${total} items protected.`
  return verdict('healthy', 'success', 'Backups healthy', detail)
}

/**
 * What identifies a change worth announcing: the state and which kinds of problem
 * exist. Count changes during a run stay silent. Null while nothing is known.
 */
export function announcementKey(status) {
  if (status.state === 'loading') return null
  return [status.state, ...status.issues.map((issue) => issue.key)].join('|')
}

// Problems the tile can't soften to "Backups OK".
function healthProblems({ skipped = 0, cancelled = 0, unhealthy = 0, criticalAnomalies = 0 }, summary) {
  const parts = []
  if (criticalAnomalies > 0) parts.push(plural(criticalAnomalies, 'critical anomaly', 'critical anomalies'))
  if (skipped > 0) parts.push(`${skipped} skipped`)
  if (cancelled > 0) parts.push(`${cancelled} cancelled`)
  if (unhealthy > 0) parts.push('storage unhealthy')
  const stale = summary?.stale_jobs?.length ?? 0
  if (stale > 0) parts.push(`${stale} overdue`)
  return parts
}

function healthQualifiers({ unprotected = 0, outOfDate = 0, pending = 0, warnings = 0, incomplete = false }) {
  const parts = []
  // The score only weighs items in a job, so say these aren't in it (#694).
  if (unprotected > 0) parts.push(`${plural(unprotected, 'item')} in no job`)
  if (outOfDate > 0) parts.push(`${outOfDate} out of date`)
  if (warnings > 0) parts.push(`${warnings} with warnings`)
  if (pending > 0) parts.push(`${pending} pending`)
  if (incomplete) parts.push('some data unavailable')
  return parts
}

// Restore points exist but no runs are on record, so the score means nothing.
function isScoreUnassessed(summary) {
  return Boolean(summary.protected_items) && !hasScoredRuns(summary)
}

/**
 * The Job health tile's sentence. Plain "healthy" only when nothing qualifies it,
 * and it uses the banner's words for anything the banner flags (#527). With a
 * good score it says "Jobs OK", since the score covers job items only (#694).
 */
export function healthText(summary, counts = {}) {
  if (!summary) return 'Health unavailable'
  const failures = counts.failures ?? summary.outstanding_failed ?? summary.recent_failed ?? 0
  if (failures > 0) return plural(failures, 'recent failure')
  const problems = healthProblems(counts, summary)
  const qualifiers = healthQualifiers(counts)
  if (problems.length > 0) return ['Needs attention', ...problems, ...qualifiers].join(' · ')
  // A fresh install scores 0 because nothing has completed yet, not because
  // anything went wrong, so "needs attention" there would be a false alarm.
  if (!hasBackupHistory(summary)) return 'No backups completed yet'
  if (isScoreUnassessed(summary)) {
    return ['Jobs OK', ranInWindow(summary) ? 'no scored runs' : 'no recent runs', ...qualifiers].join(' · ')
  }
  if (summary.protected_items === 0 && ranInWindow(summary)) return ['No items backed up yet', ...qualifiers].join(' · ')
  if ((summary.health_score ?? 0) < HEALTHY_SCORE) return ['Needs attention', ...qualifiers].join(' · ')
  return qualifiers.length ? ['Jobs OK', ...qualifiers].join(' · ') : 'All backups healthy'
}

/** Colour category for the gauge. A high score with open problems isn't green. */
export function healthTone(summary, counts = {}) {
  if (!summary) return 'unknown'
  if (isScoreUnassessed(summary)) return 'warning'
  const score = summary.health_score ?? 0
  if (score < 50) return 'danger'
  if ((counts.failures ?? summary.outstanding_failed ?? summary.recent_failed ?? 0) > 0) return 'warning'
  if (score < HEALTHY_SCORE || healthQualifiers(counts).length > 0 || healthProblems(counts, summary).length > 0) return 'warning'
  return 'success'
}

/**
 * Where the Needs attention tile leads (#693): the failed runs when there are
 * any, Disaster Recovery when the count comes from items, Anomalies when only
 * critical anomalies count (#889), History otherwise.
 */
export function attentionHref({ failures = 0, unprotected = 0, outOfDate = 0, criticalAnomalies = 0, otherProblems = criticalAnomalies, replica = false }) {
  if (failures > 0) return '/history?status=failed&review=outstanding'
  if (!replica && (unprotected > 0 || outOfDate > 0)) return '/recovery'
  // Only Anomalies can resolve or dismiss them, so lead there when they are
  // all that needs attention (#889).
  if (criticalAnomalies > 0 && otherProblems === criticalAnomalies) return '/anomalies?severity=critical'
  return '/history'
}

/** The Needs attention tile's caption. Claims full protection only when it's true. */
export function attentionCaption({ failures = 0, unprotected = 0, outOfDate = 0, other = 0, fullyProtected = false, known = true }) {
  const others = (outOfDate > 0 ? ` · ${outOfDate} out of date` : '') + (other > 0 ? ` · ${plural(other, 'other issue')}` : '')
  if (failures > 0 || unprotected > 0) return `${plural(failures, 'recent failure')} · ${unprotected} unprotected${others}`
  if (others) return `No failures${others}`
  if (!known) return 'No failures · protection unknown'
  return fullyProtected ? 'No failures · all items protected' : 'No failures'
}
