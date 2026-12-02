import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

// WebSocket client tests (issue #458). The module keeps connection state at
// module scope, so every test re-imports a fresh copy via vi.resetModules().
// A fake WebSocket stands in for the browser API and fetch is stubbed — no
// real network is touched.

const anomalies = vi.hoisted(() => ({
  handleAnomalyRaised: vi.fn(),
  handleAnomalyUpdated: vi.fn(),
  handleBulkResolved: vi.fn(),
  handleBulkAcked: vi.fn(),
  notifyBaselineUpdated: vi.fn(),
  setOpenList: vi.fn(),
}))
const mounts = vi.hoisted(() => ({
  handleMountStarted: vi.fn(),
  handleMountActive: vi.fn(),
  handleMountUnmounted: vi.fn(),
  handleMountFailed: vi.fn(),
  setActiveMounts: vi.fn(),
}))
vi.mock('./anomalies.svelte.js', () => anomalies)
vi.mock('./mounts.svelte.js', () => mounts)

class FakeWebSocket {
  static instances = []
  constructor(url) {
    this.url = url
    this.readyState = 0
    this.closed = false
    FakeWebSocket.instances.push(this)
  }
  open() {
    this.readyState = 1
    this.onopen?.()
  }
  receive(data) {
    this.onmessage?.({ data: typeof data === 'string' ? data : JSON.stringify(data) })
  }
  close() {
    this.closed = true
    this.readyState = 3
    this.onclose?.()
  }
}

function jsonResponse(body, ok = true, status = 200) {
  return { ok, status, json: async () => body }
}

let ws
let fetchMock

async function loadWs({ liveMode = 'websocket', protocol = 'http:' } = {}) {
  vi.resetModules()
  vi.stubGlobal('window', { __VAULT_RUNTIME_CONFIG__: { liveMode } })
  vi.stubGlobal('location', { protocol, host: 'vault.local:24085' })
  ws = await import('./ws.svelte.js')
  return ws
}

const lastSocket = () => FakeWebSocket.instances[FakeWebSocket.instances.length - 1]

beforeEach(() => {
  vi.useFakeTimers()
  FakeWebSocket.instances = []
  vi.stubGlobal('WebSocket', FakeWebSocket)
  fetchMock = vi.fn(async () => jsonResponse({ active: false, queue: [] }))
  vi.stubGlobal('fetch', fetchMock)
  Object.values(anomalies).forEach((f) => f.mockClear())
  Object.values(mounts).forEach((f) => f.mockClear())
})

afterEach(() => {
  ws?.disconnectWs()
  vi.useRealTimers()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

describe('websocket mode', () => {
  it('starts disconnected and connects to the ws:// endpoint on http', async () => {
    await loadWs()
    expect(ws.getWsStatus()).toBe('disconnected')
    ws.connectWs()
    expect(lastSocket().url).toBe('ws://vault.local:24085/api/v1/ws')
    expect(ws.getWsStatus()).toBe('connecting')
  })

  it('uses wss:// when the page is served over https', async () => {
    await loadWs({ protocol: 'https:' })
    ws.connectWs()
    expect(lastSocket().url).toBe('wss://vault.local:24085/api/v1/ws')
  })

  it('does not open a second socket while one is connecting or open', async () => {
    await loadWs()
    ws.connectWs()
    ws.connectWs()
    expect(FakeWebSocket.instances).toHaveLength(1)
    lastSocket().open()
    ws.connectWs()
    expect(FakeWebSocket.instances).toHaveLength(1)
  })

  it('reports connected on open and resyncs runner status', async () => {
    await loadWs()
    const seen = []
    ws.onWsMessage((m) => seen.push(m))
    fetchMock.mockResolvedValueOnce(jsonResponse({ active: true, job_id: 3, run_id: 9, queue: [] }))
    ws.connectWs()
    lastSocket().open()
    expect(ws.getWsStatus()).toBe('connected')
    await vi.waitFor(() => expect(seen.some((m) => m.type === 'runner_status_snapshot')).toBe(true))
    expect(fetchMock).toHaveBeenCalledWith('/api/v1/runner/status', expect.objectContaining({ method: 'GET' }))
  })

  it('a resync after a missed completion emits job_run_completed', async () => {
    await loadWs()
    const seen = []
    ws.onWsMessage((m) => seen.push(m))
    ws.connectWs()
    const s1 = lastSocket()
    // Baseline from the live stream: a run is active.
    s1.receive({ type: 'job_run_started', job_id: 1, run_id: 5, job_name: 'a' })
    // The socket drops and the completion is lost while it is down.
    s1.close()
    expect(ws.getWsStatus()).toBe('reconnecting')
    fetchMock.mockResolvedValueOnce(jsonResponse({ active: false, queue: [] }))
    await vi.advanceTimersByTimeAsync(30000)
    const s2 = lastSocket()
    expect(s2).not.toBe(s1)
    s2.open()
    await vi.waitFor(() =>
      expect(seen.some((m) => m.type === 'job_run_completed' && m.run_id === 5)).toBe(true),
    )
  })

  it('discards the resync snapshot when a live run transition arrives mid-fetch', async () => {
    await loadWs()
    const seen = []
    ws.onWsMessage((m) => seen.push(m))
    let resolveFetch
    fetchMock.mockImplementationOnce(() => new Promise((r) => { resolveFetch = r }))
    ws.connectWs()
    const s = lastSocket()
    s.open()
    s.receive({ type: 'job_run_started', job_id: 1, run_id: 5 })
    resolveFetch(jsonResponse({ active: false, queue: [] }))
    await vi.advanceTimersByTimeAsync(0)
    expect(seen.map((m) => m.type)).toEqual(['job_run_started'])
  })

  it('drops only the stale queue message when the queue changes mid-fetch', async () => {
    await loadWs()
    const seen = []
    ws.onWsMessage((m) => seen.push(m))
    let resolveFetch
    fetchMock.mockImplementationOnce(() => new Promise((r) => { resolveFetch = r }))
    ws.connectWs()
    const s = lastSocket()
    s.open()
    s.receive({ type: 'queue_update', queue: [{ id: 1 }] })
    resolveFetch(jsonResponse({ active: false, queue: [{ id: 2 }] }))
    await vi.advanceTimersByTimeAsync(0)
    const types = seen.map((m) => m.type)
    expect(types.filter((t) => t === 'queue_update')).toHaveLength(1)
    expect(types).toContain('runner_status_snapshot')
  })

  it('ignores a failed or non-ok resync', async () => {
    await loadWs()
    const seen = []
    ws.onWsMessage((m) => seen.push(m))
    fetchMock.mockResolvedValueOnce(jsonResponse({}, false, 500))
    ws.connectWs()
    lastSocket().open()
    await vi.advanceTimersByTimeAsync(0)
    expect(seen).toEqual([])

    lastSocket().close()
    fetchMock.mockRejectedValueOnce(new Error('offline'))
    await vi.advanceTimersByTimeAsync(30000)
    lastSocket().open()
    await vi.advanceTimersByTimeAsync(0)
    expect(seen).toEqual([])
    expect(ws.getWsStatus()).toBe('connected')
  })

  it('delivers messages to listeners, isolates listener errors, and supports unsubscribe', async () => {
    await loadWs()
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    const good = vi.fn()
    ws.onWsMessage(() => { throw new Error('boom') })
    const unsub = ws.onWsMessage(good)
    ws.connectWs()
    const s = lastSocket()
    s.receive({ type: 'hello' })
    expect(good).toHaveBeenCalledWith({ type: 'hello' })
    expect(errSpy).toHaveBeenCalled()
    unsub()
    s.receive({ type: 'hello' })
    expect(good).toHaveBeenCalledTimes(1)
  })

  it('ignores non-JSON frames', async () => {
    await loadWs()
    const fn = vi.fn()
    ws.onWsMessage(fn)
    ws.connectWs()
    lastSocket().receive('not json{')
    expect(fn).not.toHaveBeenCalled()
  })

  it('routes anomaly and mount events to their stores', async () => {
    await loadWs()
    ws.connectWs()
    const s = lastSocket()
    const cases = [
      ['anomaly.raised', anomalies.handleAnomalyRaised],
      ['anomaly.updated', anomalies.handleAnomalyUpdated],
      ['anomaly.bulk_resolved', anomalies.handleBulkResolved],
      ['anomaly.bulk_acked', anomalies.handleBulkAcked],
      ['baseline.updated', anomalies.notifyBaselineUpdated],
      ['mount.started', mounts.handleMountStarted],
      ['mount.active', mounts.handleMountActive],
      ['mount.unmounted', mounts.handleMountUnmounted],
      ['mount.failed', mounts.handleMountFailed],
    ]
    for (const [type, handler] of cases) {
      s.receive({ type, data: { type } })
      expect(handler).toHaveBeenCalledWith({ type })
    }
  })

  it('ignores events from a superseded socket', async () => {
    await loadWs()
    const fn = vi.fn()
    ws.onWsMessage(fn)
    ws.connectWs()
    const old = lastSocket()
    // Capture the old handlers, then tear down and reconnect.
    const { onopen, onmessage, onclose } = old
    ws.disconnectWs()
    ws.connectWs()
    onopen()
    onmessage({ data: JSON.stringify({ type: 'x' }) })
    onclose()
    expect(fn).not.toHaveBeenCalled()
    expect(ws.getWsStatus()).toBe('connecting')
  })

  it('stays reconnecting through each retry until a socket opens (#686)', async () => {
    await loadWs()
    ws.connectWs()
    lastSocket().close()
    const seen = []
    for (let i = 0; i < 3; i++) {
      await vi.advanceTimersByTimeAsync(30000)
      seen.push(ws.getWsStatus())
      lastSocket().close()
      seen.push(ws.getWsStatus())
    }
    expect(seen.every((st) => st === 'reconnecting')).toBe(true)
    await vi.advanceTimersByTimeAsync(30000)
    lastSocket().open()
    expect(ws.getWsStatus()).toBe('connected')
    // A later drop starts over: the first attempt after a good connection retries.
    lastSocket().close()
    expect(ws.getWsStatus()).toBe('reconnecting')
  })

  it('closes the socket on error, which schedules a reconnect', async () => {
    await loadWs()
    ws.connectWs()
    const s = lastSocket()
    s.onerror()
    expect(s.closed).toBe(true)
    expect(ws.getWsStatus()).toBe('reconnecting')
    await vi.advanceTimersByTimeAsync(30000)
    expect(FakeWebSocket.instances.length).toBeGreaterThan(1)
  })

  it('keeps retrying when the WebSocket constructor throws', async () => {
    await loadWs()
    let calls = 0
    vi.stubGlobal('WebSocket', class {
      constructor() {
        calls++
        throw new Error('SecurityError')
      }
    })
    ws.connectWs()
    expect(ws.getWsStatus()).toBe('reconnecting')
    await vi.advanceTimersByTimeAsync(30000)
    expect(calls).toBeGreaterThan(1)
  })

  it('disconnectWs closes the socket without scheduling a reconnect', async () => {
    await loadWs()
    ws.connectWs()
    const s = lastSocket()
    s.open()
    ws.disconnectWs()
    expect(s.closed).toBe(true)
    expect(ws.getWsStatus()).toBe('disconnected')
    await vi.advanceTimersByTimeAsync(60000)
    expect(FakeWebSocket.instances).toHaveLength(1)
  })
})

describe('poll mode', () => {
  it('asks for a key when a poll is refused, as after a rotation', async () => {
    vi.useFakeTimers()
    try {
      await loadWs({ liveMode: 'poll' })
      const auth = await import('./auth.svelte.js')
      fetchMock.mockResolvedValue(jsonResponse({}, false, 401))
      ws.connectWs()
      await vi.advanceTimersByTimeAsync(2000)
      expect(auth.isAuthRequired()).toBe(true)
      ws.disconnectWs()
    } finally {
      vi.useRealTimers()
    }
  })

  it('refreshes mounts a polling client gets no events for, on every check', async () => {
    vi.useFakeTimers()
    try {
      await loadWs({ liveMode: 'poll' })
      mounts.setActiveMounts.mockClear()
      const m1 = { id: 1, status: 'active' }
      const replies = [[m1], [m1], [], { error: 'not a list' }]
      fetchMock.mockImplementation(async (url) => {
        if (String(url).includes('/mounts')) {
          const next = replies.shift()
          return next === undefined ? jsonResponse({}, false, 500) : jsonResponse(next)
        }
        return jsonResponse({ active: false, queue: [], anomalies: [] })
      })
      ws.connectWs()
      await vi.advanceTimersByTimeAsync(5 * 2000)
      expect(mounts.setActiveMounts).toHaveBeenLastCalledWith([m1])
      await vi.advanceTimersByTimeAsync(5 * 2000)
      // Repeated, so a slower writer's older snapshot can't stick.
      expect(mounts.setActiveMounts).toHaveBeenCalledTimes(2)
      await vi.advanceTimersByTimeAsync(5 * 2000)
      expect(mounts.setActiveMounts).toHaveBeenLastCalledWith([])
      await vi.advanceTimersByTimeAsync(10 * 2000) // a bad body, then an error
      expect(mounts.setActiveMounts).toHaveBeenCalledTimes(3)
      ws.disconnectWs()
    } finally {
      vi.useRealTimers()
    }
  })

  it('gives up on a stalled mount check, and never runs two at once', async () => {
    vi.useFakeTimers()
    try {
      await loadWs({ liveMode: 'poll' })
      let calls = 0
      fetchMock.mockImplementation((url, options) => {
        if (!String(url).includes('/mounts')) return Promise.resolve(jsonResponse({ active: false, queue: [], anomalies: [] }))
        calls++
        return new Promise((_, reject) => {
          options.signal.addEventListener('abort', () => reject(new Error('aborted')))
        })
      })
      ws.connectWs()
      await vi.advanceTimersByTimeAsync(12000) // past the first check at 10 s
      expect(calls).toBe(1)
      await vi.advanceTimersByTimeAsync(20000) // aborted at 25 s, next check at 30 s
      expect(calls).toBe(2)
      ws.disconnectWs()
    } finally {
      vi.useRealTimers()
    }
  })

  it('reports every anomaly that left the open list, across checks if needed', async () => {
    vi.useFakeTimers()
    try {
      await loadWs({ liveMode: 'poll' })
      const many = Array.from({ length: 25 }, (_, i) => ({ id: i + 1, state: 'open' }))
      const lists = [many, [], []]
      let failOnce = true
      fetchMock.mockImplementation(async (url) => {
        const one = String(url).match(/\/anomalies\/(\d+)/)
        if (one) {
          const id = Number(one[1])
          if (id === 3 && failOnce) { failOnce = false; return jsonResponse({}, false, 500) }
          if (id === 4) return jsonResponse({}, false, 404)
          return jsonResponse({ id, state: 'acknowledged' })
        }
        if (String(url).includes('/anomalies')) return jsonResponse({ anomalies: lists.shift() ?? [] })
        return jsonResponse({ active: false, queue: [] })
      })
      const updated = []
      ws.onWsMessage((m) => { if (m.type === 'anomaly.updated') updated.push(m.data.id) })
      ws.connectWs()
      await vi.advanceTimersByTimeAsync(15 * 2000) // baseline: 25 open
      await vi.advanceTimersByTimeAsync(15 * 2000) // all 25 gone: first 20 checked
      expect(updated).toHaveLength(18) // 3 failed and is retried; 4 was deleted
      await vi.advanceTimersByTimeAsync(15 * 2000) // the rest, and the retry
      expect([...updated].sort((a, b) => a - b)).toEqual(many.map((a) => a.id).filter((id) => id !== 4))
      ws.disconnectWs()
    } finally {
      vi.useRealTimers()
    }
  })

  // #593: lookups that keep failing must not hold up later removals.
  it('still reports later removals while earlier lookups keep failing', async () => {
    vi.useFakeTimers()
    try {
      await loadWs({ liveMode: 'poll' })
      const many = Array.from({ length: 30 }, (_, i) => ({ id: i + 1, state: 'open' }))
      const lists = [many]
      fetchMock.mockImplementation(async (url) => {
        const one = String(url).match(/\/anomalies\/(\d+)/)
        if (one) {
          const id = Number(one[1])
          return id <= 20 ? jsonResponse({}, false, 500) : jsonResponse({ id, state: 'acknowledged' })
        }
        if (String(url).includes('/anomalies')) return jsonResponse({ anomalies: lists.shift() ?? [] })
        return jsonResponse({ active: false, queue: [] })
      })
      const updated = []
      ws.onWsMessage((m) => { if (m.type === 'anomaly.updated') updated.push(m.data.id) })
      ws.connectWs()
      await vi.advanceTimersByTimeAsync(15 * 2000) // baseline: 30 open
      await vi.advanceTimersByTimeAsync(15 * 2000) // all gone: ids 1-20 fail
      await vi.advanceTimersByTimeAsync(15 * 2000) // the failures wait behind 21-30
      expect([...updated].sort((a, b) => a - b)).toEqual(many.slice(20).map((a) => a.id))
      ws.disconnectWs()
    } finally {
      vi.useRealTimers()
    }
  })

  // #593: the queue is bounded; past the limit, listeners reload instead.
  it('asks listeners to reload when too many removals are queued', async () => {
    vi.useFakeTimers()
    try {
      await loadWs({ liveMode: 'poll' })
      const many = Array.from({ length: 201 }, (_, i) => ({ id: i + 1, state: 'open' }))
      const lists = [many]
      let lookups = 0
      fetchMock.mockImplementation(async (url) => {
        if (/\/anomalies\/\d+/.test(String(url))) { lookups++; return jsonResponse({}, false, 500) }
        if (String(url).includes('/anomalies')) return jsonResponse({ anomalies: lists.shift() ?? [] })
        return jsonResponse({ active: false, queue: [] })
      })
      const bulk = []
      ws.onWsMessage((m) => { if (m.type.startsWith('anomaly.bulk_')) bulk.push(m) })
      ws.connectWs()
      await vi.advanceTimersByTimeAsync(15 * 2000) // baseline: 201 open
      await vi.advanceTimersByTimeAsync(15 * 2000) // all gone: over the limit
      // Not bulk_resolved, which makes the Dashboard card replace the
      // complete shared list with one page.
      expect(bulk.map((m) => m.type)).toEqual(['anomaly.bulk_acked'])
      expect(bulk[0].data.ids).toEqual(many.map((a) => a.id))
      expect(anomalies.handleBulkAcked).toHaveBeenCalledWith({ ids: many.map((a) => a.id) })
      expect(lookups).toBe(0)
      await vi.advanceTimersByTimeAsync(15 * 2000) // nothing left queued
      expect(lookups).toBe(0)
      expect(anomalies.setOpenList).toHaveBeenLastCalledWith([])
      ws.disconnectWs()
    } finally {
      vi.useRealTimers()
    }
  })

  it('never runs two anomaly checks at once', async () => {
    vi.useFakeTimers()
    try {
      await loadWs({ liveMode: 'poll' })
      let release
      let calls = 0
      fetchMock.mockImplementation((url) => {
        if (!String(url).includes('/anomalies')) return Promise.resolve(jsonResponse({ active: false, queue: [] }))
        calls++
        return new Promise((resolve) => { release = () => resolve(jsonResponse({ anomalies: [] })) })
      })
      ws.connectWs()
      await vi.advanceTimersByTimeAsync(3 * 15 * 2000)
      expect(calls).toBe(1)
      release()
      await vi.advanceTimersByTimeAsync(15 * 2000)
      expect(calls).toBe(2)
      release()
      ws.disconnectWs()
    } finally {
      vi.useRealTimers()
    }
  })

  it('gives up on a stalled anomaly check so later ones still run', async () => {
    vi.useFakeTimers()
    try {
      await loadWs({ liveMode: 'poll' })
      let calls = 0
      fetchMock.mockImplementation((url, options) => {
        if (!String(url).includes('/anomalies')) return Promise.resolve(jsonResponse({ active: false, queue: [] }))
        calls++
        return new Promise((_, reject) => {
          options.signal.addEventListener('abort', () => reject(new Error('aborted')))
        })
      })
      ws.connectWs()
      await vi.advanceTimersByTimeAsync(2 * 15 * 2000)
      expect(calls).toBe(2)
      ws.disconnectWs()
    } finally {
      vi.useRealTimers()
    }
  })

  it('reads every page of open anomalies, of any age, before replacing the list', async () => {
    vi.useFakeTimers()
    try {
      await loadWs({ liveMode: 'poll' })
      // Pages come newest-detected first; a1 is older but was seen again.
      const a1 = { id: 1, state: 'open', last_seen_at: '2026-01-02T00:00:00Z' }
      const a2 = { id: 2, state: 'open', last_seen_at: '2026-01-01T00:00:00.5Z' }
      const urls = []
      fetchMock.mockImplementation(async (url) => {
        if (!String(url).includes('/anomalies')) return jsonResponse({ active: false, queue: [] })
        urls.push(new URL(url, 'http://x').searchParams)
        return urls.length === 1
          ? jsonResponse({ anomalies: [a2], next_cursor: 'c2' })
          : jsonResponse({ anomalies: [a1], next_cursor: '' })
      })
      ws.connectWs()
      await vi.advanceTimersByTimeAsync(15 * 2000)
      expect(urls).toHaveLength(2)
      expect(urls[0].get('since')).toBe('1970-01-01T00:00:00Z')
      expect(urls[0].get('order')).toBe('id')
      expect(urls[1].get('cursor')).toBe('c2')
      // Shared list is most recently seen first, as the Dashboard card expects.
      expect(anomalies.setOpenList).toHaveBeenLastCalledWith([a1, a2])
      ws.disconnectWs()
    } finally {
      vi.useRealTimers()
    }
  })

  it('keeps the shared list when a later page fails or never ends', async () => {
    vi.useFakeTimers()
    try {
      await loadWs({ liveMode: 'poll' })
      anomalies.setOpenList.mockClear()
      let calls = 0
      fetchMock.mockImplementation(async (url) => {
        if (!String(url).includes('/anomalies')) return jsonResponse({ active: false, queue: [] })
        calls++
        return calls === 2
          ? jsonResponse({}, false, 500)
          : jsonResponse({ anomalies: [{ id: calls }], next_cursor: 'more' })
      })
      ws.connectWs()
      await vi.advanceTimersByTimeAsync(2 * 15 * 2000)
      expect(calls).toBeGreaterThan(20)
      expect(anomalies.setOpenList).not.toHaveBeenCalled()
      ws.disconnectWs()
    } finally {
      vi.useRealTimers()
    }
  })

  it('reports anomaly changes a polling client gets no events for', async () => {
    vi.useFakeTimers()
    try {
      await loadWs({ liveMode: 'poll' })
      const seen = []
      ws.onWsMessage((m) => seen.push(m))
      const a1 = { id: 1, state: 'open', title: 'a', last_seen_at: '2026-01-02T00:00:00Z' }
      const a2 = { id: 2, state: 'open', title: 'b', last_seen_at: '2026-01-01T00:00:00Z' }
      const responses = [[a1, a2], [{ ...a1, title: 'changed' }, a2], [a2], [a2]]
      const anomalyUrls = []
      fetchMock.mockImplementation(async (url) => {
        const one = String(url).match(/\/anomalies\/(\d+)/)
        if (one) return jsonResponse({ id: Number(one[1]), state: 'resolved' })
        if (String(url).includes('/anomalies')) {
          anomalyUrls.push(url)
          const next = responses.shift()
          if (next === undefined) return jsonResponse({}, false, 500)
          return jsonResponse({ anomalies: next })
        }
        return jsonResponse({ active: false, queue: [] })
      })
      ws.connectWs()
      const window = async () => { await vi.advanceTimersByTimeAsync(15 * 2000) }
      const types = () => seen.filter((m) => m.type.startsWith('anomaly.')).map((m) => [m.type, m.data?.id])

      await window()
      expect(anomalyUrls[0]).toContain('state=open')
      expect(types()).toEqual([['anomaly.raised', 1], ['anomaly.raised', 2]])
      expect(anomalies.setOpenList).toHaveBeenLastCalledWith([a1, a2])

      seen.length = 0
      await window()
      expect(types()).toEqual([['anomaly.updated', 1]])

      seen.length = 0
      await window()
      // The real record, not a bulk event that would make listeners refetch.
      expect(types()).toEqual([['anomaly.updated', 1]])
      expect(seen.find((m) => m.type === 'anomaly.updated').data.state).toBe('resolved')

      seen.length = 0
      await window()
      expect(types()).toEqual([])

      await window() // a failed check changes nothing
      expect(types()).toEqual([])

      fetchMock.mockImplementation(async (url) => {
        if (String(url).includes('/anomalies')) throw new Error('offline')
        return jsonResponse({ active: false, queue: [] })
      })
      await window() // nor does an unreachable daemon
      expect(types()).toEqual([])
      ws.disconnectWs()
    } finally {
      vi.useRealTimers()
    }
  })

  it('polls /runner/status instead of opening a socket and emits reconciled messages', async () => {
    await loadWs({ liveMode: 'poll' })
    const seen = []
    ws.onWsMessage((m) => seen.push(m))
    fetchMock
      .mockResolvedValueOnce(jsonResponse({ active: true, job_id: 1, run_id: 2, queue: [] }))
      .mockResolvedValueOnce(jsonResponse({ active: false, queue: [] }))
    ws.connectWs()
    expect(FakeWebSocket.instances).toHaveLength(0)
    expect(ws.getWsStatus()).toBe('polling')
    await vi.advanceTimersByTimeAsync(0)
    expect(seen.some((m) => m.type === 'runner_status_snapshot')).toBe(true)
    await vi.advanceTimersByTimeAsync(2000)
    expect(seen.some((m) => m.type === 'job_run_completed' && m.run_id === 2)).toBe(true)
    expect(ws.getWsStatus()).toBe('polling')
  })

  it('a second connectWs while a poll is scheduled does not start a parallel loop', async () => {
    await loadWs({ liveMode: 'poll' })
    ws.connectWs()
    await vi.advanceTimersByTimeAsync(0)
    ws.connectWs()
    await vi.advanceTimersByTimeAsync(0)
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })

  it('reports disconnected on a failed poll and keeps polling', async () => {
    await loadWs({ liveMode: 'poll' })
    fetchMock.mockResolvedValueOnce(jsonResponse({}, false, 502))
    ws.connectWs()
    await vi.advanceTimersByTimeAsync(0)
    expect(ws.getWsStatus()).toBe('disconnected')
    await vi.advanceTimersByTimeAsync(2000)
    expect(fetchMock).toHaveBeenCalledTimes(2)
    expect(ws.getWsStatus()).toBe('polling')
  })

  it('stops polling after disconnectWs, even with a poll in flight', async () => {
    await loadWs({ liveMode: 'poll' })
    let resolveFetch
    fetchMock.mockImplementationOnce(() => new Promise((r) => { resolveFetch = r }))
    ws.connectWs()
    ws.disconnectWs()
    resolveFetch(jsonResponse({ active: false, queue: [] }))
    await vi.advanceTimersByTimeAsync(10000)
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })

  it('polls /storage in poll mode and emits storage_health and config_changed on changes (#729)', async () => {
    vi.useFakeTimers()
    try {
      await loadWs({ liveMode: 'poll' })
      const seen = []
      ws.onWsMessage((m) => seen.push(m))

      const unhealthy = {
        id: 1,
        name: 'NFS',
        last_health_check_status: 'failed',
        last_health_check_at: '2026-12-02T03:30:00Z',
        last_health_check_error: 'offline',
        breaker_state: 'open',
      }
      const healthy = {
        ...unhealthy,
        last_health_check_status: 'ok',
        last_health_check_at: '2026-12-02T04:00:00Z',
        last_health_check_error: '',
        breaker_state: 'closed',
      }
      const snapshots = [
        [unhealthy],
        [unhealthy],
        [healthy],
        [],
      ]
      fetchMock.mockImplementation(async (url) => {
        if (String(url).includes('/storage')) {
          const next = snapshots.shift()
          if (next === undefined) return jsonResponse({}, false, 500)
          return jsonResponse(next)
        }
        if (String(url).includes('/anomalies')) return jsonResponse({ anomalies: [] })
        if (String(url).includes('/mounts')) return jsonResponse([])
        return jsonResponse({ active: false, queue: [] })
      })

      ws.connectWs()
      const stepWindow = async () => { await vi.advanceTimersByTimeAsync(15 * 2000) }

      // First window seeds baseline without firing spurious reloads.
      await stepWindow()
      expect(seen.filter((m) => m.type === 'storage_health')).toEqual([])

      // Unchanged storage emits nothing.
      await stepWindow()
      expect(seen.filter((m) => m.type === 'storage_health')).toEqual([])

      // Changed health/breaker emits storage_health.
      await stepWindow()
      expect(seen.filter((m) => m.type === 'storage_health')).toEqual([
        {
          type: 'storage_health',
          storage_dest_id: 1,
          status: 'ok',
          error: '',
          last_health_check: '2026-12-02T04:00:00Z',
        },
      ])

      // Removed destination emits config_changed for storage.
      seen.length = 0
      await stepWindow()
      expect(seen.filter((m) => m.type === 'config_changed')).toEqual([
        { type: 'config_changed', entity: 'storage' },
      ])

      // Failed /storage poll is ignored gracefully.
      seen.length = 0
      await stepWindow()
      expect(seen.filter((m) => m.type === 'storage_health' || m.type === 'config_changed')).toEqual([])

      ws.disconnectWs()
    } finally {
      vi.useRealTimers()
    }
  })
})
