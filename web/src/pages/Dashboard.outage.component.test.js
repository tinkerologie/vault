// Dashboard daemon outage and first run (#885): an unreachable daemon gets one
// plain-language surface with Retry, and the first-run Dashboard has one <h1>
// and one setup call to action.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import { fireEvent } from '@testing-library/dom'

const SUMMARY = {
  health_score: 100, protected_items: 1, total_items: 1, protected_keys: ['folder:/mnt/user/data'], pending_keys: [],
  recent_success: 1, recent_failed: 0, recent_partial: 0, recent_skipped: 0, recent_cancelled: 0, last_success_at: '2026-12-01T02:00:00Z',
}

const api = vi.hoisted(() => ({
  health: vi.fn(),
  listJobs: vi.fn(),
  listStorage: vi.fn(),
  listContainers: vi.fn(async () => ({ available: true, items: [] })),
  listVMs: vi.fn(async () => ({ available: true, items: [] })),
  listFolders: vi.fn(async () => ({ available: true, items: [] })),
  getNextRuns: vi.fn(async () => ({})),
  getHealthSummary: vi.fn(),
  listReplicationSources: vi.fn(async () => []),
  getSettings: vi.fn(async () => ({})),
  getJobHistory: vi.fn(async () => []),
  getRunnerStatus: vi.fn(async () => ({ active: false, queue: [] })),
}))

vi.mock('../lib/api.js', () => ({
  api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }),
  isReplicaMode: () => false,
}))
vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: () => () => {} }))
vi.mock('../lib/router.svelte.js', () => ({ navigate: vi.fn() }))

import Dashboard from './Dashboard.svelte'
import { markUnreachable } from '../lib/daemon-outage.js'

const httpError = (status, message) => Object.assign(new Error(message), { status })

function configured() {
  api.health.mockResolvedValue({ status: 'ok', version: '2026.12.01' })
  api.listJobs.mockResolvedValue([{ id: 1, name: 'Nightly', enabled: true, storage_dest_id: 1 }])
  api.listStorage.mockResolvedValue([{ id: 1, name: 'Array', type: 'local' }])
  api.getHealthSummary.mockResolvedValue(SUMMARY)
}

beforeEach(() => {
  vi.resetAllMocks()
  api.listContainers.mockResolvedValue({ available: true, items: [] })
  api.listVMs.mockResolvedValue({ available: true, items: [] })
  api.listFolders.mockResolvedValue({ available: true, items: [] })
  api.getNextRuns.mockResolvedValue({})
  api.listReplicationSources.mockResolvedValue([])
  api.getSettings.mockResolvedValue({})
  api.getJobHistory.mockResolvedValue([])
  api.getRunnerStatus.mockResolvedValue({ active: false, queue: [] })
  globalThis.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} }
})

afterEach(() => {
  delete globalThis.ResizeObserver
})

describe('Dashboard daemon outage (#885)', () => {
  it.each([
    ['the Unraid proxy 502', () => httpError(502, 'vault daemon unavailable')],
    ['a bare 502', () => httpError(502, 'HTTP 502')],
    ['a network failure', () => markUnreachable(new TypeError('Failed to fetch'))],
  ])('shows one plain-language surface for %s, with Retry', async (_name, makeError) => {
    configured()
    api.health.mockRejectedValue(makeError())
    api.listJobs.mockRejectedValue(makeError())
    api.listStorage.mockRejectedValue(makeError())
    api.getHealthSummary.mockRejectedValue(makeError())

    const { container } = render(Dashboard)
    const outage = await screen.findByRole('region', { name: "Vault's service isn't responding" })
    expect(outage.textContent).toMatch(/Settings → Utilities → Vault/)
    expect(outage.textContent).toMatch(/restart/i)
    expect(container.textContent).not.toMatch(/HTTP 502/)
    expect(container.textContent).not.toMatch(/vault daemon unavailable|Failed to fetch/)
    expect(screen.queryByRole('link', { name: 'Open Logs' })).toBeNull()
    expect(screen.queryByRole('region', { name: 'Backup status' })).toBeNull()
    expect(container.querySelectorAll('[data-load-error]')).toHaveLength(0)
    expect(screen.getAllByRole('button', { name: 'Retry' })).toHaveLength(1)
  })

  it('Retry reloads and clears the outage once the daemon answers', async () => {
    configured()
    api.health.mockRejectedValueOnce(httpError(502, 'vault daemon unavailable'))
    render(Dashboard)
    await screen.findByRole('region', { name: "Vault's service isn't responding" })

    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    expect(await screen.findByRole('region', { name: 'Backup status' })).toBeTruthy()
    expect(screen.queryByRole('region', { name: "Vault's service isn't responding" })).toBeNull()
  })

  it('leaves an error the daemon returned to the ordinary load error', async () => {
    configured()
    api.listJobs.mockRejectedValue(httpError(500, 'database is locked'))
    render(Dashboard)
    expect(await screen.findByText("Couldn't load the dashboard")).toBeTruthy()
    expect(screen.getByText('database is locked')).toBeTruthy()
    expect(screen.queryByRole('region', { name: "Vault's service isn't responding" })).toBeNull()
  })

  it('leaves a TypeError thrown by page code to the ordinary load error', async () => {
    configured()
    // A null discovery response makes the Dashboard's own load code throw a
    // TypeError; that is a bug to report, not a daemon outage.
    api.listContainers.mockResolvedValueOnce(null)
    render(Dashboard)
    expect(await screen.findByText("Couldn't load the dashboard")).toBeTruthy()
    expect(screen.queryByRole('region', { name: "Vault's service isn't responding" })).toBeNull()
  })
})

describe('Dashboard first run (#885)', () => {
  it('renders one <h1> and one setup call to action', async () => {
    configured()
    api.listJobs.mockResolvedValue([])
    api.listStorage.mockResolvedValue([])
    render(Dashboard)
    expect(await screen.findByRole('heading', { name: 'Welcome to Vault', level: 2 })).toBeTruthy()
    expect(screen.getAllByRole('heading', { level: 1 }).map((h) => h.textContent)).toEqual(['Dashboard'])
    expect(screen.queryByRole('region', { name: 'Backup status' })).toBeNull()
    expect(screen.queryByRole('link', { name: 'Add storage' })).toBeNull()
    expect(screen.getAllByRole('button', { name: 'Get Started' })).toHaveLength(1)
  })

  it('keeps the setup banner once storage exists but no job does', async () => {
    configured()
    api.listJobs.mockResolvedValue([])
    render(Dashboard)
    expect(await screen.findByText('Create your first backup job')).toBeTruthy()
    expect(screen.getByRole('region', { name: 'Backup status' })).toBeTruthy()
  })
})
