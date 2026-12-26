// Storage recovery controls (#729): saved card Test persists via
// healthCheckStorage in daemon mode, Reset breaker chains a health check,
// storage_health reloads the list, and stale listStorage responses lose.
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'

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

function deferred() {
  let resolve, reject
  const promise = new Promise((res, rej) => { resolve = res; reject = rej })
  return { promise, resolve, reject }
}

describe('Storage health recovery (#729)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    state.replica = false
    state.wsHandler = null
  })

  it('daemon Test calls healthCheckStorage, reloads, and flips Unhealthy to Healthy', async () => {
    api.listStorage
      .mockResolvedValueOnce([makeDest()])
      .mockResolvedValueOnce([makeDest({ last_health_check_status: 'ok', last_health_check_error: '' })])
    api.healthCheckStorage.mockResolvedValueOnce({ status: 'ok', error: '' })

    render(Storage)
    expect(await screen.findByText('Unhealthy')).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: 'Test: NFS Backup' }))

    await vi.waitFor(() => expect(api.healthCheckStorage).toHaveBeenCalledWith(1))
    expect(api.testStorage).not.toHaveBeenCalled()
    expect(await screen.findByText('Healthy')).toBeTruthy()
    expect(screen.queryByText('Unhealthy')).toBeNull()
    expect(await screen.findByRole('button', { name: 'Connected: NFS Backup' })).toBeTruthy()
    expect(api.listStorage).toHaveBeenCalledTimes(2)
  })

  it('daemon Test still reloads when healthCheckStorage throws', async () => {
    api.listStorage
      .mockResolvedValueOnce([makeDest()])
      .mockResolvedValueOnce([makeDest({ last_health_check_status: 'failed', last_health_check_error: 'timeout' })])
    api.healthCheckStorage.mockRejectedValueOnce(new Error('Request timed out'))

    render(Storage)
    await screen.findByText('Unhealthy')
    await fireEvent.click(screen.getByRole('button', { name: 'Test: NFS Backup' }))

    await vi.waitFor(() => expect(api.listStorage).toHaveBeenCalledTimes(2))
    expect(await screen.findByRole('button', { name: 'Failed: NFS Backup' })).toBeTruthy()
  })

  it('replica Test uses transient testStorage and does not call healthCheckStorage', async () => {
    state.replica = true
    api.listStorage.mockResolvedValueOnce([makeDest()])
    api.testStorage.mockResolvedValueOnce({ success: true })

    render(Storage)
    await screen.findByText('Unhealthy')
    await fireEvent.click(screen.getByRole('button', { name: 'Test: NFS Backup' }))

    await vi.waitFor(() => expect(api.testStorage).toHaveBeenCalledWith(1))
    expect(api.healthCheckStorage).not.toHaveBeenCalled()
    expect(api.listStorage).toHaveBeenCalledTimes(1)
  })

  it('Reset breaker closes breaker, chains healthCheckStorage, and reloads', async () => {
    api.listStorage
      .mockResolvedValueOnce([makeDest({ breaker_state: 'open' })])
      .mockResolvedValueOnce([makeDest({ breaker_state: 'closed', last_health_check_status: 'ok', last_health_check_error: '' })])
    api.closeBreaker.mockResolvedValueOnce(null)
    api.healthCheckStorage.mockResolvedValueOnce({ status: 'ok', error: '' })

    render(Storage)
    expect(await screen.findByText('Breaker open')).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: 'Reset breaker: NFS Backup' }))

    await vi.waitFor(() => expect(api.closeBreaker).toHaveBeenCalledWith(1))
    await vi.waitFor(() => expect(api.healthCheckStorage).toHaveBeenCalledWith(1))
    expect(await screen.findByText('Healthy')).toBeTruthy()
    expect(screen.queryByText('Breaker open')).toBeNull()
    expect(screen.getByText('Breaker reset – destination re-enabled')).toBeTruthy()
    expect(api.listStorage).toHaveBeenCalledTimes(2)
  })

  it('Reset breaker shows warning toast when follow-up health check fails', async () => {
    api.listStorage
      .mockResolvedValueOnce([makeDest({ breaker_state: 'open' })])
      .mockResolvedValueOnce([makeDest({ breaker_state: 'closed', last_health_check_status: 'failed', last_health_check_error: 'still offline' })])
    api.closeBreaker.mockResolvedValueOnce(null)
    api.healthCheckStorage.mockResolvedValueOnce({ status: 'failed', error: 'still offline' })

    render(Storage)
    await screen.findByText('Breaker open')
    await fireEvent.click(screen.getByRole('button', { name: 'Reset breaker: NFS Backup' }))

    await vi.waitFor(() => expect(api.listStorage).toHaveBeenCalledTimes(2))
    expect(await screen.findByText('Breaker reset, but health check failed: still offline')).toBeTruthy()
  })

  it('Reset breaker does not run healthCheckStorage when closeBreaker fails', async () => {
    api.listStorage.mockResolvedValueOnce([makeDest({ breaker_state: 'open' })])
    api.closeBreaker.mockRejectedValueOnce(new Error('HTTP 500'))

    render(Storage)
    await screen.findByText('Breaker open')
    await fireEvent.click(screen.getByRole('button', { name: 'Reset breaker: NFS Backup' }))

    expect(await screen.findByText('Reset failed: HTTP 500')).toBeTruthy()
    expect(api.healthCheckStorage).not.toHaveBeenCalled()
  })

  it('reloads on storage_health WebSocket message', async () => {
    api.listStorage
      .mockResolvedValueOnce([makeDest()])
      .mockResolvedValueOnce([makeDest({ last_health_check_status: 'ok', last_health_check_error: '' })])

    render(Storage)
    expect(await screen.findByText('Unhealthy')).toBeTruthy()
    expect(state.wsHandler).toBeTypeOf('function')

    state.wsHandler({ type: 'storage_health', storage_dest_id: 1, status: 'ok', error: '' })

    expect(await screen.findByText('Healthy')).toBeTruthy()
    expect(api.listStorage).toHaveBeenCalledTimes(2)
  })

  it('ignores stale listStorage responses when a newer reload finishes first', async () => {
    const first = deferred()
    const second = deferred()
    api.listStorage
      .mockReturnValueOnce(first.promise)
      .mockReturnValueOnce(second.promise)

    render(Storage)
    // Trigger a newer reload before the initial loadData() resolves.
    state.wsHandler({ type: 'storage_health', storage_dest_id: 1, status: 'ok', error: '' })

    second.resolve([makeDest({ name: 'Fresh Dest', last_health_check_status: 'ok', last_health_check_error: '' })])
    expect(await screen.findByText('Fresh Dest')).toBeTruthy()
    expect(screen.getByText('Healthy')).toBeTruthy()

    // Now resolve the older response with stale Unhealthy data; it must be ignored.
    first.resolve([makeDest({ name: 'Stale Dest', last_health_check_status: 'failed' })])
    await new Promise((r) => setTimeout(r, 20))

    expect(screen.getByText('Fresh Dest')).toBeTruthy()
    expect(screen.queryByText('Stale Dest')).toBeNull()
    expect(screen.queryByText('Unhealthy')).toBeNull()
  })
})
