import { render, screen, fireEvent, waitFor } from '@testing-library/svelte'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { api } from '../../lib/api.js'
import ImportStep from './ImportStep.svelte'

vi.mock('../../lib/api.js', () => ({
  api: {
    listJobs: vi.fn().mockResolvedValue([]),
    listStorage: vi.fn().mockResolvedValue([]),
    browse: vi.fn().mockResolvedValue({ path: '/mnt/user/vault-backups', entries: [] }),
    importMigrationSets: vi.fn(),
    reconstructMigrationJobs: vi.fn(),
  },
}))

const configSession = {
  id: 7,
  source_kind: 'appdata.backup',
  config_path: '/boot/config/plugins/appdata.backup/config.json',
  status: 'needs_attention',
  needs_attention: true,
  schedules: [
    {
      id: 1,
      schedule_key: 'main',
      label: 'Main schedule',
      source_root: '/mnt/user/appdatabackups',
      proposed_production_job_name: 'AppData Backup',
      proposed_dest_name: 'Vault AppData Backups',
      settings_summary: {
        settings_version: 3,
        schedule_key: 'main',
        label: 'Main schedule',
        destination: '/mnt/user/appdatabackups',
        frequency: 'daily',
        frequency_hour: 3,
        frequency_minute: 15,
        container_order: ['plex', 'sonarr'],
      },
      missing_containers: ['retired-app', 'old-db'],
      notes: [
        {
          key: 'hook_scripts',
          category: 'scripts',
          title: 'Custom hook scripts require manual review',
          description: 'Vault never imports or executes migrated scripts automatically.',
        },
        {
          key: 'notifications',
          category: 'notifications',
          title: 'Notification settings differ',
          description: 'Vault manages notifications per-job and globally in Settings.',
        },
      ],
    },
  ],
  sets: [
    {
      id: 11,
      schedule_key: 'main',
      set_name: 'ab_20260115_030000',
      set_state: 'ok',
      size_bytes: 2048,
      available: true,
      imported_restore_point_id: 0,
      warnings: [],
      artifacts: [
        {
          id: 101,
          artifact_name: 'plex.tar.gz',
          artifact_type: 'container_archive',
          available: true,
          supported: true,
          integrity_status: 'verified',
        },
      ],
    },
    {
      id: 12,
      schedule_key: 'main',
      set_name: 'ab_20260116_030000-failed',
      set_state: 'failed',
      size_bytes: 1024,
      available: true,
      imported_restore_point_id: 0,
      warnings: [
        { code: 'set_failed', severity: 'warning', message: 'Backup set ended with errors.' },
      ],
      artifacts: [
        {
          id: 102,
          artifact_name: 'sonarr.tar.zst',
          artifact_type: 'container_archive',
          available: true,
          supported: true,
          integrity_status: 'unverified',
        },
        {
          id: 103,
          artifact_name: 'mystery.bin',
          artifact_type: 'unknown',
          available: true,
          supported: false,
          integrity_status: 'unverified',
        },
      ],
    },
  ],
}

const sampleDestinations = [
  { id: 10, name: 'Local Vault Array', type: 'local', read_only: false, migration_source: '' },
  { id: 11, name: 'Imported AppData Source', type: 'local', read_only: true, migration_source: 'appdata.backup' },
]

const sampleJobs = [
  { id: 20, name: 'Nightly Docker', job_kind: 'standard', source_id: 0 },
  { id: 21, name: 'Imported History', job_kind: 'legacy_history', source_id: 0 },
  { id: 22, name: 'Replicated Peer Job', job_kind: 'standard', source_id: 5 },
]

describe('ImportStep', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.listJobs.mockResolvedValue(sampleJobs)
    api.listStorage.mockResolvedValue(sampleDestinations)
  })

  it('pre-selects all available sets, filters writable destinations, renders non-blocking notes, and submits both sections', async () => {
    const onImport = vi.fn().mockResolvedValue({ imported_sets: 2, reused_sets: 0 })
    const onReconstruct = vi.fn().mockResolvedValue({
      schedules: [{ schedule_key: 'main', mode: 'create_new', production_job_name: 'AppData Backup' }],
    })
    const onComplete = vi.fn()

    const { container } = render(ImportStep, {
      props: {
        session: configSession,
        onImport,
        onReconstruct,
        onComplete,
      },
    })

    // Zero occurrences of "Legacy" or "Production Job" in rendered UI text.
    expect(container.textContent).not.toMatch(/legacy/i)
    expect(container.textContent).not.toMatch(/production job/i)

    // Both available sets checked by default.
    expect(screen.getByLabelText('Select backup set ab_20260115_030000').checked).toBe(true)
    expect(screen.getByLabelText('Select backup set ab_20260116_030000-failed').checked).toBe(true)

    // Partial warnings & non-blocking translation notes visible.
    expect(screen.getByText(/Backup set ended with errors/)).toBeTruthy()
    expect(screen.getByText(/unknown or unsupported format/)).toBeTruthy()
    expect(screen.getByText(/Heads up — translation notes \(2\)/i)).toBeTruthy()
    expect(screen.getByText(/Custom hook scripts require manual review/i)).toBeTruthy()

    // Pre-filled discovered items & translated schedule preview visible in create_new mode.
    expect(screen.getByText(/Daily \(15 3 \* \* \*\)/)).toBeTruthy()
    expect(screen.getByText(/2 containers \(plex, sonarr\)/)).toBeTruthy()

    // Destination dropdown lists only writable destination + Create new destination.
    const destSelect = screen.getByLabelText(/Storage Destination/i)
    await waitFor(() => {
      const optionTexts = Array.from(destSelect.options).map((o) => o.textContent)
      expect(optionTexts).toContain('Local Vault Array (local)')
      expect(optionTexts).toContain('Create new destination…')
      expect(optionTexts.join(' ')).not.toContain('Imported AppData Source')
    })

    // Missing containers toggle is off by default.
    const missingToggle = screen.getByLabelText(/Include missing containers/i)
    expect(missingToggle.checked).toBe(false)

    // Submit runs both import and reconstruct, then calls onComplete.
    await fireEvent.click(screen.getByRole('button', { name: /Import & Continue/i }))

    await waitFor(() => {
      expect(onImport).toHaveBeenCalledWith({
        set_ids: [11, 12],
        confirm_conflicts: false,
      })
      expect(onReconstruct).toHaveBeenCalledWith({
        schedules: [
          {
            schedule_key: 'main',
            mode: 'create_new',
            production_job_name: 'AppData Backup',
            destination_id: 10,
            include_missing_containers: false,
          },
        ],
      })
      expect(onComplete).toHaveBeenCalled()
    })
  })

  it('supports creating a new destination with PathBrowser and rejects source-overlapping paths', async () => {
    const onImport = vi.fn().mockResolvedValue({ imported_sets: 2, reused_sets: 0 })
    const onReconstruct = vi.fn().mockResolvedValue({
      schedules: [{ schedule_key: 'main', mode: 'create_new', production_job_name: 'AppData Backup' }],
    })

    render(ImportStep, {
      props: {
        session: configSession,
        onImport,
        onReconstruct,
      },
    })

    // Wait for mount fetch so dropdown populates before switching to Create new.
    const destSelect = screen.getByLabelText(/Storage Destination/i)
    await waitFor(() => {
      expect(Array.from(destSelect.options).map((o) => o.textContent)).toContain('Local Vault Array (local)')
    })

    // Uncheck all backup sets to test future-job-only submission.
    await fireEvent.click(screen.getByRole('button', { name: /Clear Selection/i }))

    // Switch destination dropdown to "Create new destination…".
    await fireEvent.change(destSelect, { target: { value: '__new__' } })

    const destPathInput = screen.getByLabelText(/New Destination folder/i)

    // Enter overlapping path -> blocked with validation alert.
    await fireEvent.input(destPathInput, { target: { value: '/mnt/user/appdatabackups/sub' } })
    await fireEvent.click(screen.getByRole('button', { name: /Import & Continue/i }))
    expect(screen.getByRole('alert').textContent).toMatch(/must not overlap/i)
    expect(onReconstruct).not.toHaveBeenCalled()

    // Enter valid non-overlapping path -> submits cleanly without calling onImport.
    await fireEvent.input(destPathInput, { target: { value: '/mnt/user/vault-fresh' } })
    await fireEvent.click(screen.getByRole('button', { name: /Import & Continue/i }))

    await waitFor(() => {
      expect(onImport).not.toHaveBeenCalled()
      expect(onReconstruct).toHaveBeenCalledWith({
        schedules: [
          {
            schedule_key: 'main',
            mode: 'create_new',
            production_job_name: 'AppData Backup',
            destination_name: 'Vault AppData Backups',
            destination_type: 'local',
            destination_path: '/mnt/user/vault-fresh',
            include_missing_containers: false,
          },
        ],
      })
    })
  })

  it('supports appending discovered items to an existing writable Vault Job and toggling missing containers', async () => {
    const onReconstruct = vi.fn().mockResolvedValue({
      schedules: [
        {
          schedule_key: 'main',
          mode: 'append_existing',
          production_job_name: 'Nightly Docker',
          added_item_count: 2,
          skipped_duplicate_count: 1,
        },
      ],
    })

    render(ImportStep, {
      props: {
        session: configSession,
        onReconstruct,
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: /Clear Selection/i }))
    await fireEvent.click(screen.getByLabelText(/Add to an existing Vault Job/i))

    // Wait for mount fetch so existing Vault Job dropdown populates.
    const jobSelect = await screen.findByLabelText(/^Existing Vault Job$/i)
    expect(
      screen.getByText(/Adds missing items only — your existing Destination, schedule, and retention stay unchanged/i),
    ).toBeTruthy()

    // Existing Vault Job dropdown excludes Imported History and replicated jobs.
    const jobOptions = Array.from(jobSelect.options).map((o) => o.textContent)
    expect(jobOptions).toEqual(['Nightly Docker'])

    // Toggle Include missing containers on.
    await fireEvent.click(screen.getByLabelText(/Include missing containers/i))
    await fireEvent.click(screen.getByRole('button', { name: /Import & Continue/i }))

    await waitFor(() => {
      expect(onReconstruct).toHaveBeenCalledWith({
        schedules: [
          {
            schedule_key: 'main',
            mode: 'append_existing',
            target_job_id: 20,
            include_missing_containers: true,
          },
        ],
      })
    })
  })

  it('hides future-job configuration with an explanatory note for folder-only scans (no config.json)', async () => {
    const folderOnlySession = {
      ...configSession,
      source_kind: 'manual',
      config_path: '',
      schedules: [
        {
          id: 1,
          schedule_key: 'main',
          label: 'Manual backup source',
          source_root: '/mnt/user/appdatabackups',
          settings_summary: {
            schedule_key: 'main',
            label: 'Manual backup source',
            destination: '/mnt/user/appdatabackups',
          },
        },
      ],
    }

    const onImport = vi.fn().mockResolvedValue({ imported_sets: 2, reused_sets: 0 })
    const onReconstruct = vi.fn()

    render(ImportStep, {
      props: {
        session: folderOnlySession,
        onImport,
        onReconstruct,
      },
    })

    expect(screen.getByText(/Only a backup folder was scanned/i)).toBeTruthy()
    expect(screen.queryByLabelText(/Create a new Vault Job/i)).toBeNull()

    await fireEvent.click(screen.getByRole('button', { name: /Import & Continue/i }))

    await waitFor(() => {
      expect(onImport).toHaveBeenCalledWith({
        set_ids: [11, 12],
        confirm_conflicts: false,
      })
      expect(onReconstruct).not.toHaveBeenCalled()
    })
  })

  it('renders name conflicts and supports custom rename and confirm-suggested resolution', async () => {
    const onImport = vi.fn().mockResolvedValue({ imported_sets: 1, reused_sets: 0 })
    const conflictResult = {
      conflicts: [
        {
          schedule_key: 'main',
          resource_type: 'job',
          proposed_name: 'AppData Backup (Imported)',
          suggested_name: 'AppData Backup (Imported) (Migration #7)',
          existing_id: 3,
          reason: 'A Vault Job with that name already exists and will not be modified.',
        },
      ],
    }

    render(ImportStep, {
      props: {
        session: configSession,
        importResult: conflictResult,
        onImport,
      },
    })

    // Switch future job to Skip so we test import conflict flow cleanly.
    await fireEvent.click(screen.getByLabelText(/Skip for now/i))

    expect(screen.getByText(/Name conflicts require confirmation/i)).toBeTruthy()

    // Confirm suggested names
    await fireEvent.click(screen.getByRole('button', { name: /Confirm & Use Suggested Names/i }))
    expect(onImport).toHaveBeenCalledWith({
      set_ids: [11, 12],
      confirm_conflicts: true,
    })

    // Custom rename via override input
    const input = screen.getByLabelText(/Custom name:/i)
    await fireEvent.input(input, { target: { value: 'My AppData History' } })
    await fireEvent.click(screen.getByRole('button', { name: /Retry with Custom Names/i }))
    expect(onImport).toHaveBeenLastCalledWith({
      set_ids: [11, 12],
      confirm_conflicts: false,
      schedule_overrides: {
        main: { legacy_job_name: 'My AppData History' },
      },
    })
  })

  it('shows source-loss banner and triggers reconnection refresh', async () => {
    const onRefresh = vi.fn()
    const lostSession = {
      ...configSession,
      status: 'source_unavailable',
      sets: [{ ...configSession.sets[0], available: false, imported_restore_point_id: 42 }],
    }

    render(ImportStep, {
      props: {
        session: lostSession,
        onRefresh,
      },
    })

    expect(screen.getByText(/Backup source currently unavailable/i)).toBeTruthy()
    expect(screen.getByText(/preserves all imported Restore Points and prior integrity/i)).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: /Reconnect & Refresh/i }))
    expect(onRefresh).toHaveBeenCalledWith(7)
  })

  it('restores saved production_dest_id and append_existing production_job_id, and uses preview_containers', async () => {
    api.listStorage.mockResolvedValue([
      { id: 10, name: 'First Dest', type: 'local', read_only: false, migration_source: '' },
      { id: 15, name: 'Second Saved Dest', type: 'local', read_only: false, migration_source: '' },
    ])
    api.listJobs.mockResolvedValue([
      { id: 20, name: 'Nightly Docker', job_kind: 'standard', source_id: 0, migration_session_id: 0, storage_dest_id: 10 },
      { id: 25, name: 'AppData Backup', job_kind: 'migration_production', source_id: 0, migration_session_id: 7, storage_dest_id: 15 },
    ])

    const resumedSession = {
      ...configSession,
      schedules: [
        {
          ...configSession.schedules[0],
          schedule_key: 'main',
          label: 'Main schedule',
          production_job_id: 25,
          production_dest_id: 15,
          preview_containers: ['plex'],
        },
        {
          ...configSession.schedules[0],
          id: 2,
          schedule_key: 'extra',
          label: 'Extra schedule',
          production_job_id: 20,
          production_dest_id: 10,
          preview_containers: ['radarr'],
        },
      ],
    }

    render(ImportStep, {
      props: {
        session: resumedSession,
      },
    })

    // Main schedule uses preview_containers (1 container: plex) instead of container_order (plex, sonarr).
    expect(screen.getByText(/1 container \(plex\)/)).toBeTruthy()

    // Extra schedule linked to pre-existing job 20 (migration_session_id !== 7) restores append_existing mode.
    const extraJobSelect = await screen.findByLabelText(/^Existing Vault Job$/i)
    expect(extraJobSelect.value).toBe('20')

    // Main schedule restores saved production_dest_id=15 rather than defaulting to first destination (10).
    const mainDestSelect = screen.getByLabelText(/Storage Destination/i)
    await waitFor(() => {
      expect(mainDestSelect.value).toBe('15')
    })
  })
})
