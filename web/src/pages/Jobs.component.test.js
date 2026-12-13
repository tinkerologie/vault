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
    updateJob: vi.fn(),
    discoverContainers: vi.fn(),
    discoverVMs: vi.fn(),
    discoverPlugins: vi.fn(),
    discoverFolders: vi.fn(),
    discoverZFS: vi.fn(),
    getGlobalSettings: vi.fn(),
    previewSchedule: vi.fn(),
    listScripts: vi.fn(),
  },
}))

import { api } from '../lib/api.js'
import Jobs from './Jobs.svelte'

const readOnlyLegacyDest = {
  id: 1,
  name: 'AppData Backup (Read-Only)',
  type: 'local',
  read_only: true,
  migration_source: 'appdata.backup',
}

const migrationSourceOnlyDest = {
  id: 2,
  name: 'Legacy Source Only Flag',
  type: 'local',
  read_only: false,
  migration_source: 'appdata.backup',
}

const writableDest = {
  id: 10,
  name: 'Vault Array',
  type: 'local',
  read_only: false,
  migration_source: '',
}

const standardJob = {
  id: 101,
  name: 'Nightly Docker',
  description: 'Core containers',
  enabled: true,
  schedule: '0 3 * * *',
  backup_type_chain: 'full',
  storage_dest_id: 10,
  job_kind: 'standard',
  created_at: '2026-04-01T00:00:00Z',
  items: [{ id: 1, item_type: 'container', item_name: 'plex', item_id: 'cid-plex', settings: '{}' }],
  baseline: { job_id: 101, sample_count: 0 },
}

const convertedStandardJob = {
  id: 102,
  name: 'AppData Native',
  description: 'Migrated Vault Job from AppData Backup (Main)',
  enabled: false,
  schedule: '0 4 * * *',
  backup_type_chain: 'full',
  storage_dest_id: 10,
  job_kind: 'standard',
  migration_session_id: 7,
  schedule_locked: false,
  created_at: '2026-04-02T00:00:00Z',
  items: [{ id: 2, item_type: 'container', item_name: 'sonarr', item_id: 'cid-sonarr', settings: '{}' }],
  baseline: { job_id: 102, sample_count: 0 },
}

const importedHistoryJob = {
  id: 103,
  name: 'AppData Backup (Imported)',
  description: 'Read-only imported AppData Backup history (Main)',
  enabled: false,
  schedule: '',
  backup_type_chain: 'full',
  storage_dest_id: 1,
  job_kind: 'legacy_history',
  migration_session_id: 7,
  schedule_locked: true,
  created_at: '2026-04-01T00:00:00Z',
  items: [],
  baseline: { job_id: 103, sample_count: 0 },
}

beforeEach(() => {
  vi.clearAllMocks()
  localStorage.clear()
  api.getNextRuns.mockResolvedValue({})
  api.getRunnerStatus.mockResolvedValue({ active: false, queue: [] })
  api.discoverContainers.mockResolvedValue([])
  api.discoverVMs.mockResolvedValue([])
  api.discoverPlugins.mockResolvedValue([])
  api.discoverFolders.mockResolvedValue([])
  api.discoverZFS.mockResolvedValue([])
  api.getGlobalSettings.mockResolvedValue({})
  api.previewSchedule.mockResolvedValue({ next_runs: [] })
  api.listScripts.mockResolvedValue([])
})

describe('Jobs page — Imported History visibility & read-only Destination filtering (#814)', () => {
  it('hides legacy_history Imported History Jobs while displaying standard and converted Jobs', async () => {
    api.listJobs.mockResolvedValue([standardJob, convertedStandardJob, importedHistoryJob])
    api.listStorage.mockResolvedValue([readOnlyLegacyDest, writableDest])

    render(Jobs)

    await waitFor(() => {
      expect(screen.getByText('Nightly Docker')).toBeTruthy()
      expect(screen.getByText('AppData Native')).toBeTruthy()
    })

    expect(screen.queryByText('AppData Backup (Imported)')).toBeNull()
    expect(screen.getByText('Showing 2 of 2')).toBeTruthy()

    // Toolbar storage filter should also exclude read-only legacy destinations.
    const filterSelect = screen.getByLabelText('Filter by storage destination')
    const filterOptions = Array.from(filterSelect.querySelectorAll('option')).map((o) => o.textContent)
    expect(filterOptions).toContain('Vault Array')
    expect(filterOptions).not.toContain('AppData Backup (Read-Only)')
  })

  it('shows the empty state when only legacy_history Imported History Jobs exist', async () => {
    api.listJobs.mockResolvedValue([importedHistoryJob])
    api.listStorage.mockResolvedValue([readOnlyLegacyDest, writableDest])

    render(Jobs)

    await waitFor(() => {
      expect(screen.getByText('No backup jobs')).toBeTruthy()
    })
    expect(screen.queryByText('AppData Backup (Imported)')).toBeNull()
  })

  it('excludes read-only legacy Destinations from the Job editor dropdown and defaults to a writable Destination', async () => {
    api.listJobs.mockResolvedValue([standardJob])
    // Put read-only legacy destinations FIRST to prove default selection skips them.
    api.listStorage.mockResolvedValue([readOnlyLegacyDest, migrationSourceOnlyDest, writableDest])

    render(Jobs)

    await waitFor(() => {
      expect(screen.getByText('Nightly Docker')).toBeTruthy()
    })

    await fireEvent.click(screen.getByRole('button', { name: /New Job/i }))
    await fireEvent.click(await screen.findByRole('button', { name: /Switch to full form/i }))

    const storageSelect = await waitFor(() => screen.getByLabelText('Storage Destination'))
    const options = Array.from(storageSelect.querySelectorAll('option')).map((o) => o.textContent)
    expect(options).toContain('Vault Array (local)')
    expect(options.some((text) => text.includes('AppData Backup (Read-Only)'))).toBe(false)
    expect(options.some((text) => text.includes('Legacy Source Only Flag'))).toBe(false)
    expect(storageSelect.value).toBe('10')
  })

  it('shows the no-storage prompt in the Job editor when only read-only legacy Destinations exist', async () => {
    api.listJobs.mockResolvedValue([])
    api.listStorage.mockResolvedValue([readOnlyLegacyDest])

    render(Jobs)

    await waitFor(() => {
      expect(screen.getByText('No backup jobs')).toBeTruthy()
    })

    await fireEvent.click(screen.getByRole('button', { name: /Create Job/i }))
    await fireEvent.click(await screen.findByRole('button', { name: /Switch to full form/i }))

    await waitFor(() => {
      expect(screen.getByText('No storage destinations configured')).toBeTruthy()
    })
    const storageSelect = screen.getByLabelText('Storage Destination')
    expect(storageSelect.value).toBe('0')
  })

  it('preserves Container Group (item.settings.group) when editing and saving a converted Job (#816)', async () => {
    const groupedItem = {
      id: 2,
      item_type: 'container',
      item_name: 'sonarr',
      item_id: 'cid-sonarr',
      settings: JSON.stringify({ group: 'media', appdata_only: true }),
      sort_order: 0,
    }
    const groupedJob = { ...convertedStandardJob, items: [groupedItem] }
    api.listJobs.mockResolvedValue([groupedJob])
    api.listStorage.mockResolvedValue([writableDest])
    api.getJob.mockResolvedValue({ job: groupedJob, items: [groupedItem] })
    api.updateJob.mockResolvedValue({ ...groupedJob, name: 'AppData Native Updated' })

    render(Jobs)

    await waitFor(() => {
      expect(screen.getByText('AppData Native')).toBeTruthy()
    })

    await fireEvent.click(screen.getByRole('button', { name: /Edit job: AppData Native/i }))

    const nameInput = await screen.findByLabelText(/Job Name/i)
    await fireEvent.input(nameInput, { target: { value: 'AppData Native Updated' } })
    await fireEvent.click(screen.getByRole('button', { name: /Save Changes/i }))

    await waitFor(() => {
      expect(api.updateJob).toHaveBeenCalled()
    })
    const [, savedPayload] = api.updateJob.mock.calls[0]
    expect(savedPayload.items).toHaveLength(1)
    expect(JSON.parse(savedPayload.items[0].settings)).toMatchObject({ group: 'media', appdata_only: true })
  })

  it('saves Container Options and per-container overrides (#798)', async () => {
    const item = { id: 1, item_type: 'container', item_name: 'plex', item_id: 'cid-plex', settings: '{}', sort_order: 0 }
    const job = { ...standardJob, container_order: 'custom', respect_autostart_delays: false, default_stop_timeout_seconds: 0, items: [item] }
    api.listJobs.mockResolvedValue([job])
    api.listStorage.mockResolvedValue([writableDest])
    api.getJob.mockResolvedValue({ job, items: [item] })
    api.updateJob.mockResolvedValue(job)

    render(Jobs)
    await waitFor(() => expect(screen.getByText('Nightly Docker')).toBeTruthy())
    await fireEvent.click(screen.getByRole('button', { name: /Edit job: Nightly Docker/i }))

    const custom = await screen.findByRole('radio', { name: /Job item order/i })
    expect(custom.checked).toBe(true)
    await fireEvent.click(screen.getByRole('radio', { name: /Unraid Docker tab/i }))
    await fireEvent.click(screen.getByRole('checkbox', { name: /Respect Unraid autostart delays/i }))
    await fireEvent.change(screen.getByLabelText(/Default stop timeout/i), { target: { value: '30' } })
    await fireEvent.change(screen.getByLabelText(/Stop timeout.*for plex/i), { target: { value: '120' } })
    await fireEvent.click(screen.getByRole('checkbox', { name: /Keep plex running/i }))
    await fireEvent.click(screen.getByRole('button', { name: /Save Changes/i }))

    await waitFor(() => expect(api.updateJob).toHaveBeenCalled())
    const [, payload] = api.updateJob.mock.calls[0]
    expect(payload).toMatchObject({ container_order: 'unraid', respect_autostart_delays: true, default_stop_timeout_seconds: 30 })
    expect(JSON.parse(payload.items[0].settings)).toMatchObject({ stop_timeout_seconds: 120, no_stop: true })
  })
})
