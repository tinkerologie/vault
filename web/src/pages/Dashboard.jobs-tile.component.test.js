// Dashboard Backup jobs tile: Run Now on a disabled Job, compression label (#934).
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'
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
  getJobHistory: vi.fn(async (jobId) => jobId !== 1 ? [] : [{ id: 10, job_id: 1, status: 'completed', run_type: 'backup', started_at: '2026-12-01T02:00:00Z', size_bytes: 100 }]),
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

const HINT = 'Runs once; the schedule stays off'

describe('Dashboard Backup jobs tile (#934)', () => {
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

  it('explains Run Now on a disabled Job with a tooltip and accessible description', async () => {
    render(Dashboard)
    const paused = await screen.findByRole('button', { name: 'Run Now: Paused' })
    expect(paused.getAttribute('title')).toBe(HINT)
    expect(paused.disabled).toBe(false)
    const ids = paused.getAttribute('aria-describedby')?.split(' ') ?? []
    expect(ids.map(id => document.getElementById(id)?.textContent.trim())).toEqual([HINT])
  })

  it('runs a disabled Job once when Run Now is pressed', async () => {
    api.runJob = vi.fn(async () => ({}))
    render(Dashboard)
    await fireEvent.click(await screen.findByRole('button', { name: 'Run Now: Paused' }))
    await vi.waitFor(() => expect(api.runJob).toHaveBeenCalledWith(2))
    delete api.runJob
  })

  it('gives an enabled Job no disabled-Job hint', async () => {
    render(Dashboard)
    const nightly = await screen.findByRole('button', { name: 'Run Now: Nightly' })
    expect(nightly.getAttribute('title')).toBeNull()
    expect(nightly.getAttribute('aria-describedby')).toBeNull()
  })

  it('reads compression none or unset as "No compression"', async () => {
    render(Dashboard)
    await screen.findByRole('button', { name: 'Run Now: Paused' })
    const meta = (name) => screen.getByText(name, { selector: '[data-job-name]' }).nextElementSibling.textContent
    expect(meta('Paused')).toBe('Disabled · No compression')
    expect(meta('Legacy')).toBe('Enabled · No compression')
    expect(meta('Nightly')).toBe('Enabled · zstd')
    expect(screen.queryByText(/· none$/)).toBeNull()
  })
})
