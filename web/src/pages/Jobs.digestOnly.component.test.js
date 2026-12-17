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

const destClassic = { id: 10, name: 'Classic WebDAV', type: 'webdav', read_only: false, dedup_enabled: false }
const destDedup = { id: 20, name: 'Dedup S3', type: 's3', read_only: false, dedup_enabled: true }

const classicContainerJob = {
  id: 1,
  name: 'Classic Docker',
  job_kind: 'standard',
  source_id: 0,
  enabled: true,
  schedule: '0 2 * * *',
  storage_dest_id: 10,
  secondary_destinations: [],
  compression: 'zstd',
  backup_type_chain: 'incremental',
  retention_count: 5,
  retention_days: 30,
  encryption: 'none',
  container_image_digest_only: false,
  items: [{ item_type: 'container', item_name: 'plex', item_id: 'plex', settings: '{}' }],
}

const dedupContainerJob = {
  ...classicContainerJob,
  id: 2,
  name: 'Dedup Docker',
  storage_dest_id: 20,
}

const mixedContainerJob = {
  ...classicContainerJob,
  id: 3,
  name: 'Mixed Docker',
  storage_dest_id: 20,
  secondary_destinations: [{ storage_dest_id: 10, storage_dest_name: 'Classic WebDAV', inherit_retention: true }],
  container_image_digest_only: true,
}

const folderJob = {
  ...classicContainerJob,
  id: 4,
  name: 'Docs Folder',
  items: [{ item_type: 'folder', item_name: '/mnt/user/docs', item_id: '/mnt/user/docs', settings: '{}' }],
}

describe('Jobs page — Digest-Only Container Backups (#665 / #878)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    localStorage.clear()
    api.listStorage.mockResolvedValue([destClassic, destDedup])
    api.listJobs.mockResolvedValue([classicContainerJob, dedupContainerJob, mixedContainerJob, folderJob])
    api.getNextRuns.mockResolvedValue({})
    api.getRunnerStatus.mockResolvedValue({ active: false, queue: [] })
    api.updateJob.mockResolvedValue({ id: 1 })
    api.createJob.mockResolvedValue({ id: 99 })
  })

  it('renders the toggle for a Classic container Job, persists container_image_digest_only on edit, and updates dynamically when switching to Deduplicated', async () => {
    api.getJob.mockResolvedValueOnce({ job: classicContainerJob, items: classicContainerJob.items })
    render(Jobs)

    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Classic Docker' }))
    const toggle = await screen.findByRole('checkbox', { name: 'Digest-only container images' })
    expect(toggle.checked).toBe(false)

    await fireEvent.click(toggle)
    expect(toggle.checked).toBe(true)
    expect(screen.getByText('Container Images')).toBeTruthy()
    expect(screen.getByText('Digest-only')).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: /^Save Changes$/i }))
    await waitFor(() => expect(api.updateJob).toHaveBeenCalledTimes(1))
    const [, payload] = api.updateJob.mock.calls[0]
    expect(payload.container_image_digest_only).toBe(true)
  })

  it('shows the toggle for mixed Deduplicated Primary + Classic Secondary Jobs and preserves it on duplicate', async () => {
    api.getJob
      .mockResolvedValueOnce({ job: mixedContainerJob, items: mixedContainerJob.items })
      .mockResolvedValueOnce({ job: mixedContainerJob, items: mixedContainerJob.items })

    render(Jobs)
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Mixed Docker' }))
    const toggle = await screen.findByRole('checkbox', { name: 'Digest-only container images' })
    expect(toggle.checked).toBe(true)

    // Close edit modal and duplicate the Job (switch to full form to save cleanly).
    await fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    localStorage.setItem('vault.jobForm', 'full')
    await fireEvent.click(screen.getByRole('button', { name: 'Duplicate job: Mixed Docker' }))

    const dupToggle = await screen.findByRole('checkbox', { name: 'Digest-only container images' })
    expect(dupToggle.checked).toBe(true)

    await fireEvent.click(screen.getByRole('button', { name: /^Create Job$/i }))
    await waitFor(() => expect(api.createJob).toHaveBeenCalledTimes(1))
    expect(api.createJob.mock.calls[0][0].container_image_digest_only).toBe(true)
  })

  it('hides the toggle and shows the deduplicated note for Deduplicated-only container Jobs and when switching from Classic to Deduplicated', async () => {
    api.getJob.mockResolvedValueOnce({ job: dedupContainerJob, items: dedupContainerJob.items })
    render(Jobs)

    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Dedup Docker' }))
    const note = await screen.findByTestId('container-image-digest-dedup-note')
    expect(note.textContent).toMatch(/Deduplicated Destinations always store container image digests/i)
    expect(screen.queryByRole('checkbox', { name: 'Digest-only container images' })).toBeNull()

    // Switch Primary Destination to Classic WebDAV: toggle appears.
    const primarySelect = screen.getByLabelText('Storage Destination')
    await fireEvent.change(primarySelect, { target: { value: '10' } })
    expect(await screen.findByRole('checkbox', { name: 'Digest-only container images' })).toBeTruthy()
    expect(screen.queryByTestId('container-image-digest-dedup-note')).toBeNull()
  })

  it('hides both toggle and note for non-container Jobs even on Classic Destinations', async () => {
    api.getJob.mockResolvedValueOnce({ job: folderJob, items: folderJob.items })
    render(Jobs)

    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Docs Folder' }))
    await screen.findByLabelText('Storage Destination')
    expect(screen.queryByRole('checkbox', { name: 'Digest-only container images' })).toBeNull()
    expect(screen.queryByTestId('container-image-digest-dedup-note')).toBeNull()
  })
})
