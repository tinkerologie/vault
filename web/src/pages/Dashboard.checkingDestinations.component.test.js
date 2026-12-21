// The Dashboard shows a Backup Run that is checking its Destinations before
// it is recorded (#961), with its job name and the checking message.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'

const api = vi.hoisted(() => ({
  health: vi.fn(async () => ({ status: 'ok', version: '2026.12.01' })),
  listJobs: vi.fn(async () => [{ id: 101, name: 'Nightly NAS', enabled: true, storage_dest_id: 10 }]),
  listStorage: vi.fn(async () => [{ id: 10, name: 'RTC NAS', type: 'smb' }]),
  getHealthSummary: vi.fn(async () => ({ health_score: 100, protected_items: 0, total_items: 0, protected_keys: [], pending_keys: [] })),
  getRunnerStatus: vi.fn(),
}))

vi.mock('../lib/api.js', () => ({
  api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }),
  isReplicaMode: () => false,
}))
vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: () => () => {} }))
vi.mock('../lib/router.svelte.js', () => ({ navigate: vi.fn() }))

import Dashboard from './Dashboard.svelte'
import { clearActiveRun, CHECKING_DESTINATIONS_MESSAGE } from '../lib/progress.svelte.js'

beforeEach(() => {
  globalThis.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} }
  api.getRunnerStatus.mockResolvedValue({
    active: true, job_id: 101, job_name: 'Nightly NAS', run_type: 'backup',
    phase: 'checking_destinations', started_at: new Date().toISOString(), queue: [],
  })
})

afterEach(() => {
  clearActiveRun()
  delete globalThis.ResizeObserver
})

describe('Dashboard — run checking its Destinations (#961)', () => {
  it('shows the run and the checking message', async () => {
    render(Dashboard)
    expect(await screen.findByText(CHECKING_DESTINATIONS_MESSAGE)).toBeTruthy()
    expect(screen.getAllByText(/Nightly NAS/).length).toBeGreaterThan(0)
  })
})
