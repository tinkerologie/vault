// logmerge.js — keeps the unified log buffer sorted without re-sorting it.
//
// The Logs console holds the whole history (~25,000 lines on a busy server)
// oldest-first. Every load step, poll and live line used to concatenate and
// re-sort that whole buffer, parsing two timestamps per comparison, which froze
// the page for seconds (#916). Now each entry carries its time as a number
// (`tsMs`, parsed once when the entry is made), only the incoming batch is
// sorted, and it is merged into the already sorted buffer in linear time.

// Epoch ms for an ISO timestamp, 0 when it doesn't parse (sorts first).
export function entryTime(ts) {
  const n = Date.parse(ts)
  return Number.isNaN(n) ? 0 : n
}

export const byTime = (a, b) => a.tsMs - b.tsMs

// Merge two lists already sorted by tsMs. On equal times `first` goes first,
// the same order a stable sort of [...first, ...second] gives.
export function mergeByTime(first, second) {
  if (second.length === 0) return first
  if (first.length === 0) return second
  const out = new Array(first.length + second.length)
  let i = 0
  let j = 0
  let k = 0
  while (i < first.length && j < second.length) {
    out[k++] = second[j].tsMs < first[i].tsMs ? second[j++] : first[i++]
  }
  while (i < first.length) out[k++] = first[i++]
  while (j < second.length) out[k++] = second[j++]
  return out
}

// Add `batch` (any order) to `existing` (sorted). The result is exactly what
// deduping [...existing, ...batch] — or, with batchFirst, [...batch,
// ...existing] with repeated ids dropped — and then stable-sorting it gives;
// only the batch is sorted.
//
// Dedupe: a run's streamed run-log lines end with the run's own summary line,
// which supersedes the terminal summary row for the same run_id. Plain
// activity entries (e.g. "Backup started") are kept — they are no longer
// duplicated in the run-log stream (the server-side run-log "started" line was
// removed, #328), so they must survive. Duplicate summaries (same run_id)
// collapse too. The first occurrence in concatenation order wins.
export function mergeBatch(existing, batch, { batchFirst = false } = {}) {
  const first = batchFirst ? batch : existing
  const second = batchFirst ? existing : batch
  const runsWithRunlogLines = new Set()
  for (const list of [first, second]) {
    for (const e of list) {
      if (e.type === 'runlog' && e.runId) runsWithRunlogLines.add(e.runId)
    }
  }
  const seen = new Set()
  const seenIds = new Set()
  const keep = (e) => {
    if (batchFirst) {
      if (seenIds.has(e.id)) return false
      seenIds.add(e.id)
    }
    if (e.type === 'summary' && e.runId && runsWithRunlogLines.has(e.runId)) return false
    const key = e.type === 'summary' && e.runId ? `s-${e.runId}` : e.id
    if (seen.has(key)) return false
    seen.add(key)
    return true
  }
  const a = first.filter(keep)
  const b = second.filter(keep)
  // Filtering keeps the buffer's order; only the batch needs sorting.
  return batchFirst ? mergeByTime(a.sort(byTime), b) : mergeByTime(a, b.sort(byTime))
}
