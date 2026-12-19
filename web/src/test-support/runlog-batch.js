// Serves api.getRunLogsBatch from a per-run getRunLogs double (#915), the way
// the daemon builds the batch: each requested run's tail, keyed by id, with a
// run whose lookup fails left out (as the daemon drops an unknown run). Store
// tests written against per-run fixtures keep working through it.
export function batchOverPerRun(getRunLogs) {
  return async (runIds, { limit = 1000 } = {}) => {
    const runs = {}
    for (const id of runIds) {
      try {
        const res = await getRunLogs(String(id), { tail: true, limit })
        if (res) runs[id] = { entries: res.entries ?? [], last_id: res.last_id ?? 0 }
      } catch { /* left out, like an unknown run */ }
    }
    return { runs }
  }
}
