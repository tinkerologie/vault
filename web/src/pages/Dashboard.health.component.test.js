// Dashboard live storage_health reload (#729).
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'

const state = vi.hoisted(() => ({
  wsHandler: null,
}))

const api = vi.hoisted(() => ({
  health: vi.fn(async () => ({ status: 'ok', version: '2026.12.01' })),
  listJobs: vi.fn(async () => [{ id: 1, name: 'Nightly', enabled: true, storage_dest_id: 1 }]),
  listStorage: vi.fn(),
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
  getJobHistory: vi.fn(async () => [{ id: 10, job_id: 1, status: 'completed', run_type: 'backup', started_at: '2026-12-01T02:00:00Z', size_bytes: 100 }]),
  getRunnerStatus: vi.fn(async () => ({ active: false, queue: [] })),
  listRetentionPreview: vi.fn(async () => ({ jobs: [] })),
  listActivity: vi.fn(async () => []),
  getHistoryTrend: vi.fn(async () => []),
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

vi.mock('../lib/router.svelte.js', () => ({
  navigate: vi.fn(),
}))

import Dashboard from './Dashboard.svelte'

describe('Dashboard storage_health live reload (#729)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    state.wsHandler = null
    globalThis.ResizeObserver = class {
      observe() {}
      unobserve() {}
      disconnect() {}
    }
  })

  afterEach(() => {
    delete globalThis.ResizeObserver
  })

  it('reloads Dashboard and clears the unhealthy storage banner when storage_health arrives', async () => {
    api.listStorage
      .mockResolvedValueOnce([{ id: 1, name: 'NFS Array', last_health_check_status: 'failed', breaker_state: 'closed' }])
      .mockResolvedValueOnce([{ id: 1, name: 'NFS Array', last_health_check_status: 'ok', breaker_state: 'closed' }])

    render(Dashboard)
    expect(await screen.findByText(/Storage "NFS Array" is unhealthy/)).toBeTruthy()
    expect(state.wsHandler).toBeTypeOf('function')

    state.wsHandler({ type: 'storage_health', storage_dest_id: 1, status: 'ok', error: '' })

    await vi.waitFor(() => expect(api.listStorage).toHaveBeenCalledTimes(2))
    await vi.waitFor(() => expect(screen.queryByText(/Storage "NFS Array" is unhealthy/)).toBeNull())
    expect(await screen.findByText('Backups healthy')).toBeTruthy()
  })
})
