import { beforeEach, describe, expect, it, vi } from 'vitest'

// The Logs page's network cost (#915): one run-log request per activity page,
// cancelled on leave, and the loaded history kept for the next visit.
// api.js and ws.svelte.js are mocked; the store is real.

vi.mock('./api.js', () => ({
  RUN_LOG_BATCH_MAX_IDS: 200,
  api: {
    getActivity: vi.fn(),
    getRunLogs: vi.fn(),
    getRunLogsBatch: vi.fn(),
  },
}))
vi.mock('./ws.svelte.js', () => ({ onWsMessage: () => () => {} }))

import { createUnifiedLogStore } from './unifiedlog.svelte.js'
import { api } from './api.js'

const T0 = Date.UTC(2026, 9, 1, 0, 0, 0)

// A history of `runs` finished runs, each with a "started" row and a terminal
// row, plus `extra` plain rows per run; ids ascend with time.
function history({ runs, extra = 0, gone = [] }) {
  const rows = []
  let id = 0
  for (let r = 1; r <= runs; r++) {
    for (let k = 0; k < extra; k++) {
      rows.push({ id: ++id, level: 'info', category: 'health', message: `check ${id}`, details: '', created_at: new Date(T0 + id * 1000).toISOString() })
    }
    rows.push({ id: ++id, level: 'info', category: 'backup', message: `Backup started ${r}`, details: JSON.stringify({ run_id: r, job_id: 1, job_name: 'Nightly' }), created_at: new Date(T0 + id * 1000).toISOString() })
    rows.push({
      id: ++id, level: 'info', category: 'backup', message: `Backup completed ${r}`,
      details: JSON.stringify({ run_id: r, job_id: 1, job_name: 'Nightly', run_log: true }),
      created_at: new Date(T0 + id * 1000).toISOString(),
      ...(gone.includes(r) ? { run_gone: true } : {}),
    })
  }
  return rows.reverse() // newest first, as the API returns them
}

function runLine(runId) {
  return { id: runId * 10, run_id: runId, level: 'info', message: `run ${runId} finished`, data: '', ts: new Date(T0 + runId * 1000 + 500).toISOString() }
}

function serve(rows) {
  api.getActivity.mockImplementation(async (limit, _category, beforeId) => {
    const older = beforeId ? rows.filter((r) => r.id < beforeId) : rows
    return older.slice(0, limit)
  })
  api.getRunLogsBatch.mockImplementation(async (ids) => ({
    runs: Object.fromEntries(ids.map((id) => [id, { entries: [runLine(Number(id))], last_id: Number(id) * 10 }])),
  }))
}

function deferred() {
  let resolve
  const promise = new Promise((res) => { resolve = res })
  return { promise, resolve }
}

const requestedIds = () => api.getRunLogsBatch.mock.calls.map((c) => c[0])

beforeEach(() => {
  vi.resetAllMocks()
})

describe('run logs in batches (#915)', () => {
  it('asks for every terminal run on an activity page in one request', async () => {
    // ~8 rows per run, like the live server: 250 runs, 2,000 rows, 2 full pages.
    const rows = history({ runs: 250, extra: 6 })
    serve(rows)
    const store = createUnifiedLogStore()
    await store.load()
    await store.loadAll()

    const pages = api.getActivity.mock.calls.length
    expect(store.hasMore).toBe(false)
    // One request for the newest page and one per 1000-row page after it.
    expect(api.getRunLogsBatch).toHaveBeenCalledTimes(pages)
    expect(pages).toBeLessThanOrEqual(1 + Math.ceil(rows.length / 1000))
    expect(api.getRunLogs).not.toHaveBeenCalled()
    // Every run's log was asked for exactly once, and every summary line landed.
    expect(requestedIds().flat().map(Number).sort((a, b) => a - b)).toEqual(Array.from({ length: 250 }, (_, i) => i + 1))
    expect(store.entries.filter((e) => e.type === 'runlog')).toHaveLength(250)
  })

  it('splits a page with more runs than the daemon takes per request', async () => {
    serve(history({ runs: 450 }))
    const store = createUnifiedLogStore()
    await store.load()
    api.getRunLogsBatch.mockClear()
    await store.loadOlder({ limit: 1000, budget: 100000 })

    const sizes = requestedIds().map((ids) => ids.length)
    expect(sizes.every((n) => n <= 200)).toBe(true)
    expect(sizes.reduce((a, b) => a + b, 0)).toBe(450 - 15) // the newest page already held 15 runs
    expect(sizes).toHaveLength(3)
  })

  it('counts the runs whose log request failed until a load gets them (#1029)', async () => {
    serve(history({ runs: 3 }))
    const answer = api.getRunLogsBatch.getMockImplementation()
    api.getRunLogsBatch.mockRejectedValue(new Error('boom'))
    const store = createUnifiedLogStore()
    await store.load()
    expect(store.error).toBe('')
    expect(store.failedRunLogs).toBe(3)

    // The next poll retries the newest page.
    api.getRunLogsBatch.mockImplementation(answer)
    await store.loadNewer()
    expect(store.failedRunLogs).toBe(0)
    expect(store.entries.filter((e) => e.type === 'runlog')).toHaveLength(3)
  })

  it('does not ask for the logs of runs that are gone', async () => {
    serve(history({ runs: 3, gone: [2] }))
    const store = createUnifiedLogStore()
    await store.load()
    expect(requestedIds().map((ids) => [...ids].sort())).toEqual([['1', '3']])
    expect(store.entries.find((e) => e.type === 'summary')?.runId).toBe(2)
  })

  it('asks for the runs a capped response left out until none remain', async () => {
    serve(history({ runs: 5 }))
    // The daemon returns at most two runs per response and names the rest.
    api.getRunLogsBatch.mockImplementation(async (ids) => {
      const sorted = [...ids].map(Number).sort((x, y) => x - y)
      return {
        runs: Object.fromEntries(sorted.slice(0, 2).map((id) => [id, { entries: [runLine(id)], last_id: id * 10 }])),
        remaining_ids: sorted.slice(2),
      }
    })
    const store = createUnifiedLogStore()
    await store.load()
    expect(requestedIds().map((ids) => ids.map(Number).sort((x, y) => x - y))).toEqual([[1, 2, 3, 4, 5], [3, 4, 5], [5]])
    expect(store.entries.filter((e) => e.type === 'runlog')).toHaveLength(5)
  })

  it('stops asking when a capped response makes no progress', async () => {
    serve(history({ runs: 2 }))
    api.getRunLogsBatch.mockImplementation(async (ids) => ({ runs: {}, remaining_ids: ids.map(Number) }))
    const store = createUnifiedLogStore()
    await store.load()
    expect(api.getRunLogsBatch).toHaveBeenCalledTimes(1)
    expect(store.error).toBe('')
  })

  it('keeps the rest of the page when the batch request fails', async () => {
    serve(history({ runs: 2 }))
    api.getRunLogsBatch.mockRejectedValue(new Error('daemon busy'))
    const store = createUnifiedLogStore()
    await store.load()
    expect(store.error).toBe('')
    expect(store.entries.map((e) => e.type)).toEqual(['activity', 'summary', 'activity', 'summary'])
  })
})

describe('Job ids by name (#931)', () => {
  it('lists the Job ids each history name carries', async () => {
    serve(history({ runs: 2 }))
    const store = createUnifiedLogStore()
    await store.load()
    expect(store.jobIds).toEqual({ Nightly: [1] })
  })

  it('handles Job names that match built-in object keys', async () => {
    const rows = ['constructor', '__proto__', 'toString'].map((name, i) => ({
      id: i + 1, level: 'info', category: 'backup', message: `Backup started ${name}`,
      details: JSON.stringify({ run_id: i + 1, job_id: i + 1, job_name: name }),
      created_at: new Date(T0 + (i + 1) * 1000).toISOString(),
    })).reverse()
    serve(rows)
    const store = createUnifiedLogStore()
    await store.load()
    expect(store.jobs).toEqual(['__proto__', 'constructor', 'toString'])
    expect(store.jobIds.constructor).toEqual([1])
    expect(store.jobIds.__proto__).toEqual([2])
    expect(store.jobIds.toString).toEqual([3])
  })
})

describe('leaving the Logs page (#915)', () => {
  it('aborts the in-flight activity request and ignores its late response', async () => {
    serve(history({ runs: 40 }))
    const store = createUnifiedLogStore()
    await store.load()
    const before = store.entries

    const held = deferred()
    let signal
    api.getActivity.mockImplementation(async (_l, _c, _b, opts) => { signal = opts?.signal; await held.promise; return history({ runs: 40 }).slice(30, 60) })
    const older = store.loadOlder({ limit: 1000 })
    await Promise.resolve()
    expect(signal?.aborted).toBe(false)

    store.dispose()
    expect(signal.aborted).toBe(true)
    held.resolve()
    expect(await older).toBe('superseded')
    expect(store.entries).toBe(before)
    expect(api.getRunLogsBatch).toHaveBeenCalledTimes(1) // only the first page's
  })

  it('aborts the in-flight run-log request and ignores its late response', async () => {
    const rows = history({ runs: 2 })
    serve(rows)
    const held = deferred()
    let signal
    api.getRunLogsBatch.mockImplementation(async (ids, opts) => {
      signal = opts?.signal
      await held.promise
      return { runs: Object.fromEntries(ids.map((id) => [id, { entries: [runLine(Number(id))], last_id: 1 }])) }
    })
    const store = createUnifiedLogStore()
    const loading = store.load()
    await vi.waitFor(() => expect(signal).toBeDefined())

    store.dispose()
    expect(signal.aborted).toBe(true)
    held.resolve()
    await loading
    expect(store.entries).toEqual([])
    expect(store.loaded).toBe(false)
  })

  it('stops the background history load when the page is left', async () => {
    serve(history({ runs: 600 }))
    const store = createUnifiedLogStore()
    await store.load()
    const all = store.loadAll()
    store.dispose()
    await all
    expect(api.getActivity.mock.calls.length).toBeLessThanOrEqual(2)
  })
})

describe('coming back to the Logs page (#915)', () => {
  it('keeps the loaded history and only asks for the newest page', async () => {
    serve(history({ runs: 40 }))
    const store = createUnifiedLogStore()
    await store.load()
    await store.loadAll()
    const loadedIds = store.entries.map((e) => e.id)
    store.dispose()
    vi.clearAllMocks()

    expect(store.resume({ category: '', level: 'error', job: '', search: '' })).toBe(true)
    expect(store.levelFilter).toBe('error')
    await store.catchUp()
    await store.loadAll()

    expect(api.getActivity).toHaveBeenCalledTimes(1)
    expect(api.getActivity.mock.calls[0][2]).toBe(0) // the newest page
    expect(api.getRunLogsBatch).not.toHaveBeenCalled()
    expect(store.entries.map((e) => e.id)).toEqual(loadedIds)
    expect(store.hasMore).toBe(false)
  })

  it('adds what happened while away when it fits in the newest page', async () => {
    const rows = history({ runs: 40 })
    serve(rows)
    const store = createUnifiedLogStore()
    await store.load()
    store.dispose()

    const newer = history({ runs: 41 }).slice(0, 2) // run 41's two rows
    serve([...newer, ...rows])
    store.resume({})
    await store.catchUp()
    expect(store.entries.some((e) => e.message === 'run 41 finished')).toBe(true)
    expect(store.entries.some((e) => e.message === 'Backup started 41')).toBe(true)
    expect(requestedIds().at(-1)).toEqual(['41'])
  })

  it('brings in every line of a long run that finished while away', async () => {
    const rows = history({ runs: 3 })
    serve(rows)
    const store = createUnifiedLogStore()
    await store.load()
    await store.loadAll()
    store.dispose()

    serve([...history({ runs: 4 }).slice(0, 2), ...rows])
    const longRun = Array.from({ length: 400 }, (_, i) => ({
      id: 40000 + i, run_id: 4, level: 'info', message: `run 4 line ${i}`, data: '',
      ts: new Date(T0 + 6000 + i).toISOString(),
    }))
    api.getRunLogsBatch.mockImplementation(async (ids) => ({
      runs: Object.fromEntries(ids.map((id) => [id, { entries: Number(id) === 4 ? longRun : [runLine(Number(id))], last_id: 1 }])),
    }))
    expect(store.resume({})).toBe(true)
    await store.catchUp()
    const lines = store.entries.filter((e) => e.runId === 4 && e.type === 'runlog')
    expect(lines).toHaveLength(400)
  })

  it('reloads when more happened while away than the newest page holds', async () => {
    const rows = history({ runs: 10 })
    serve(rows)
    const store = createUnifiedLogStore()
    await store.load()
    store.dispose()

    serve(history({ runs: 40 })) // 30 new runs: the newest page no longer reaches what we had
    store.resume({})
    await store.catchUp()
    // A fresh load: the newest page only, no gap between it and older rows.
    expect(store.entries.map((e) => e.runId).filter(Boolean).every((r) => r > 25)).toBe(true)
    expect(store.hasMore).toBe(true)
  })

  it('does nothing for a page that has been left', async () => {
    serve(history({ runs: 3 }))
    const store = createUnifiedLogStore()
    await store.load()
    store.dispose()
    vi.clearAllMocks()
    await store.catchUp()
    expect(api.getActivity).not.toHaveBeenCalled()
  })

  it('starts again when the category is different or the last visit failed', async () => {
    serve(history({ runs: 3 }))
    const store = createUnifiedLogStore()
    expect(store.resume({})).toBe(false) // never loaded
    await store.load()
    store.dispose()
    expect(store.resume({ category: 'health' })).toBe(false)
    expect(store.category).toBe('health')
    await store.load()
    store.dispose()

    api.getActivity.mockRejectedValue(new Error('down'))
    store.resume({ category: 'health' })
    await store.load()
    store.dispose()
    expect(store.resume({ category: 'health' })).toBe(false)
  })
})
