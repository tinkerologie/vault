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
    getAppdataPath: vi.fn(async () => ({ path: '/mnt/user/appdata', default: '/mnt/user/appdata', snapshot_filesystem: 'zfs' })),
    getFlashPreset: vi.fn(async () => ({ logs_pattern: 'logs', safety_exclusions: [{ pattern: 'prev', reason: 'Previous Unraid OS image' }] })),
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

  it('suggests the Job\'s Container Groups and saves membership and skip_backup (#800)', async () => {
    const items = [
      { id: 1, item_type: 'container', item_name: 'db', item_id: 'cid-db', settings: JSON.stringify({ group: 'stack' }), sort_order: 0 },
      { id: 2, item_type: 'container', item_name: 'vpn', item_id: 'cid-vpn', settings: '{}', sort_order: 1 },
    ]
    const job = { ...standardJob, items }
    api.listJobs.mockResolvedValue([job])
    api.listStorage.mockResolvedValue([writableDest])
    api.getJob.mockResolvedValue({ job, items })
    api.updateJob.mockResolvedValue(job)

    render(Jobs)
    await waitFor(() => expect(screen.getByText('Nightly Docker')).toBeTruthy())
    await fireEvent.click(screen.getByRole('button', { name: /Edit job: Nightly Docker/i }))

    const vpnGroup = /** @type {HTMLInputElement} */ (await screen.findByRole('combobox', { name: /Container Group for vpn/i }))
    const list = /** @type {HTMLDataListElement} */ (document.getElementById(vpnGroup.getAttribute('list') ?? ''))
    expect([...list.options].map((o) => o.value)).toEqual(['stack'])
    await fireEvent.change(vpnGroup, { target: { value: 'stack' } })
    await fireEvent.click(screen.getByRole('checkbox', { name: /Coordinate stop\/start only for vpn/i }))
    await fireEvent.click(screen.getByRole('button', { name: /Save Changes/i }))

    await waitFor(() => expect(api.updateJob).toHaveBeenCalled())
    const [, payload] = api.updateJob.mock.calls[0]
    const byName = Object.fromEntries(payload.items.map((/** @type {any} */ i) => [i.item_name, JSON.parse(i.settings)]))
    expect(byName.vpn).toMatchObject({ group: 'stack', skip_backup: true })
    expect(byName.db).toMatchObject({ group: 'stack' })
  })

  it('saves a SQLite Online Backup opt-out for a container kept running (#791)', async () => {
    const item = { id: 1, item_type: 'container', item_name: 'plex', item_id: 'cid-plex', settings: '{"no_stop":true}', sort_order: 0 }
    const job = { ...standardJob, items: [item] }
    api.listJobs.mockResolvedValue([job])
    api.listStorage.mockResolvedValue([writableDest])
    api.getJob.mockResolvedValue({ job, items: [item] })
    api.updateJob.mockResolvedValue(job)

    render(Jobs)
    await waitFor(() => expect(screen.getByText('Nightly Docker')).toBeTruthy())
    await fireEvent.click(screen.getByRole('button', { name: /Edit job: Nightly Docker/i }))

    const sqlite = await screen.findByRole('checkbox', { name: /SQLite Online Backup for plex/i })
    expect(sqlite.checked).toBe(true)
    await fireEvent.click(sqlite)
    await fireEvent.click(screen.getByRole('button', { name: /Save Changes/i }))

    await waitFor(() => expect(api.updateJob).toHaveBeenCalled())
    const [, payload] = api.updateJob.mock.calls[0]
    expect(JSON.parse(payload.items[0].settings)).toMatchObject({ no_stop: true, sqlite_online_backup: false })
  })

  it('saves Snapshot-and-Resume and its per-container override (#799)', async () => {
    const item = { id: 1, item_type: 'container', item_name: 'plex', item_id: 'cid-plex', settings: '{}', sort_order: 0 }
    const job = { ...standardJob, snapshot_resume: false, items: [item] }
    api.listJobs.mockResolvedValue([job])
    api.listStorage.mockResolvedValue([writableDest])
    api.getJob.mockResolvedValue({ job, items: [item] })
    api.updateJob.mockResolvedValue(job)

    render(Jobs)
    await waitFor(() => expect(screen.getByText('Nightly Docker')).toBeTruthy())
    await fireEvent.click(screen.getByRole('button', { name: /Edit job: Nightly Docker/i }))

    const toggle = await screen.findByRole('checkbox', { name: 'Snapshot-and-Resume' })
    expect(toggle.checked).toBe(false)
    expect(await screen.findByTestId('snapshot-resume-hint')).toBeTruthy()
    await fireEvent.click(toggle)
    await fireEvent.change(screen.getByLabelText(/Snapshot-and-Resume for plex/i), { target: { value: 'off' } })
    await fireEvent.click(screen.getByRole('button', { name: /Save Changes/i }))

    await waitFor(() => expect(api.updateJob).toHaveBeenCalled())
    const [, payload] = api.updateJob.mock.calls[0]
    expect(payload.snapshot_resume).toBe(true)
    expect(JSON.parse(payload.items[0].settings)).toMatchObject({ snapshot_resume: 'off' })
  })

  it('saves auto-update and its per-container override (#801)', async () => {
    const item = { id: 1, item_type: 'container', item_name: 'plex', item_id: 'cid-plex', settings: '{}', sort_order: 0 }
    const job = { ...standardJob, auto_update_containers: false, items: [item] }
    api.listJobs.mockResolvedValue([job])
    api.listStorage.mockResolvedValue([writableDest])
    api.getJob.mockResolvedValue({ job, items: [item] })
    api.updateJob.mockResolvedValue(job)

    render(Jobs)
    await waitFor(() => expect(screen.getByText('Nightly Docker')).toBeTruthy())
    await fireEvent.click(screen.getByRole('button', { name: /Edit job: Nightly Docker/i }))

    const toggle = await screen.findByRole('checkbox', { name: 'Auto-update containers after backup' })
    expect(toggle.checked).toBe(false)
    await fireEvent.click(toggle)
    await fireEvent.change(screen.getByLabelText(/Auto-update for plex/i), { target: { value: 'off' } })
    await fireEvent.change(screen.getByLabelText(/Keep running for/i), { target: { value: '120' } })
    await fireEvent.click(screen.getByRole('button', { name: /Save Changes/i }))

    await waitFor(() => expect(api.updateJob).toHaveBeenCalled())
    const [, payload] = api.updateJob.mock.calls[0]
    expect(payload.auto_update_containers).toBe(true)
    expect(payload.auto_update_observe_seconds).toBe(120)
    expect(JSON.parse(payload.items[0].settings)).toMatchObject({ auto_update: 'off' })
  })
})

describe('Jobs page — Flash Drive Backup (#796)', () => {
  const flashItem = { id: 5, item_type: 'folder', item_name: 'Flash Drive', item_id: '', settings: '{"path":"/boot","preset":"flash"}', sort_order: 0 }
  const flashJob = { ...standardJob, id: 201, name: 'Flash nightly', encryption: 'none', items: [flashItem] }
  const dedupDest = { ...writableDest, id: 11, name: 'Dedup', dedup_enabled: true }

  it('warns on the Job card when the Flash Drive goes to an unencrypted Destination', async () => {
    api.listJobs.mockResolvedValue([flashJob])
    api.listStorage.mockResolvedValue([writableDest])
    render(Jobs)
    expect(await screen.findByText('Flash Drive Backup not encrypted')).toBeTruthy()
  })

  it('does not warn for a Deduplicated Destination or an age-encrypted Job', async () => {
    api.listJobs.mockResolvedValue([
      { ...flashJob, storage_dest_id: 11 },
      { ...flashJob, id: 202, name: 'Flash age', encryption: 'age' },
    ])
    api.listStorage.mockResolvedValue([writableDest, dedupDest])
    render(Jobs)
    await screen.findByText('Flash age')
    expect(screen.queryByText('Flash Drive Backup not encrypted')).toBeNull()
  })

  it('edits the scope in the Job Editor and keeps the legacy item a folder with the flash preset', async () => {
    api.listJobs.mockResolvedValue([flashJob])
    api.listStorage.mockResolvedValue([writableDest])
    api.getJob.mockResolvedValue({ job: flashJob, items: [flashItem] })
    api.updateJob.mockResolvedValue(flashJob)
    render(Jobs)

    await fireEvent.click(await screen.findByRole('button', { name: /Edit job: Flash nightly/i }))
    await screen.findByLabelText(/Job Name/i)
    expect(screen.getAllByText(/Flash Drive Backup without encryption/).length).toBeGreaterThan(0)

    await fireEvent.click(await screen.findByRole('radio', { name: /Configuration only/ }))
    expect(await screen.findByRole('list', { name: 'Always excluded for safety' })).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: /Save Changes/i }))

    await waitFor(() => expect(api.updateJob).toHaveBeenCalled())
    const [, saved] = api.updateJob.mock.calls[0]
    expect(saved.items[0].item_type).toBe('folder')
    expect(JSON.parse(saved.items[0].settings)).toMatchObject({ path: '/boot', preset: 'flash', flash_scope: 'config' })
  })

  it('shows cold VM shutdown options only in cold mode and saves them (#836)', async () => {
    const item = { id: 1, item_type: 'vm', item_name: 'win11', item_id: 'win11', settings: '{}', sort_order: 0 }
    const job = { ...standardJob, name: 'VM Nightly', vm_mode: 'snapshot', vm_shutdown_timeout_seconds: 300, vm_shutdown_failure_policy: 'force', items: [item] }
    api.listJobs.mockResolvedValue([job])
    api.listStorage.mockResolvedValue([writableDest])
    api.getJob.mockResolvedValue({ job, items: [item] })
    api.updateJob.mockResolvedValue(job)

    render(Jobs)
    await waitFor(() => expect(screen.getByText('VM Nightly')).toBeTruthy())
    await fireEvent.click(screen.getByRole('button', { name: /Edit job: VM Nightly/i }))
    await screen.findByRole('button', { name: /Save Changes/i })
    expect(screen.queryByLabelText(/Graceful shutdown timeout/i)).toBeNull()

    await fireEvent.click(screen.getByRole('radio', { name: /Cold/i }))
    const timeout = await screen.findByLabelText(/Graceful shutdown timeout/i)
    expect(timeout.value).toBe('300')
    expect(screen.getByRole('radio', { name: /Force power-off and continue/i }).checked).toBe(true)
    await fireEvent.change(timeout, { target: { value: '900' } })
    await fireEvent.click(screen.getByRole('radio', { name: /Abort backup and notify/i }))
    await fireEvent.click(screen.getByRole('button', { name: /Save Changes/i }))

    await waitFor(() => expect(api.updateJob).toHaveBeenCalled())
    const [, payload] = api.updateJob.mock.calls[0]
    expect(payload).toMatchObject({ vm_mode: 'cold', vm_shutdown_timeout_seconds: 900, vm_shutdown_failure_policy: 'abort' })
  })

  it('schedules Restore Drills with the weekly preset and keeps manual only by default (#795)', async () => {
    const item = { id: 1, item_type: 'container', item_name: 'postgres', item_id: 'postgres', settings: '{}', sort_order: 0 }
    const job = { ...standardJob, name: 'Databases', drill_schedule: '', items: [item] }
    api.listJobs.mockResolvedValue([job])
    api.listStorage.mockResolvedValue([writableDest])
    api.getJob.mockResolvedValue({ job, items: [item] })
    api.updateJob.mockResolvedValue(job)

    render(Jobs)
    await waitFor(() => expect(screen.getByText('Databases')).toBeTruthy())
    await fireEvent.click(screen.getByRole('button', { name: /Edit job: Databases/i }))
    await screen.findByRole('button', { name: /Save Changes/i })
    const toggle = screen.getByRole('checkbox', { name: 'Run Restore Drills on a schedule' })
    expect(toggle.checked).toBe(false)
    await fireEvent.click(toggle)
    expect(screen.getByRole('button', { name: 'Use weekly preset (Sunday 05:00)' }).getAttribute('aria-pressed')).toBe('true')
    await fireEvent.click(screen.getByRole('button', { name: /Save Changes/i }))

    await waitFor(() => expect(api.updateJob).toHaveBeenCalled())
    const [, payload] = api.updateJob.mock.calls[0]
    expect(payload.drill_schedule).toBe('0 5 * * 0')
  })

  it('loads a saved drill schedule and clears it to manual only (#795)', async () => {
    const item = { id: 1, item_type: 'container', item_name: 'postgres', item_id: 'postgres', settings: '{}', sort_order: 0 }
    const job = { ...standardJob, name: 'Databases', drill_schedule: '0 3 * * 1', items: [item] }
    api.listJobs.mockResolvedValue([job])
    api.listStorage.mockResolvedValue([writableDest])
    api.getJob.mockResolvedValue({ job, items: [item] })
    api.updateJob.mockResolvedValue(job)

    render(Jobs)
    await waitFor(() => expect(screen.getByText('Databases')).toBeTruthy())
    await fireEvent.click(screen.getByRole('button', { name: /Edit job: Databases/i }))
    await screen.findByRole('button', { name: /Save Changes/i })
    const toggle = screen.getByRole('checkbox', { name: 'Run Restore Drills on a schedule' })
    expect(toggle.checked).toBe(true)
    await fireEvent.click(toggle)
    await fireEvent.click(screen.getByRole('button', { name: /Save Changes/i }))
    await waitFor(() => expect(api.updateJob).toHaveBeenCalled())
    expect(api.updateJob.mock.calls[0][1].drill_schedule).toBe('')
  })
})

describe('Jobs page — MongoDB and Redis/Valkey Database Dumps (#792)', () => {
  it('offers the Database Dump for MongoDB and Valkey containers and saves the opt-in', async () => {
    const items = [
      { id: 1, item_type: 'container', item_name: 'unifi-db', item_id: 'cid-mongo', settings: '{"database_kind":"mongodb"}', sort_order: 0 },
      { id: 2, item_type: 'container', item_name: 'cache', item_id: 'cid-valkey', settings: '{"database_kind":"valkey","database_dump":true}', sort_order: 1 },
      { id: 3, item_type: 'container', item_name: 'plex', item_id: 'cid-plex', settings: '{}', sort_order: 2 },
    ]
    const job = { ...standardJob, items }
    api.listJobs.mockResolvedValue([job])
    api.listStorage.mockResolvedValue([writableDest])
    api.getJob.mockResolvedValue({ job, items })
    api.updateJob.mockResolvedValue(job)

    render(Jobs)
    await waitFor(() => expect(screen.getByText('Nightly Docker')).toBeTruthy())
    await fireEvent.click(screen.getByRole('button', { name: /Edit job: Nightly Docker/i }))

    const mongo = await screen.findByRole('checkbox', { name: 'Also save a MongoDB Database Dump for unifi-db' })
    const valkey = screen.getByRole('checkbox', { name: 'Also save a Valkey Database Dump for cache' })
    expect(mongo.checked).toBe(false)
    expect(valkey.checked).toBe(true)
    expect(screen.queryByRole('checkbox', { name: /Database Dump for plex/ })).toBeNull()

    await fireEvent.click(mongo)
    await fireEvent.click(valkey)
    await fireEvent.click(screen.getByRole('button', { name: /Save Changes/i }))

    await waitFor(() => expect(api.updateJob).toHaveBeenCalled())
    const [, payload] = api.updateJob.mock.calls[0]
    const byName = Object.fromEntries(payload.items.map((i) => [i.item_name, JSON.parse(i.settings)]))
    expect(byName['unifi-db']).toMatchObject({ database_kind: 'mongodb', database_dump: true })
    expect(byName.cache.database_dump).toBeUndefined()
  })

  it('saves a custom Restore Drill image for a dumped container (#855)', async () => {
    const items = [
      { id: 1, item_type: 'container', item_name: 'pg', item_id: 'cid-pg', settings: '{"database_kind":"postgres","database_dump":true}', sort_order: 0 },
      { id: 2, item_type: 'container', item_name: 'cache', item_id: 'cid-valkey', settings: '{"database_kind":"valkey","database_dump":true,"drill_image":"valkey/valkey:8"}', sort_order: 1 },
      { id: 3, item_type: 'container', item_name: 'unifi-db', item_id: 'cid-mongo', settings: '{"database_kind":"mongodb"}', sort_order: 2 },
    ]
    const job = { ...standardJob, items }
    api.listJobs.mockResolvedValue([job])
    api.listStorage.mockResolvedValue([writableDest])
    api.getJob.mockResolvedValue({ job, items })
    api.updateJob.mockResolvedValue(job)

    render(Jobs)
    await waitFor(() => expect(screen.getByText('Nightly Docker')).toBeTruthy())
    await fireEvent.click(screen.getByRole('button', { name: /Edit job: Nightly Docker/i }))

    const pg = await screen.findByLabelText('Restore Drill image for pg (optional)')
    const cache = screen.getByLabelText('Restore Drill image for cache (optional)')
    expect(cache.value).toBe('valkey/valkey:8')
    // Only a container with a Database Dump has one.
    expect(screen.queryByLabelText(/Restore Drill image for unifi-db/)).toBeNull()

    await fireEvent.change(pg, { target: { value: 'postgres:17' } })
    await fireEvent.change(cache, { target: { value: '' } })
    await fireEvent.click(screen.getByRole('button', { name: /Save Changes/i }))

    await waitFor(() => expect(api.updateJob).toHaveBeenCalled())
    const [, payload] = api.updateJob.mock.calls[0]
    const byName = Object.fromEntries(payload.items.map((i) => [i.item_name, JSON.parse(i.settings)]))
    expect(byName.pg.drill_image).toBe('postgres:17')
    expect(byName.cache.drill_image).toBeUndefined()
  })

  it('blocks saving while a Restore Drill image is invalid (#855)', async () => {
    const items = [
      { id: 1, item_type: 'container', item_name: 'pg', item_id: 'cid-pg', settings: '{"database_kind":"postgres","database_dump":true,"drill_image":"postgres:16"}', sort_order: 0 },
    ]
    const job = { ...standardJob, items }
    api.listJobs.mockResolvedValue([job])
    api.listStorage.mockResolvedValue([writableDest])
    api.getJob.mockResolvedValue({ job, items })
    api.updateJob.mockResolvedValue(job)

    render(Jobs)
    await waitFor(() => expect(screen.getByText('Nightly Docker')).toBeTruthy())
    await fireEvent.click(screen.getByRole('button', { name: /Edit job: Nightly Docker/i }))

    const pg = await screen.findByLabelText('Restore Drill image for pg (optional)')
    await fireEvent.input(pg, { target: { value: 'bad image' } })
    await fireEvent.change(pg, { target: { value: 'bad image' } })
    await fireEvent.click(screen.getByRole('button', { name: /Save Changes/i }))
    await waitFor(() => expect(screen.getByText(/Fix the Restore Drill image for pg/)).toBeTruthy())
    expect(api.updateJob).not.toHaveBeenCalled()

    await fireEvent.input(pg, { target: { value: 'postgres:17' } })
    await fireEvent.change(pg, { target: { value: 'postgres:17' } })
    await fireEvent.click(screen.getByRole('button', { name: /Save Changes/i }))
    await waitFor(() => expect(api.updateJob).toHaveBeenCalled())
    const [, payload] = api.updateJob.mock.calls[0]
    expect(JSON.parse(payload.items[0].settings).drill_image).toBe('postgres:17')
  })

  it('clears stale invalid drill image state when Database Dump is toggled off and back on (#860)', async () => {
    const items = [
      { id: 1, item_type: 'container', item_name: 'pg', item_id: 'cid-pg', settings: '{"database_kind":"postgres","database_dump":true,"drill_image":"postgres:16"}', sort_order: 0 },
    ]
    const job = { ...standardJob, items }
    api.listJobs.mockResolvedValue([job])
    api.listStorage.mockResolvedValue([writableDest])
    api.getJob.mockResolvedValue({ job, items })
    api.updateJob.mockResolvedValue(job)

    render(Jobs)
    await waitFor(() => expect(screen.getByText('Nightly Docker')).toBeTruthy())
    await fireEvent.click(screen.getByRole('button', { name: /Edit job: Nightly Docker/i }))

    const pg = await screen.findByLabelText('Restore Drill image for pg (optional)')
    await fireEvent.input(pg, { target: { value: 'bad image' } })
    await fireEvent.change(pg, { target: { value: 'bad image' } })
    await fireEvent.click(screen.getByRole('button', { name: /Save Changes/i }))
    await waitFor(() => expect(screen.getByText(/Fix the Restore Drill image for pg/)).toBeTruthy())
    expect(api.updateJob).not.toHaveBeenCalled()

    const dumpToggle = screen.getByRole('checkbox', { name: /Database Dump for pg/i })
    await fireEvent.click(dumpToggle) // off
    expect(screen.queryByLabelText('Restore Drill image for pg (optional)')).toBeNull()
    await fireEvent.click(dumpToggle) // back on

    const remounted = await screen.findByLabelText('Restore Drill image for pg (optional)')
    expect(remounted.value).toBe('postgres:16')
    expect(screen.queryByText(/Fix the Restore Drill image for pg/)).toBeNull()

    await fireEvent.click(screen.getByRole('button', { name: /Save Changes/i }))
    await waitFor(() => expect(api.updateJob).toHaveBeenCalled())
    const [, payload] = api.updateJob.mock.calls[0]
    expect(JSON.parse(payload.items[0].settings).drill_image).toBe('postgres:16')
  })
})
