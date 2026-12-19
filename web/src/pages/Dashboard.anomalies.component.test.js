// Open critical anomalies reach the Dashboard status banner, however old (#889).
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'

const state = vi.hoisted(() => ({
  wsHandler: null,
}))

const api = vi.hoisted(() => ({
  health: vi.fn(async () => ({ status: 'ok', version: '2026.12.01' })),
  listJobs: vi.fn(async () => [{ id: 1, name: 'Nightly', enabled: true, storage_dest_id: 1 }]),
  listContainers: vi.fn(async () => ({ available: true, items: [] })),
  listVMs: vi.fn(async () => ({ available: true, items: [] })),
  listFolders: vi.fn(async () => ({ available: true, items: [] })),
  getNextRuns: vi.fn(async () => ({})),
  getHealthSummary: vi.fn(async () => ({
    health_score: 100,
    protected_items: 1,
    total_items: 1,
    protected_keys: ['folder:/mnt/user/data'],
    pending_keys: [],
    recent_success: 1,
    recent_failed: 0,
    recent_partial: 0,
    recent_skipped: 0,
    recent_cancelled: 0,
    last_success_at: '2026-12-01T02:00:00Z',
  })),
  listReplicationSources: vi.fn(async () => []),
  getSettings: vi.fn(async () => ({})),
  updateSettings: vi.fn(async () => ({})),
  listStorage: vi.fn(async () => [{ id: 1, name: 'Local', type: 'local', offsite: false }]),
  getJobHistory: vi.fn(async () => [{ id: 10, job_id: 1, status: 'completed', run_type: 'backup', started_at: '2026-12-01T02:00:00Z', size_bytes: 100 }]),
  getRunnerStatus: vi.fn(async () => ({ active: false, queue: [] })),
  listRetentionPreview: vi.fn(async () => ({ jobs: [] })),
  listActivity: vi.fn(async () => []),
  getHistoryTrend: vi.fn(async () => []),
  listAnomalies: vi.fn(async () => ({ anomalies: [], next_cursor: '' })),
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

const flags = vi.hoisted(() => ({ anomalies: true }))
vi.mock('../lib/settings.svelte.js', async (importOriginal) => ({
  ...(await importOriginal()),
  getAnomalyEnabled: () => flags.anomalies,
}))

vi.mock('../lib/router.svelte.js', () => ({
  navigate: vi.fn(),
}))

import Dashboard from './Dashboard.svelte'
import { handleBulkResolved, setOpenList } from '../lib/anomalies.svelte.js'

const anomaly = (id, severity, lastSeen = '2025-10-01T00:00:00Z') => ({
  id, severity, state: 'open', detector: 'duration_drift', summary: `anomaly ${id}`,
  scope_kind: 'job', scope_id: 1, first_seen_at: lastSeen, last_seen_at: lastSeen,
})

describe('Dashboard open critical anomalies (#889)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    flags.anomalies = true
    setOpenList([])
    globalThis.ResizeObserver = class {
      observe() {}
      unobserve() {}
      disconnect() {}
    }
  })

  afterEach(() => {
    delete globalThis.ResizeObserver
  })

  it('lists open anomalies without a time window and names the critical ones in the banner', async () => {
    api.listAnomalies.mockResolvedValue({ anomalies: [anomaly(1, 'critical'), anomaly(2, 'critical'), anomaly(3, 'warning')], next_cursor: '' })
    render(Dashboard)
    expect(await screen.findByText(/2 critical anomalies open/)).toBeTruthy()
    expect(api.listAnomalies).toHaveBeenCalledWith(expect.not.objectContaining({ since: expect.anything() }))
    expect(screen.getByText(/Needs attention · 2 critical anomalies/)).toBeTruthy()
    const link = screen.getByRole('link', { name: 'Review anomalies' })
    expect(link.getAttribute('href')).toBe('#/anomalies?severity=critical')
  })

  it('counts a critical anomaly behind a full page of newer ones', async () => {
    const newer = Array.from({ length: 500 }, (_, i) => anomaly(1000 - i, 'warning', '2026-12-01T00:00:00Z'))
    api.listAnomalies
      .mockResolvedValueOnce({ anomalies: newer, next_cursor: 'p2' })
      .mockResolvedValueOnce({ anomalies: [anomaly(7, 'critical')], next_cursor: '' })
    render(Dashboard)
    expect(await screen.findByText(/1 critical anomaly open/)).toBeTruthy()
    expect(api.listAnomalies).toHaveBeenLastCalledWith(expect.objectContaining({ order: 'id', cursor: 'p2' }))
  })

  it('reads a failed anomaly load as unavailable, not healthy', async () => {
    api.listAnomalies.mockRejectedValue(new Error('offline'))
    render(Dashboard)
    expect(await screen.findByText('Backup health unavailable')).toBeTruthy()
    expect(screen.queryByText('Backups healthy')).toBeNull()
  })

  it('stays healthy with only warning anomalies', async () => {
    api.listAnomalies.mockResolvedValue({ anomalies: [anomaly(3, 'warning')], next_cursor: '' })
    render(Dashboard)
    expect(await screen.findByText('Backups healthy')).toBeTruthy()
    expect(screen.queryByText(/critical anomal/)).toBeNull()
  })

  it('ignores anomalies when detection is off', async () => {
    flags.anomalies = false
    setOpenList([anomaly(1, 'critical')])
    render(Dashboard)
    expect(await screen.findByText('Backups healthy')).toBeTruthy()
    expect(screen.queryByText(/critical anomal/)).toBeNull()
    expect(api.listAnomalies).not.toHaveBeenCalled()
  })

  it('drops a critical anomaly a trend pass resolved, live (#943)', async () => {
    api.listAnomalies.mockResolvedValue({ anomalies: [anomaly(1, 'critical')], next_cursor: '' })
    render(Dashboard)
    expect(await screen.findByText(/1 critical anomaly open/)).toBeTruthy()

    api.listAnomalies.mockResolvedValue({ anomalies: [], next_cursor: '' })
    await handleBulkResolved({ destination_id: 1, count: 1 })

    expect(await screen.findByText('Backups healthy')).toBeTruthy()
    expect(screen.queryByText(/critical anomal/)).toBeNull()
  })
})
