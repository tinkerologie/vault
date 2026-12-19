/**
 * Plain-language explanations of an Anomaly (#921): why it got its severity,
 * what its detector and metric codes mean, and its details as labelled fields.
 * The thresholds come from the Anomaly's own details (k, rule), never from a
 * hard-coded sensitivity, so a job with a sensitivity override reads right.
 */
import { formatBytes, formatDuration } from './utils.js'

const DETECTOR_LABELS = {
  size_drift: 'Backup size',
  duration_drift: 'Backup duration',
  db_dump_size_drop: 'Database Dump size',
  capacity_trajectory: 'Destination free space',
  restore_drill_failed: 'Restore Drill',
  reliability: 'Backup reliability',
}

const METRIC_LABELS = {
  total_bytes: 'Size',
  total_bytes_low: 'Size',
  duration_seconds: 'Duration',
  db_dump_bytes: 'Database Dump size',
  free_bytes_eta_days: 'Days until full',
  free_bytes_low: 'Free space',
  failure_streak: 'Failed runs in a row',
  verify_outcome: 'Verification result',
  restore_drill: 'Failed Database Dumps',
}

const BYTE_METRICS = new Set(['total_bytes', 'total_bytes_low', 'free_bytes', 'free_bytes_low', 'db_dump_bytes'])
const DURATION_METRICS = new Set(['duration_seconds'])
const DAY_METRICS = new Set(['free_bytes_eta_days'])

// The growth rule's multiplier (sizeGrowthMultiplier/durationGrowthMultiplier
// in internal/anomaly). It is the same at every sensitivity.
const GROWTH_MULTIPLIER = 5

const SEVERITY_WORD = { critical: 'Critical', warning: 'Warning', info: 'Info' }
const SEVERITY_RANK = { info: 1, warning: 2, critical: 3 }

/** A plain label for a detector code; unknown codes are shown as they are. */
export function detectorLabel(code) {
  return DETECTOR_LABELS[code] ?? code
}

/** A plain label for a metric code; unknown codes are shown as they are. */
export function metricLabel(code) {
  return METRIC_LABELS[code] ?? code
}

/** The Anomaly's details as an object, or {} when absent or not JSON. */
export function parseDetails(anomaly) {
  if (!anomaly?.details) return {}
  try {
    const d = JSON.parse(anomaly.details)
    return d && typeof d === 'object' ? d : {}
  } catch {
    return {}
  }
}

const num = (v) => typeof v === 'number' && Number.isFinite(v)
const trim = (n, dp) => String(parseFloat(Number(n).toFixed(dp)))
const times = (n) => `${trim(n, 1)}×`
// A variation score is cut, not rounded, to 2 places so it never reads as
// reaching a threshold it missed (6.97 must not show as "7×" next to
// "Critical starts at 7×").
const cut = (z) => Math.floor(Math.abs(z) * 100 + 1e-9) / 100
const score = (z) => `${String(cut(z))}×`

/**
 * The severity the rule gave the latest run: recorded by the detector
 * (rule_severity), else derived from z_score for rows from before it was
 * recorded. z_score is stored rounded, so derivation can be wrong at a
 * threshold (3.501 is stored as 3.5); the recorded value never is (#924).
 */
function ruleSeverity(d) {
  if (SEVERITY_RANK[d.rule_severity]) return d.rule_severity
  return num(d.z_score) && num(d.k) ? zSeverity(d.z_score, d.k) : ''
}

/**
 * A Warning's z-score shown beside its thresholds. Its stored, rounded value
 * can sit on a threshold it didn't reach or cross; say which side it is on
 * instead. `fmt` formats a threshold.
 */
function warningScore(z, k, fmt, shown) {
  if (cut(z) <= k) return `just over ${fmt(k)}`
  if (cut(z) >= 2 * k) return `just under ${fmt(2 * k)}`
  return shown
}

// A Warning the variation score itself set. Only then does a score the
// server rounded onto a threshold read as just over or under it; a growth
// Warning keeps its real, lower score.
function scoredWarning(d) {
  return d.rule === 'mad_z' && ruleSeverity(d) === 'warning' && num(d.k)
}

// The latest run's score as said beside the thresholds.
function latestScore(d) {
  return scoredWarning(d) ? warningScore(d.z_score, d.k, times, score(d.z_score)) : score(d.z_score)
}

/** The severity a z-score earns against k on its own. */
function zSeverity(z, k) {
  if (Math.abs(z) >= 2 * k) return 'critical'
  if (Math.abs(z) > k) return 'warning'
  return ''
}

/** "(Critical starts at 7×)" or "(Warning starts above 3.5×, Critical at 7×)". */
function thresholds(severity, k) {
  return severity === 'critical'
    ? `(Critical starts at ${times(2 * k)})`
    : `(Warning starts above ${times(k)}, Critical at ${times(2 * k)})`
}

/**
 * One sentence that says why the Anomaly has its severity, naming the rule
 * and its threshold. Empty for detectors whose summary already says why.
 */
export function anomalyReason(anomaly) {
  if (!anomaly) return ''
  const { detector, severity } = anomaly
  const d = parseDetails(anomaly)
  const sev = SEVERITY_WORD[severity] ?? severity

  if (detector === 'db_dump_size_drop') {
    if (d.rule === 'rolling_median') return `${sev}: the Database Dump shrank below half its usual size, so it may be empty or truncated.`
    if (d.rule === 'cold_start_collapse') return `${sev}: the Database Dump fell from real data to almost nothing, so it may be empty or truncated.`
    return ''
  }
  if (detector !== 'size_drift' && detector !== 'duration_drift') return ''

  const what = detector === 'size_drift' ? 'size' : 'duration'
  const k = d.k
  switch (d.rule) {
    case 'shrink':
      return `${sev}: the backup shrank below half its usual size, which can mean missing data.`
    case 'stall':
      return `${sev}: the run was cancelled well past its usual duration, so it likely stalled or timed out.`
    case 'growth_multiplier':
      if (SEVERITY_RANK[severity] > SEVERITY_RANK.warning) return heldReason(sev, severity, d)
      return `${sev}: more than ${GROWTH_MULTIPLIER}× the usual ${what} (this run ${what === 'size' ? 'was' : 'took'} ${times(d.growth_factor)}).`
    case 'mad_z': {
      if (!num(d.z_score) || !num(k)) break
      if (SEVERITY_RANK[severity] > (SEVERITY_RANK[ruleSeverity(d)] ?? 0)) return heldReason(sev, severity, d)
      return `${sev}: ${latestScore(d)} the usual variation for this job ${thresholds(severity, k)}.`
    }
  }
  return what === 'size' && anomaly.metric === 'total_bytes_low'
    ? "Below this job's usual range."
    : "Above this job's usual range."
}

/** The reason for a severity an earlier run set and the Anomaly kept. */
function heldReason(sev, severity, d) {
  const latest = num(d.z_score) && d.z_score !== 0 ? score(d.z_score) : ''
  if (d.peak_rule === 'mad_z' && num(d.peak_z) && num(d.peak_k)) {
    const tail = latest ? ` Latest run: ${latest}.` : ''
    return `${sev}: an earlier run reached ${score(d.peak_z)} the usual variation for this job ${thresholds(severity, d.peak_k)}.${tail}`
  }
  if (latest && num(d.k)) {
    return `${sev}: set by an earlier run. Latest run: ${latestScore(d)} the usual variation for this job ${thresholds(severity, d.k)}.`
  }
  return `${sev}: set by an earlier run.`
}

/** An observed or expected value in the metric's own units. */
export function formatMetricValue(metric, value) {
  if (value == null) return '–'
  if (BYTE_METRICS.has(metric)) return formatBytes(value)
  if (DURATION_METRICS.has(metric)) return formatDuration(value)
  if (DAY_METRICS.has(metric)) return `${trim(value, 1)} days`
  return trim(value, 2)
}

/** "+11%" for a modest change, "10.2×" for a large one. */
function formatChange(factor) {
  if (factor >= 2) return times(factor)
  const pct = Math.round((factor - 1) * 100)
  return pct < 0 ? `−${-pct}%` : `+${pct}%`
}

/**
 * The expanded panel's fields as { label, value } pairs, in reading order.
 * Fields the Anomaly doesn't carry are left out.
 */
export function anomalyFacts(anomaly) {
  const d = parseDetails(anomaly)
  const facts = [
    { label: 'Measured', value: metricLabel(anomaly.metric) },
    { label: 'Observed', value: formatMetricValue(anomaly.metric, anomaly.observed) },
  ]
  if (anomaly.expected != null) {
    const label = num(d.window_size) ? `Usual (median of the last ${d.window_size} runs)` : 'Usual'
    facts.push({ label, value: formatMetricValue(anomaly.metric, anomaly.expected) })
  }
  if (num(d.growth_factor)) facts.push({ label: 'Change', value: formatChange(d.growth_factor) })
  if (num(d.z_score) && d.z_score !== 0) {
    const band = num(d.k) ? ` (Warning above ${trim(d.k, 2)}, Critical at ${trim(2 * d.k, 2)})` : ''
    const value = scoredWarning(d)
      ? warningScore(d.z_score, d.k, (n) => trim(n, 2), String(cut(d.z_score)))
      : trim(d.z_score, 2)
    facts.push({ label: 'Variation score', value: `${value}${band}` })
  }
  if (num(d.peak_z)) facts.push({ label: 'Highest variation score', value: `${trim(d.peak_z, 2)} (an earlier run)` })
  if (num(d.window_size)) facts.push({ label: 'Runs compared', value: String(d.window_size) })
  return facts
}
