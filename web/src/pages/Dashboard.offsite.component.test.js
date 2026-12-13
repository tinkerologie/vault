// Dashboard No Offsite Copy warning (#785).
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import { fireEvent } from '@testing-library/dom'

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

const localOnly = {
  health_score: 100, protected_items: 1, total_items: 1,
  protected_keys: ['folder:/mnt/user/data'], pending_keys: [],
  recent_success: 1, recent_failed: 0, recent_partial: 0, recent_skipped: 0, recent_cancelled: 0,
  last_success_at: '2026-12-01T02:00:00Z',
  no_offsite_copy: true,
  offsite_copy: { retained_restore_points: 2, offsite_restore_points: 0, acknowledged: false, read_only: false, no_offsite_copy: true },
}

describe('Dashboard No Offsite Copy warning (#785)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    globalThis.ResizeObserver = class {
      observe() {}
      unobserve() {}
      disconnect() {}
    }
  })

  afterEach(() => {
    delete globalThis.ResizeObserver
  })

  it('shows the warning and clears it once acknowledged', async () => {
    api.getHealthSummary
      .mockResolvedValueOnce(localOnly)
      .mockResolvedValue({ ...localOnly, no_offsite_copy: false, offsite_copy: { ...localOnly.offsite_copy, acknowledged: true, no_offsite_copy: false } })

    render(Dashboard)
    expect(await screen.findByRole('heading', { name: 'No offsite copy' })).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: /copied offsite outside Vault/ }))
    expect(api.updateSettings).toHaveBeenCalledWith({ offsite_copy_acknowledged: 'true' })
    await vi.waitFor(() => expect(screen.queryByRole('heading', { name: 'No offsite copy' })).toBeNull())
  })

  it('stays quiet when the summary has no warning', async () => {
    api.getHealthSummary.mockResolvedValue({ ...localOnly, no_offsite_copy: false })
    render(Dashboard)
    await vi.waitFor(() => expect(api.getHealthSummary).toHaveBeenCalled())
    expect(screen.queryByRole('heading', { name: 'No offsite copy' })).toBeNull()
  })
})
