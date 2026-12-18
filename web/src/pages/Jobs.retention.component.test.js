import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, fireEvent, waitFor } from '@testing-library/svelte'

vi.mock('../lib/router.svelte.js', () => ({
  getRawHash: () => '#/jobs',
  navigate: vi.fn(),
}))

vi.mock('../lib/ws.svelte.js', () => ({
  onWsMessage: () => () => {},
}))

vi.mock('../lib/anomalies.svelte.js', () => ({
  onBaselineUpdated: () => () => {},
  getAnomalyCounts: () => ({ critical: 0, warning: 0, info: 0 }),
  formatAnomalyTooltip: () => '',
}))

vi.mock('../lib/settings.svelte.js', () => ({
  getAnomalyEnabled: () => false,
}))

vi.mock('../lib/api.js', () => ({
  api: {
    listJobs: vi.fn(),
    listStorage: vi.fn(),
    getNextRuns: vi.fn(),
    getRunnerStatus: vi.fn(),
    getJob: vi.fn(),
    createJob: vi.fn(),
    updateJob: vi.fn(),
    getStaleItems: vi.fn(async () => []),
    listContainers: vi.fn(async () => ({ items: [{ name: 'plex', id: 'plex', settings: '{}' }], available: true })),
    listVMs: vi.fn(async () => ({ items: [], available: true })),
    listFolders: vi.fn(async () => ({ items: [], available: true })),
    listPlugins: vi.fn(async () => ({ items: [], available: true })),
    listZFSDatasets: vi.fn(async () => ({ items: [], available: true })),
    listNotificationChannels: vi.fn(async () => []),
    getJobDeadMansSwitch: vi.fn(async () => null),
    previewSchedule: vi.fn(async () => ({ runs: [] })),
    getAppdataPath: vi.fn(async () => ({ path: '/mnt/user/appdata', default: '/mnt/user/appdata', snapshot_filesystem: '' })),
    getFlashPreset: vi.fn(async () => ({ logs_pattern: 'logs', safety_exclusions: [] })),
  },
  isReplicaMode: () => false,
}))

import { api } from '../lib/api.js'
import Jobs from './Jobs.svelte'

// The daemon treats retention_count / retention_days of 0 as "no limit"
// (internal/runner protectedRestorePointIDs); the Job Editor must keep a
// saved 0 as 0 instead of reopening it as the new-Job defaults (#899).
const dest = { id: 10, name: 'Local', type: 'local', read_only: false, dedup_enabled: false }
const noLimitJob = {
  id: 1,
  name: 'Keep Everything',
  job_kind: 'standard',
  enabled: true,
  schedule: '0 2 * * *',
  storage_dest_id: 10,
  secondary_destinations: [],
  compression: 'zstd',
  backup_type_chain: 'full',
  retention_count: 0,
  retention_days: 0,
  encryption: 'none',
  items: [{ item_type: 'folder', item_name: '/mnt/user/docs', item_id: '/mnt/user/docs', settings: '{}' }],
}
const countOnlyJob = { ...noLimitJob, id: 2, name: 'Count Only', retention_count: 7, retention_days: 0 }

function reviewRetention() {
  const label = screen.getAllByText('Retention', { selector: 'span' })[0]
  return label.nextElementSibling.textContent.trim()
}

describe('Jobs page — no-limit retention survives edit and duplicate (#899)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    localStorage.clear()
    api.listStorage.mockResolvedValue([dest])
    api.listJobs.mockResolvedValue([noLimitJob, countOnlyJob])
    api.getNextRuns.mockResolvedValue({})
    api.getRunnerStatus.mockResolvedValue({ active: false, queue: [] })
    api.updateJob.mockResolvedValue({ id: 1 })
    api.createJob.mockResolvedValue({ id: 99 })
  })

  it('keeps 0/0 retention when an edited Job is saved without touching it', async () => {
    api.getJob.mockResolvedValueOnce({ job: noLimitJob, items: noLimitJob.items })
    render(Jobs)

    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Keep Everything' }))
    await screen.findByLabelText('Storage Destination')
    expect(screen.getByLabelText('Keep Last').value).toBe('0')
    expect(screen.getByLabelText('Keep For').value).toBe('0')

    await fireEvent.click(screen.getByRole('button', { name: /^Save Changes$/i }))
    await waitFor(() => expect(api.updateJob).toHaveBeenCalledTimes(1))
    const [, payload] = api.updateJob.mock.calls[0]
    expect(payload.retention_count).toBe(0)
    expect(payload.retention_days).toBe(0)
  })

  it('keeps 0/0 retention when a Job is duplicated', async () => {
    localStorage.setItem('vault.jobForm', 'full')
    api.getJob.mockResolvedValueOnce({ job: noLimitJob, items: noLimitJob.items })
    render(Jobs)

    await fireEvent.click(await screen.findByRole('button', { name: 'Duplicate job: Keep Everything' }))
    await screen.findByLabelText('Storage Destination')
    await fireEvent.click(screen.getByRole('button', { name: /^Create Job$/i }))
    await waitFor(() => expect(api.createJob).toHaveBeenCalledTimes(1))
    const payload = api.createJob.mock.calls[0][0]
    expect(payload.retention_count).toBe(0)
    expect(payload.retention_days).toBe(0)
  })

  it('sends an emptied retention field as 0, not null', async () => {
    api.getJob.mockResolvedValueOnce({ job: countOnlyJob, items: countOnlyJob.items })
    render(Jobs)

    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Count Only' }))
    await screen.findByLabelText('Storage Destination')
    await fireEvent.input(screen.getByLabelText('Keep Last'), { target: { value: '' } })
    await fireEvent.click(screen.getByRole('button', { name: /^Save Changes$/i }))
    await waitFor(() => expect(api.updateJob).toHaveBeenCalledTimes(1))
    const [, payload] = api.updateJob.mock.calls[0]
    expect(payload.retention_count).toBe(0)
    expect(payload.retention_days).toBe(0)
  })

  it('reads the Step 3 no-limit wording on the review line', async () => {
    api.getJob
      .mockResolvedValueOnce({ job: noLimitJob, items: noLimitJob.items })
      .mockResolvedValueOnce({ job: countOnlyJob, items: countOnlyJob.items })
    render(Jobs)

    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Keep Everything' }))
    await screen.findByLabelText('Storage Destination')
    expect(reviewRetention()).toBe('Keeps every backup')

    await fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Count Only' }))
    await screen.findByLabelText('Storage Destination')
    expect(reviewRetention()).toBe('Last 7 · No age limit')

    await fireEvent.input(screen.getByLabelText('Keep For'), { target: { value: '' } })
    expect(reviewRetention()).not.toMatch(/null/)
    await fireEvent.input(screen.getByLabelText('Keep Last'), { target: { value: '' } })
    expect(reviewRetention()).toBe('Keeps every backup')
  })
})
