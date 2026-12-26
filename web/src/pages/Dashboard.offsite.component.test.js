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
  getRecentRuns: vi.fn(async () => [{ id: 10, job_id: 1, status: 'completed', run_type: 'backup', started_at: '2026-12-01T02:00:00Z', size_bytes: 100 }]),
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

describe('Dashboard 3-2-1 settings during a refresh (#1063)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.getHealthSummary.mockResolvedValue({ ...localOnly, no_offsite_copy: false })
    api.getSettings.mockResolvedValue({})
    globalThis.ResizeObserver = class {
      observe() {}
      unobserve() {}
      disconnect() {}
    }
  })
  afterEach(() => {
    delete globalThis.ResizeObserver
    api.getSettings.mockResolvedValue({})
  })

  const hideButton = () => screen.queryByRole('button', { name: 'Hide 3-2-1 Backup Rule' })
  async function refresh() {
    const reads = api.getSettings.mock.calls.length
    state.wsHandler({ type: 'config_changed' })
    await vi.waitFor(() => expect(api.getSettings.mock.calls.length).toBeGreaterThan(reads), { timeout: 4000 })
  }

  it('keeps the tile hidden when an older refresh ends after the change', async () => {
    render(Dashboard)
    await vi.waitFor(() => expect(hideButton()).toBeTruthy())
    let answer
    api.getSettings.mockReturnValueOnce(new Promise((resolve) => { answer = resolve }))
    await refresh()
    await fireEvent.click(hideButton())
    await vi.waitFor(() => expect(hideButton()).toBeNull())
    const runReads = api.getRecentRuns.mock.calls.length
    answer({ backup_rule_enabled: 'true' })
    await vi.waitFor(() => expect(api.getRecentRuns.mock.calls.length).toBeGreaterThan(runReads))
    expect(hideButton()).toBeNull()
  })

  it('keeps the tile hidden when a refresh cannot read the settings', async () => {
    api.getSettings.mockResolvedValueOnce({ backup_rule_enabled: 'false' }).mockRejectedValue(new Error('offline'))
    render(Dashboard)
    await vi.waitFor(() => expect(api.getRecentRuns).toHaveBeenCalled())
    const runReads = api.getRecentRuns.mock.calls.length
    await refresh()
    await vi.waitFor(() => expect(api.getRecentRuns.mock.calls.length).toBeGreaterThan(runReads))
    expect(hideButton()).toBeNull()
  })

  it('shows the tile again when hiding it fails', async () => {
    render(Dashboard)
    await vi.waitFor(() => expect(hideButton()).toBeTruthy())
    api.updateSettings.mockRejectedValueOnce(new Error('disk full'))
    await fireEvent.click(hideButton())
    expect(await screen.findByText('disk full')).toBeTruthy()
    expect(hideButton()).toBeTruthy()
  })
})
