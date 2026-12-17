import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, fireEvent, waitFor, within } from '@testing-library/svelte'

const routerState = vi.hoisted(() => ({ hash: '#/restore' }))

vi.mock('../lib/router.svelte.js', () => ({
  getRawHash: () => routerState.hash,
  navigate: vi.fn(),
}))

vi.mock('../lib/ws.svelte.js', () => ({
  onWsMessage: () => () => {},
}))

vi.mock('../lib/mounts.svelte.js', () => ({
  refreshMounts: vi.fn(),
  getMounts: () => ({ list: [] }),
}))

vi.mock('../lib/api.js', () => ({
  api: {
    listJobsForRestore: vi.fn(),
    listStorage: vi.fn(),
    getRunnerStatus: vi.fn(),
    getRestorePoints: vi.fn(),
    getRestorePointContents: vi.fn(),
    preflightRestore: vi.fn(),
    restoreWriteTargets: vi.fn(),
    restoreJob: vi.fn(),
    getRun: vi.fn(),
    getRunLogs: vi.fn(),
    getJobHistory: vi.fn(),
    listRestoreRequests: vi.fn(),
    listMounts: vi.fn(),
    listJobDrills: vi.fn(async () => []),
  },
  isReplicaMode: () => false,
}))

import { api } from '../lib/api.js'
import Restore from './Restore.svelte'

const multiDestJob = {
  id: 1,
  name: 'Nightly Docker',
  job_kind: 'standard',
  storage_dest_id: 10,
  secondary_destinations: [{ storage_dest_id: 20, storage_dest_name: 'Offsite S3' }],
  enabled: true,
  items: [{ item_name: 'plex', item_type: 'container', item_id: 'plex' }],
  historical_items: [],
}

const rpSecondary = {
  id: 202,
  job_id: 1,
  job_run_id: 88,
  storage_dest_id: 20,
  storage_dest_name: 'Offsite S3',
  backup_type: 'full',
  size_bytes: 500_000,
  created_at: '2026-12-10T02:00:08Z', // completed 6s after Primary in the same run
  metadata: JSON.stringify({ item_sizes: { plex: 500_000 }, item_types: { plex: 'container' } }),
}

const rpPrimary = {
  id: 201,
  job_id: 1,
  job_run_id: 88,
  storage_dest_id: 10,
  storage_dest_name: 'Local Pool',
  backup_type: 'full',
  size_bytes: 500_000,
  created_at: '2026-12-10T02:00:02Z',
  metadata: JSON.stringify({ item_sizes: { plex: 500_000 }, item_types: { plex: 'container' } }),
}

describe('Restore page — Multi-Destination Restore Points (#803)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    routerState.hash = '#/restore'
    api.listJobsForRestore.mockResolvedValue([multiDestJob])
    api.listStorage.mockResolvedValue([
      { id: 10, name: 'Local Pool', type: 'local' },
      { id: 20, name: 'Offsite S3', type: 's3' },
    ])
    api.getRunnerStatus.mockResolvedValue({ active: false, queue: [] })
    api.listRestoreRequests.mockResolvedValue({ requests: [] })
    api.listMounts.mockResolvedValue([])
    api.getRestorePoints.mockResolvedValue([rpSecondary, rpPrimary])
    api.preflightRestore.mockResolvedValue({ ok: true, checks: [] })
    api.restoreWriteTargets.mockResolvedValue({ items: [] })
    api.restoreJob.mockResolvedValue({ status: 'started' })
  })

  it('shows Destination badges, recommends Primary over Secondary for the same run, and lets the user restore from a Secondary copy', async () => {
    render(Restore)

    // Step 1: Select plex and advance to Step 2.
    const plexBtn = await screen.findByText('plex')
    await fireEvent.click(plexBtn)
    await fireEvent.click(screen.getByRole('button', { name: /^Next$/i }))

    // Wait for Restore Points and Destination filter bar to appear.
    await screen.findByRole('group', { name: 'Filter restore points by destination' })

    const rpButtons = screen.getAllByRole('button', { name: /^Restore point / })
    expect(rpButtons).toHaveLength(2)

    // Primary copy (Local Pool) sorts first and gets the Recommended badge even though Offsite S3 finished 6s later.
    expect(rpButtons[0].getAttribute('aria-label')).toContain('Local Pool')
    expect(within(rpButtons[0]).getByText('Recommended')).toBeTruthy()
    expect(within(rpButtons[0]).getByText('Local Pool')).toBeTruthy()

    expect(rpButtons[1].getAttribute('aria-label')).toContain('Offsite S3')
    expect(within(rpButtons[1]).queryByText('Recommended')).toBeNull()
    expect(within(rpButtons[1]).getByText('Offsite S3')).toBeTruthy()

    // Filter down to Offsite S3 only.
    const filterGroup = screen.getByRole('group', { name: 'Filter restore points by destination' })
    await fireEvent.click(within(filterGroup).getByRole('button', { name: 'Offsite S3' }))
    const filteredButtons = screen.getAllByRole('button', { name: /^Restore point / })
    expect(filteredButtons).toHaveLength(1)
    expect(filteredButtons[0].getAttribute('aria-label')).toContain('Offsite S3')

    // Click the Secondary Restore Point: advances to Step 3 with Offsite S3 shown as Destination.
    await fireEvent.click(filteredButtons[0])
    expect(await screen.findByText('Restore Summary')).toBeTruthy()
    expect(screen.getByText('Destination')).toBeTruthy()
    expect(screen.getByText('Offsite S3')).toBeTruthy()

    // Running pre-flight checks targets restore_point_id=202 (the Secondary copy).
    await fireEvent.click(screen.getByRole('button', { name: 'Run checks' }))
    await waitFor(() => {
      expect(api.preflightRestore).toHaveBeenCalledWith(1, 202, expect.anything())
    })
  })
})
