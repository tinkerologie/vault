// An on-demand Destination (#961) shows its health state as On demand,
// never Unhealthy, because only backups and Test probe it.
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'

const state = vi.hoisted(() => ({
  replica: false,
  wsHandler: null,
}))

const api = vi.hoisted(() => ({
  listStorage: vi.fn(),
  getDependentJobs: vi.fn(async () => ({ job_count: 1 })),
  getCapacityTrajectory: vi.fn(async () => ({ samples: [] })),
  dedupStats: vi.fn(async () => null),
  healthCheckStorage: vi.fn(),
  testStorage: vi.fn(),
  closeBreaker: vi.fn(),
}))

vi.mock('../lib/api.js', () => ({
  api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }),
  isReplicaMode: () => state.replica,
}))

vi.mock('../lib/ws.svelte.js', () => ({
  onWsMessage: (cb) => {
    state.wsHandler = cb
    return () => { state.wsHandler = null }
  },
}))

import Storage from './Storage.svelte'

const makeDest = (over = {}) => ({
  id: 1,
  name: 'NFS Backup',
  type: 'nfs',
  config: JSON.stringify({ host: 'nas.local', export: '/backups' }),
  dedup_enabled: false,
  backup_database_enabled: false,
  last_health_check_at: '2026-11-22T03:30:00Z',
  last_health_check_status: 'failed',
  last_health_check_error: 'mount failed: stale handle',
  breaker_state: 'closed',
  created_at: '2026-10-01T00:00:00Z',
  ...over,
})

describe('Storage on-demand health state (#961)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    state.replica = false
    state.wsHandler = null
  })

  it('shows On demand instead of Unhealthy, with the last check in its title', async () => {
    api.listStorage.mockResolvedValueOnce([makeDest({ health_check_on_demand: true })])
    render(Storage)
    const badge = await screen.findByText('On demand')
    expect(screen.queryByText('Unhealthy')).toBeNull()
    expect(badge.getAttribute('title')).toMatch(/checked when a backup starts/)
    expect(badge.getAttribute('title')).toMatch(/mount failed: stale handle/)
  })

  it('shows On demand for a destination that was never checked', async () => {
    api.listStorage.mockResolvedValueOnce([makeDest({ health_check_on_demand: true, last_health_check_at: null, last_health_check_status: '' })])
    render(Storage)
    expect(await screen.findByText('On demand')).toBeTruthy()
  })

  it('still shows Unhealthy for a destination checked in the background', async () => {
    api.listStorage.mockResolvedValueOnce([makeDest()])
    render(Storage)
    expect(await screen.findByText('Unhealthy')).toBeTruthy()
    expect(screen.queryByText('On demand')).toBeNull()
  })
})
