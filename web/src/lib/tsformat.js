// tsformat.js — timestamp helpers for the unified log console (#328 r4 #6).
// The on-screen row time follows Unraid's time format through the shared
// formatter in utils.js (#928). Copied and exported lines keep a fixed
// 24-hour "YYYY-MM-DD HH:MM:SS" stamp on purpose: machines and other tools
// read those, so they must not change with a display setting.

import { formatTime } from './utils.js'

// Full "YYYY-MM-DD HH:MM:SS" form, padded by hand so it is the same in every
// locale and time format. Used only for exported and copied lines.
export function lineTimestamp(ts) {
  const day = dayKey(ts)
  if (!day) return '--:--:--'
  const d = new Date(ts)
  const hh = String(d.getHours()).padStart(2, '0')
  const mm = String(d.getMinutes()).padStart(2, '0')
  const ss = String(d.getSeconds()).padStart(2, '0')
  return `${day} ${hh}:${mm}:${ss}`
}

// Time-only form for a console row. The console groups rows under a date
// separator, so repeating the date on all 2,000 rows is pure noise — it cost
// ~11 characters of every line and pushed the message off the right edge.
// The full date stays available as the row's title attribute. The hour has
// two digits in both clocks, so with tabular-nums the column keeps one width.
export function rowTime(ts) {
  return formatTime(ts, { seconds: true }) || '--:--:--'
}

// Stable local-calendar-day key, used to decide where a date separator goes.
// Local rather than UTC: a separator must change when the user's day changes,
// not when UTC's does.
export function dayKey(ts) {
  const d = new Date(ts)
  if (Number.isNaN(d.getTime())) return ''
  const yyyy = d.getFullYear()
  const mo = String(d.getMonth() + 1).padStart(2, '0')
  const dd = String(d.getDate()).padStart(2, '0')
  return `${yyyy}-${mo}-${dd}`
}

// Human label for a date separator. `now` is injectable so the relative
// labels are testable without mocking the clock.
export function dayLabel(ts, now = new Date()) {
  const key = dayKey(ts)
  if (!key) return ''
  const today = dayKey(now)
  if (key === today) return 'Today'
  const yest = new Date(now)
  yest.setDate(yest.getDate() - 1)
  if (key === dayKey(yest)) return 'Yesterday'
  return key
}
