// Dashboard Quick actions: Run all backups asks first (#1066).
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/svelte'
import { fireEvent } from '@testing-library/dom'

const state = vi.hoisted(() => ({
  wsHandler: null,
}))

const api = vi.hoisted(() => ({
  health: vi.fn(async () => ({ status: 'ok', version: '2026.12.01' })),
  listJobs: vi.fn(async () => [
    { id: 1, name: 'Nightly', enabled: true, compression: 'zstd', storage_dest_id: 1 },
    { id: 2, name: 'Paused', enabled: false, compression: 'none', storage_dest_id: 1 },
    { id: 3, name: 'Legacy', enabled: true, compression: '', storage_dest_id: 1 },
  ]),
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

describe('Run all backups (#1066)', () => {
  beforeEach(() => {
    // Quick actions is an optional tile.
    localStorage.setItem('vault:dash:layout:v1', JSON.stringify({ order: ['quickactions'], spans: {} }))
    api.runJob = vi.fn(async () => ({}))
    globalThis.ResizeObserver = class {
      observe() {}
      unobserve() {}
      disconnect() {}
    }
  })

  afterEach(() => {
    localStorage.clear()
    delete globalThis.ResizeObserver
  })

  const ask = async () => {
    render(Dashboard)
    const button = await screen.findByRole('button', { name: 'Run all backups' })
    await waitFor(() => expect(button.disabled).toBe(false))
    await fireEvent.click(button)
    return screen.findByRole('dialog', { name: 'Run all backups now?' })
  }

  it('names the enabled Jobs, focuses Cancel and starts nothing yet', async () => {
    const dialog = await ask()
    expect(within(dialog).getByText('2 enabled Jobs')).toBeTruthy()
    expect(within(dialog).getByText('Nightly, Legacy')).toBeTruthy()
    const cancel = within(dialog).getByRole('button', { name: 'Cancel' })
    expect(document.activeElement).toBe(cancel)
    await fireEvent.click(cancel)
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    expect(api.runJob).not.toHaveBeenCalled()
  })

  it('starts each enabled Job once when confirmed', async () => {
    const dialog = await ask()
    const confirm = within(dialog).getByRole('button', { name: 'Run all' })
    await fireEvent.click(confirm)
    await fireEvent.click(confirm)
    await screen.findByText('Started 2 enabled jobs')
    expect(api.runJob.mock.calls).toEqual([[1], [3]])
    expect(screen.queryByRole('dialog')).toBeNull()
  })

  it('says how many Jobs did not start', async () => {
    api.runJob.mockRejectedValueOnce(new Error('busy'))
    const dialog = await ask()
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Run all' }))
    expect(await screen.findByText('Started 1 of 2 jobs · 1 failed')).toBeTruthy()
  })
})
