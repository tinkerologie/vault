// Figures for the Dashboard's trend and calendar tiles (#1027).

const DAY_MS = 86400000

// A half with fewer backup days than this has no typical day.
const MIN_DAYS_PER_HALF = 3

function median(values) {
  const sorted = [...values].sort((a, b) => a - b)
  const mid = Math.floor(sorted.length / 2)
  return sorted.length % 2 ? sorted[mid] : (sorted[mid - 1] + sorted[mid]) / 2
}

/**
 * How the typical backup day changed over a period: the median size of a day
 * with backups in the second half against the first. The median, so a day with a
 * large full backup in one half does not decide the figure. Null when either half has too
 * few backup days to compare.
 * @param {Array<{ start: string, total_bytes?: number }> | null | undefined} points day buckets
 */
export function sizeTrendChange(points, periodDays = 30, now = Date.now()) {
  const middle = now - (periodDays / 2) * DAY_MS
  /** @type {[number[], number[]]} */
  const halves = [[], []]
  for (const p of points || []) {
    if (!(p.total_bytes > 0)) continue
    halves[new Date(p.start).getTime() < middle ? 0 : 1].push(p.total_bytes)
  }
  if (halves.some((half) => half.length < MIN_DAYS_PER_HALF)) return null
  const [before, recent] = halves.map(median)
  return { before, recent, pctChange: Math.round(((recent - before) / before) * 100) }
}

/**
 * The Backup calendar: five whole weeks, Sunday to Saturday, ending with this
 * one. Runs are grouped by the reader's own day, so a cell matches the times
 * shown everywhere else. A day counts as backed up when a Backup Run stored
 * something or found nothing new; `partial` means no run that day was complete.
 * @param {Array<{ start: string, status: string, total_bytes?: number }>} runs
 */
export function calendarDays(runs, now = new Date()) {
  const key = (d) => `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`
  /** @type {Record<string, { bytes: number, runs: number, complete: number }>} */
  const byDay = {}
  for (const run of runs) {
    const day = (byDay[key(new Date(run.start))] ??= { bytes: 0, runs: 0, complete: 0 })
    day.runs++
    day.bytes += run.total_bytes || 0
    if (run.status !== 'partial') day.complete++
  }
  const today = key(now)
  const days = []
  for (let i = 0; i < 35; i++) {
    // Date arithmetic, not milliseconds: a day is not always 24 hours.
    const date = new Date(now.getFullYear(), now.getMonth(), now.getDate() + (6 - now.getDay()) - 34 + i)
    const k = key(date)
    const day = byDay[k]
    days.push({
      key: k,
      date,
      bytes: day?.bytes ?? 0,
      runs: day?.runs ?? 0,
      partial: Boolean(day) && day.complete === 0,
      future: k > today,
    })
  }
  const max = Math.max(1, ...days.map((d) => d.bytes))
  return days.map((d) => ({ ...d, intensity: d.bytes / max }))
}

/** Totals beside the calendar. The streak survives until today is over. */
export function calendarTotals(days) {
  const past = days.filter((d) => !d.future)
  let i = past.length - 1
  if (i >= 0 && past[i].runs === 0) i--
  let streak = 0
  for (; i >= 0 && past[i].runs > 0; i--) streak++
  return {
    ran: past.filter((d) => d.runs > 0).length,
    days: past.length,
    streak,
    total: past.reduce((sum, d) => sum + d.bytes, 0),
  }
}
