import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, fireEvent, waitFor, within } from '@testing-library/svelte'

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
    listContainers: vi.fn(async () => ({ items: [], available: true })),
    listVMs: vi.fn(async () => ({ items: [], available: true })),
    listFolders: vi.fn(async () => ({ items: [], available: true })),
    listPlugins: vi.fn(async () => ({ items: [], available: true })),
    listZFSDatasets: vi.fn(async () => ({ items: [], available: true })),
    listNotificationChannels: vi.fn(async () => []),
    getJobDeadMansSwitch: vi.fn(async () => null),
    previewSchedule: vi.fn(async () => ({ runs: [] })),
    getAppdataPath: vi.fn(async () => ({ path: '/mnt/user/appdata', default: '/mnt/user/appdata', snapshot_filesystem: 'zfs' })),
    getFlashPreset: vi.fn(async () => ({ logs_pattern: 'logs', safety_exclusions: [] })),
  },
}))

import { api } from '../lib/api.js'
import Jobs from './Jobs.svelte'

const destLocal = { id: 10, name: 'Local Pool', type: 'local', read_only: false, dedup_enabled: false }
const destS3 = { id: 20, name: 'Offsite S3', type: 's3', read_only: false, dedup_enabled: true }
const destNas = { id: 30, name: 'NAS SMB', type: 'smb', read_only: false, dedup_enabled: false }
const destReadOnly = { id: 40, name: 'AppData Legacy', type: 'local', read_only: true, migration_source: 'appdata.backup' }

const standardJob = {
  id: 1,
  name: 'Nightly Docker',
  job_kind: 'standard',
  source_id: 0,
  enabled: true,
  schedule: '0 2 * * *',
  storage_dest_id: 10,
  secondary_destinations: [
    { storage_dest_id: 20, storage_dest_name: 'Offsite S3', inherit_retention: true },
  ],
  compression: 'zstd',
  backup_type_chain: 'full',
  retention_count: 5,
  retention_days: 30,
  encryption: 'none',
  items: [{ item_type: 'container', item_name: 'plex', item_id: 'plex', settings: '{}' }],
}

const replicatedJob = {
  id: 2,
  name: 'Replicated NAS',
  job_kind: 'standard',
  source_id: 9,
  enabled: true,
  schedule: '0 3 * * *',
  storage_dest_id: 10,
  secondary_destinations: [],
  compression: 'zstd',
  backup_type_chain: 'full',
  retention_count: 5,
  retention_days: 30,
  encryption: 'none',
  items: [{ item_type: 'folder', item_name: '/mnt/user/docs', item_id: '/mnt/user/docs', settings: '{}' }],
}

describe('Jobs page — Multi-Destination Fan-Out (#803)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    localStorage.clear()
    api.listStorage.mockResolvedValue([destLocal, destS3, destNas, destReadOnly])
    api.listJobs.mockResolvedValue([standardJob, replicatedJob])
    api.getNextRuns.mockResolvedValue({})
    api.getRunnerStatus.mockResolvedValue({ active: false, queue: [] })
    api.updateJob.mockResolvedValue({ id: 1 })
  })

  it('displays Secondary Destinations badge on Job cards and matches them in the storage filter', async () => {
    render(Jobs)
    await screen.findByText('Nightly Docker')

    const badge = document.querySelector('[data-job-secondary-badge]')
    expect(badge).not.toBeNull()
    expect(badge?.textContent).toContain('+1 secondary')
    expect(badge?.textContent).toContain('Offsite S3')

    // Filtering by the Secondary Destination keeps Nightly Docker visible and hides Replicated NAS.
    const filter = screen.getByLabelText('Filter by storage destination')
    await fireEvent.change(filter, { target: { value: '20' } })
    expect(screen.getByText('Nightly Docker')).toBeTruthy()
    expect(screen.queryByText('Replicated NAS')).toBeNull()
  })

  it('adds Secondary Destinations with custom retention overrides, prevents duplicates/primary/read-only, and auto-reconciles primary switch', async () => {
    api.getJob.mockResolvedValueOnce({
      job: { ...standardJob, secondary_destinations: [] },
      items: standardJob.items,
    })

    render(Jobs)
    const editBtn = await screen.findByRole('button', { name: 'Edit job: Nightly Docker' })
    await fireEvent.click(editBtn)

    const secSection = await waitFor(() => document.querySelector('[data-secondary-destinations]'))
    expect(secSection).not.toBeNull()

    const addSelect = within(secSection).getByLabelText('Add Secondary Destination')
    const optionTexts = Array.from(addSelect.querySelectorAll('option')).map((o) => o.textContent)
    // Primary (Local Pool) and read-only legacy destination must not appear.
    expect(optionTexts.some((t) => t?.includes('Local Pool'))).toBe(false)
    expect(optionTexts.some((t) => t?.includes('AppData Legacy'))).toBe(false)
    expect(optionTexts.some((t) => t?.includes('Offsite S3'))).toBe(true)
    expect(optionTexts.some((t) => t?.includes('NAS SMB'))).toBe(true)

    // Add Offsite S3 as Secondary.
    await fireEvent.change(addSelect, { target: { value: '20' } })
    await fireEvent.click(within(secSection).getByRole('button', { name: /Add Destination/i }))

    const s3Row = await waitFor(() => secSection.querySelector('[data-secondary-dest-id="20"]'))
    expect(s3Row).not.toBeNull()
    // Offsite S3 is now excluded from the Add dropdown.
    const afterAddTexts = Array.from(addSelect.querySelectorAll('option')).map((o) => o.textContent)
    expect(afterAddTexts.some((t) => t?.includes('Offsite S3'))).toBe(false)

    // Add NAS SMB as well so we can test Primary switch reconciliation on S3 while keeping NAS.
    await fireEvent.change(addSelect, { target: { value: '30' } })
    await fireEvent.click(within(secSection).getByRole('button', { name: /Add Destination/i }))
    const nasRow = await waitFor(() => secSection.querySelector('[data-secondary-dest-id="30"]'))
    expect(nasRow).not.toBeNull()

    // Uncheck "Inherit Job retention" on NAS SMB and enter custom retention overrides.
    const inheritCheckbox = within(nasRow).getByRole('checkbox', { name: /Inherit Job retention/i })
    expect(inheritCheckbox.checked).toBe(true)
    await fireEvent.click(inheritCheckbox)
    expect(inheritCheckbox.checked).toBe(false)

    await fireEvent.input(within(nasRow).getByLabelText('Keep Last'), { target: { value: '12' } })
    await fireEvent.input(within(nasRow).getByLabelText('Keep For'), { target: { value: '60' } })
    await fireEvent.input(within(nasRow).getByLabelText('Weekly'), { target: { value: '4' } })

    // Switch Primary Storage Destination to Offsite S3 (20): S3 must be auto-removed from Secondaries.
    const primarySelect = screen.getByLabelText('Storage Destination')
    await fireEvent.change(primarySelect, { target: { value: '20' } })
    await waitFor(() => {
      expect(secSection.querySelector('[data-secondary-dest-id="20"]')).toBeNull()
    })
    expect(secSection.querySelector('[data-secondary-dest-id="30"]')).not.toBeNull()

    // Save the job and verify the payload carries normalized secondary_destinations.
    const saveBtn = screen.getByRole('button', { name: /^Save Changes$/i })
    await fireEvent.click(saveBtn)
    await waitFor(() => {
      expect(api.updateJob).toHaveBeenCalledTimes(1)
    })
    const [, payload] = api.updateJob.mock.calls[0]
    expect(payload.storage_dest_id).toBe(20)
    expect(payload.secondary_destinations).toEqual([
      {
        storage_dest_id: 30,
        inherit_retention: false,
        retention_count: 12,
        retention_days: 60,
        keep_latest: 0,
        keep_daily: 0,
        keep_weekly: 4,
        keep_monthly: 0,
        keep_yearly: 0,
        sort_order: 0,
      },
    ])
  })

  it('sends secondary_destinations: [] when removing all Secondary Destinations', async () => {
    api.getJob.mockResolvedValueOnce({
      job: standardJob,
      items: standardJob.items,
    })

    render(Jobs)
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Nightly Docker' }))

    const removeBtn = await screen.findByRole('button', { name: 'Remove secondary destination: Offsite S3' })
    await fireEvent.click(removeBtn)

    await fireEvent.click(screen.getByRole('button', { name: /^Save Changes$/i }))
    await waitFor(() => {
      expect(api.updateJob).toHaveBeenCalledTimes(1)
    })
    const [, payload] = api.updateJob.mock.calls[0]
    expect(payload.secondary_destinations).toEqual([])
  })

  it('hides Additional Destinations and omits secondary_destinations on Replicated Jobs', async () => {
    api.getJob.mockResolvedValueOnce({
      job: replicatedJob,
      items: replicatedJob.items,
    })

    render(Jobs)
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Replicated NAS' }))

    await waitFor(() => {
      expect(screen.getByLabelText('Storage Destination')).toBeTruthy()
    })
    expect(document.querySelector('[data-secondary-destinations]')).toBeNull()

    await fireEvent.click(screen.getByRole('button', { name: /^Save Changes$/i }))
    await waitFor(() => {
      expect(api.updateJob).toHaveBeenCalledTimes(1)
    })
    const [, payload] = api.updateJob.mock.calls[0]
    expect('secondary_destinations' in payload).toBe(false)
  })

  it('warns when a Destination change leaves Restore Points behind and still saves (#857)', async () => {
    api.getJob.mockResolvedValueOnce({
      job: standardJob,
      items: standardJob.items,
      restore_point_destinations: [
        { storage_dest_id: 10, storage_dest_name: 'Local Pool', restore_point_count: 3 },
        { storage_dest_id: 20, storage_dest_name: 'Offsite S3', restore_point_count: 1 },
      ],
    })

    render(Jobs)
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Nightly Docker' }))
    await screen.findByRole('button', { name: 'Remove secondary destination: Offsite S3' })
    expect(document.querySelector('[data-restore-points-left-warning]')).toBeNull()

    await fireEvent.change(screen.getByLabelText('Storage Destination'), { target: { value: '30' } })
    const warn = await waitFor(() => {
      const el = document.querySelector('[data-restore-points-left-warning]')
      expect(el).not.toBeNull()
      return el
    })
    expect(warn.getAttribute('role')).toBe('status')
    expect(warn.textContent).toContain('3 Restore Points stay on Local Pool')
    expect(warn.textContent).not.toContain('Offsite S3')

    await fireEvent.click(screen.getByRole('button', { name: 'Remove secondary destination: Offsite S3' }))
    await waitFor(() => {
      expect(warn.textContent).toContain('1 Restore Point stays on Offsite S3')
    })
    expect(warn.textContent).toContain("Vault can still restore from them, and this Job's retention policy still applies there.")

    await fireEvent.click(screen.getByRole('button', { name: /^Save Changes$/i }))
    await waitFor(() => {
      expect(api.updateJob).toHaveBeenCalledTimes(1)
    })
    const [, payload] = api.updateJob.mock.calls[0]
    expect(payload.storage_dest_id).toBe(30)
    expect('restore_point_destinations' in payload).toBe(false)
  })
})

describe('Jobs page — a Destination that supports less (#1123)', () => {
  const bare = {
    id: 50, name: 'Bare', type: 's3', read_only: false,
    supports: { primary: true, secondary: false, backup_container: false, backup_folder: true, encryption: false, incremental: false, verification: false, restore_drills: false, delete_backups: false },
  }

  beforeEach(() => {
    vi.clearAllMocks()
    localStorage.clear()
    api.getNextRuns.mockResolvedValue({})
    api.getRunnerStatus.mockResolvedValue({ active: false, queue: [] })
    api.listStorage.mockResolvedValue([destLocal, bare])
  })

  async function openEditor(job) {
    api.listJobs.mockResolvedValue([job])
    api.getJob.mockResolvedValue({ job, items: job.items })
    render(Jobs)
    await fireEvent.click(await screen.findByRole('button', { name: `Edit job: ${job.name}` }))
    await waitFor(() => expect(document.querySelector('#storage')).not.toBeNull())
  }

  it('disables it for a Job that it cannot store, with the reason', async () => {
    await openEditor({ ...standardJob, secondary_destinations: [] })
    const option = document.querySelector('#storage option:nth-of-type(3)')
    expect(option.disabled).toBe(true)
    expect(option.textContent).toContain('Bare (s3) – does not support container backups')
    const secondary = [...screen.getByLabelText('Add Secondary Destination').options].find((o) => o.textContent.includes('Bare'))
    expect(secondary.disabled).toBe(true)
    expect(secondary.textContent).toContain('does not support being a Secondary Destination')
  })

  it('disables the options that the chosen Destination does not support', async () => {
    await openEditor({ ...replicatedJob, source_id: 0, storage_dest_id: 50 })
    expect(document.querySelector('#encryption option[value="age"]').disabled).toBe(true)
    expect(document.querySelector('#backup_type option[value="incremental"]').disabled).toBe(true)
    expect(screen.getByRole('checkbox', { name: 'Run verification on a schedule' }).disabled).toBe(true)
    expect(screen.getByRole('checkbox', { name: 'Run Restore Drills on a schedule' }).disabled).toBe(true)
  })

  it('says why a saved Job can no longer be saved', async () => {
    await openEditor({ ...standardJob, storage_dest_id: 50, secondary_destinations: [] })
    expect(screen.getAllByText(/Bare does not support container backups/).length).toBeGreaterThan(0)
  })

  it('does not offer to delete backup files that Vault cannot delete there', async () => {
    api.listJobs.mockResolvedValue([{ ...replicatedJob, source_id: 0, storage_dest_id: 50 }])
    render(Jobs)
    await fireEvent.click(await screen.findByRole('button', { name: 'Delete job: Replicated NAS' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByRole('radio', { name: /Delete backup files/ }).disabled).toBe(true)
  })
})
