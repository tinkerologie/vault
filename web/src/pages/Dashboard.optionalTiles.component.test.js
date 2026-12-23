// Optional Dashboard tiles load their data lazily and must settle after one
// attempt, whatever the result (#990). A regression here freezes the browser
// tab, and this test process with it.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import { fireEvent } from '@testing-library/dom'

const LAYOUT_KEY = 'vault:dash:layout:v1'
const ALL_TILES = [
  'health', 'protected', 'nextrun', 'lastbackup', 'threetwoone', 'progress', 'activity', 'jobs', 'protection',
  'storageCombined', 'storagePerTarget', 'recovery', 'attention', 'successrate', 'anomalies', 'quickactions',
  'sizeTrend', 'calendar', 'savings', 'forecast', 'largest', 'retention', 'replicationStatus',
]

const state = vi.hoisted(() => ({ wsHandler: null }))
const api = vi.hoisted(() => ({
  health: vi.fn(),
  listJobs: vi.fn(),
  listStorage: vi.fn(),
  listContainers: vi.fn(),
  listVMs: vi.fn(),
  listFolders: vi.fn(),
  getNextRuns: vi.fn(),
  getHealthSummary: vi.fn(),
  getSettings: vi.fn(),
  getJobHistory: vi.fn(),
  getRunnerStatus: vi.fn(),
  getHistoryTrend: vi.fn(),
  dedupStats: vi.fn(),
  getCapacityTrajectory: vi.fn(),
  getRetentionPreview: vi.fn(),
}))

vi.mock('../lib/api.js', () => ({
  api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }),
  isReplicaMode: () => false,
}))
vi.mock('../lib/ws.svelte.js', () => ({
  onWsMessage: (cb) => {
    state.wsHandler = cb
    return () => { state.wsHandler = null }
  },
}))
vi.mock('../lib/router.svelte.js', () => ({ navigate: vi.fn() }))

import Dashboard from './Dashboard.svelte'

const GiB = 1024 ** 3
const plain = { id: 1, name: 'Local', type: 'local' }
const dedup = (id) => ({ id, name: `Dedup ${id}`, type: 'local', dedup_enabled: true })
const probed = (id) => ({ id, name: `Disk ${id}`, type: 'local', capacity: { total_bytes: 100 * GiB, free_bytes: 50 * GiB, used_bytes: 50 * GiB } })
const samples = (...free) => ({
  samples: free.map((free_bytes, i) => ({ sampled_at: `2026-12-0${i + 1}T00:00:00Z`, free_bytes, total_bytes: 100 * GiB })),
})
const persist = (...order) => localStorage.setItem(LAYOUT_KEY, JSON.stringify({ order, spans: {} }))

// Nothing signals that no further request is coming, so wait long enough for a
// loop that costs one request per macrotask to show up.
const settle = () => new Promise((resolve) => setTimeout(resolve, 60))

async function renderDashboard() {
  render(Dashboard)
  await screen.findAllByRole('button', { name: /Customize/ })
}

describe('Dashboard optional tiles (#990)', () => {
  beforeEach(() => {
    vi.resetAllMocks()
    localStorage.clear()
    api.health.mockResolvedValue({ status: 'ok', version: '2026.12.01' })
    api.listJobs.mockResolvedValue([{ id: 1, name: 'Nightly', enabled: true, storage_dest_id: 1 }])
    api.listStorage.mockResolvedValue([plain])
    for (const list of [api.listContainers, api.listVMs, api.listFolders]) list.mockResolvedValue({ available: true, items: [] })
    api.getNextRuns.mockResolvedValue({})
    api.getHealthSummary.mockResolvedValue(null)
    api.getSettings.mockResolvedValue({})
    api.getJobHistory.mockResolvedValue([])
    api.getRunnerStatus.mockResolvedValue({ active: false, queue: [] })
    api.getHistoryTrend.mockResolvedValue({ points: [] })
    globalThis.ResizeObserver = class {
      observe() {}
      unobserve() {}
      disconnect() {}
    }
  })

  afterEach(() => {
    delete globalThis.ResizeObserver
    localStorage.clear()
  })

  it('renders every catalog tile from a saved layout when no Destination matches', async () => {
    persist(...ALL_TILES)
    await renderDashboard()
    expect(await screen.findByText('Not filling / not enough samples')).toBeTruthy()
    // Dedup & compression is hidden without a Deduplicated Destination, except here.
    await fireEvent.click(screen.getAllByRole('button', { name: /Customize/ })[0])
    expect(await screen.findByText('No deduplicated data yet')).toBeTruthy()
    await settle()
    expect(api.getHistoryTrend).toHaveBeenCalledTimes(1)
    expect(api.dedupStats).not.toHaveBeenCalled()
    expect(api.getCapacityTrajectory).not.toHaveBeenCalled()
  })

  it('adds the savings and forecast tiles in Customize mode', async () => {
    await renderDashboard()
    await fireEvent.click(screen.getAllByRole('button', { name: /Customize/ })[0])
    await fireEvent.click(screen.getByRole('button', { name: /Dedup & compression/ }))
    expect(await screen.findByText('No deduplicated data yet')).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: /Storage forecast/ }))
    expect(await screen.findByText('Not filling / not enough samples')).toBeTruthy()
  })

  it('asks each Deduplicated Destination once when nothing is stored yet', async () => {
    persist('savings')
    api.listStorage.mockResolvedValue([dedup(1), dedup(2), plain])
    api.dedupStats.mockResolvedValue({ logical_bytes: 0, physical_bytes: 0 })
    await renderDashboard()
    expect(await screen.findByText('No deduplicated data yet')).toBeTruthy()
    await settle()
    expect(api.dedupStats.mock.calls).toEqual([[1], [2]])
  })

  it.each([
    ['too few samples', samples(50 * GiB)],
    ['usage that is not growing', samples(50 * GiB, 60 * GiB)],
  ])('asks each probed Destination once with %s', async (_name, trajectory) => {
    persist('forecast')
    api.listStorage.mockResolvedValue([probed(1), probed(2)])
    api.getCapacityTrajectory.mockResolvedValue(trajectory)
    await renderDashboard()
    expect(await screen.findByText('Not filling / not enough samples')).toBeTruthy()
    await settle()
    expect(api.getCapacityTrajectory.mock.calls).toEqual([[1], [2]])
  })

  it('waits for the Destinations before it fills saved savings and forecast tiles', async () => {
    persist('savings', 'forecast')
    api.listStorage.mockImplementation(async () => {
      await settle()
      return [dedup(1), probed(2)]
    })
    api.dedupStats.mockResolvedValue({ logical_bytes: 40 * GiB, physical_bytes: 10 * GiB })
    api.getCapacityTrajectory.mockResolvedValue(samples(60 * GiB, 50 * GiB))
    await renderDashboard()
    expect(await screen.findByText('4.0×')).toBeTruthy()
    expect(await screen.findByText('until Disk 2 is full')).toBeTruthy()
    expect(api.dedupStats).toHaveBeenCalledTimes(1)
    expect(api.getCapacityTrajectory).toHaveBeenCalledTimes(1)
  })

  it('fills the savings tile when the first Deduplicated Destination appears later', async () => {
    persist('savings')
    await renderDashboard()
    api.listStorage.mockResolvedValue([plain, dedup(2)])
    api.dedupStats.mockResolvedValue({ logical_bytes: 30, physical_bytes: 10 })
    state.wsHandler({ type: 'config_changed' })
    expect(await screen.findByText('3.0×', {}, { timeout: 2000 })).toBeTruthy()
  })

  it('refreshes empty savings, forecast and trend tiles when the Dashboard reloads', async () => {
    persist('savings', 'forecast', 'sizeTrend')
    api.listStorage.mockResolvedValue([dedup(1), probed(2)])
    api.dedupStats.mockResolvedValue({ logical_bytes: 0, physical_bytes: 0 })
    api.getCapacityTrajectory.mockResolvedValue(samples(50 * GiB))
    await renderDashboard()
    expect(await screen.findByText('No deduplicated data yet')).toBeTruthy()
    api.dedupStats.mockResolvedValue({ logical_bytes: 30, physical_bytes: 10 })
    api.getCapacityTrajectory.mockResolvedValue(samples(60 * GiB, 50 * GiB))
    state.wsHandler({ type: 'config_changed' })
    expect(await screen.findByText('3.0×', {}, { timeout: 2000 })).toBeTruthy()
    expect(await screen.findByText('until Disk 2 is full')).toBeTruthy()
    await settle()
    for (const load of [api.dedupStats, api.getCapacityTrajectory, api.getHistoryTrend]) expect(load).toHaveBeenCalledTimes(2)
  })

  it('replaces old savings and forecast figures when a refresh fails or their Destinations are gone', async () => {
    persist('savings', 'forecast')
    api.listStorage.mockResolvedValue([dedup(1), probed(2)])
    api.dedupStats.mockResolvedValue({ logical_bytes: 30, physical_bytes: 10 })
    api.getCapacityTrajectory.mockResolvedValue(samples(60 * GiB, 50 * GiB))
    await renderDashboard()
    expect(await screen.findByText('3.0×')).toBeTruthy()
    expect(await screen.findByText('until Disk 2 is full')).toBeTruthy()

    api.dedupStats.mockRejectedValue(new Error('boom'))
    api.getCapacityTrajectory.mockRejectedValue(new Error('boom'))
    state.wsHandler({ type: 'config_changed' })
    expect(await screen.findByText("Couldn't load dedup savings", {}, { timeout: 2000 })).toBeTruthy()
    expect(await screen.findByText("Couldn't load the storage forecast")).toBeTruthy()
    expect(screen.queryByText('until Disk 2 is full')).toBeNull()

    api.listStorage.mockResolvedValue([plain])
    state.wsHandler({ type: 'config_changed' })
    expect(await screen.findByText('Not filling / not enough samples', {}, { timeout: 2000 })).toBeTruthy()
  })

  it.each([['null', null], ['an empty list', { points: [] }]])('asks for the trend once when it is %s', async (_name, payload) => {
    persist('sizeTrend', 'calendar')
    api.getHistoryTrend.mockResolvedValue(payload)
    await renderDashboard()
    expect(await screen.findByText('Not enough history yet')).toBeTruthy()
    expect(await screen.findByText('No history yet')).toBeTruthy()
    await settle()
    expect(api.getHistoryTrend).toHaveBeenCalledTimes(1)
  })

  it.each([
    ['sizeTrend', "Couldn't load the size trend", api.getHistoryTrend, { points: [] }, 'Not enough history yet'],
    ['savings', "Couldn't load dedup savings", api.dedupStats, { logical_bytes: 30, physical_bytes: 10 }, '3.0×'],
    ['forecast', "Couldn't load the storage forecast", api.getCapacityTrajectory, samples(60 * GiB, 50 * GiB), 'until Disk 2 is full'],
    ['retention', "Couldn't load retention", api.getRetentionPreview, { would_delete: [1, 2], total_restore_points: 5 }, /of 5 restore points/],
  ])('Retry on a failed %s tile makes one fresh request', async (tile, title, load, payload, loaded) => {
    persist(tile)
    api.listJobs.mockResolvedValue([{ id: 1, name: 'Nightly', enabled: true, storage_dest_id: 1, keep_latest: 3 }])
    api.listStorage.mockResolvedValue([dedup(1), probed(2)])
    load.mockRejectedValue(new Error('boom'))
    await renderDashboard()
    await screen.findByText(title)
    await settle()
    const before = load.mock.calls.length

    load.mockResolvedValue(payload)
    await fireEvent.click(screen.getByRole('button', { name: /Retry/ }))
    expect(await screen.findByText(loaded)).toBeTruthy()
    await settle()
    expect(screen.queryByText(title)).toBeNull()
    expect(load).toHaveBeenCalledTimes(before + 1)
  })

  it('drops retention counts that a Dashboard reload overtook', async () => {
    persist('retention')
    api.listJobs.mockResolvedValue([{ id: 1, name: 'Nightly', enabled: true, storage_dest_id: 1, keep_latest: 3 }])
    let answerFirst
    api.getRetentionPreview
      .mockReturnValueOnce(new Promise((resolve) => { answerFirst = resolve }))
      .mockResolvedValue({ would_delete: [1], total_restore_points: 6 })
    await renderDashboard()
    await vi.waitFor(() => expect(api.getRetentionPreview).toHaveBeenCalledTimes(1))
    state.wsHandler({ type: 'config_changed' })
    await vi.waitFor(() => expect(api.health).toHaveBeenCalledTimes(2), { timeout: 2000 })
    await settle()
    answerFirst({ would_delete: [], total_restore_points: 5 })
    expect(await screen.findByText(/of 6 restore points/)).toBeTruthy()
    expect(api.getRetentionPreview).toHaveBeenCalledTimes(2)
  })

  it('refreshes the retention counts when the Dashboard reloads', async () => {
    persist('retention')
    api.listJobs.mockResolvedValue([{ id: 1, name: 'Nightly', enabled: true, storage_dest_id: 1, keep_latest: 3 }])
    api.getRetentionPreview.mockResolvedValue({ would_delete: [], total_restore_points: 5 })
    await renderDashboard()
    expect(await screen.findByText(/of 5 restore points/)).toBeTruthy()

    api.getRetentionPreview.mockResolvedValue({ would_delete: [1], total_restore_points: 6 })
    state.wsHandler({ type: 'config_changed' })
    expect(await screen.findByText(/of 6 restore points/, {}, { timeout: 2000 })).toBeTruthy()
  })
})
