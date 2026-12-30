import { render, screen, fireEvent, waitFor, within } from '@testing-library/svelte'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { api } from '../../lib/api.js'
import ImportStep from './ImportStep.svelte'

vi.mock('../../lib/api.js', () => ({
  api: {
    listJobs: vi.fn().mockResolvedValue([]),
    listStorage: vi.fn().mockResolvedValue([]),
    createStorage: vi.fn(),
    pathExists: vi.fn(async () => ({ exists: true, is_dir: true })),
    testStorageConfig: vi.fn(),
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
        flash_backup: true,
        include_files: ['/mnt/user/custom-configs'],
        container_order: ['__grp__media', 'sonarr'],
        container_overrides: {
          plex: { skip: 'no', group: 'media' },
          sonarr: { skip: 'no' },
          'retired-app': { skip: 'no', group: 'old-stack' },
        },
      },
      missing_containers: ['retired-app'],
      preview_items: [
        { key: 'container:plex', item_type: 'container', item_name: 'plex', group: 'media', stale: false, pre_checked: true },
        { key: 'container:sonarr', item_type: 'container', item_name: 'sonarr', group: '', stale: false, pre_checked: true },
        { key: 'container:retired-app', item_type: 'container', item_name: 'retired-app', group: 'old-stack', stale: true, pre_checked: false },
        { key: 'flash:/boot', item_type: 'folder', item_name: 'Flash Drive', path: '/boot', preset: 'flash', stale: false, pre_checked: true },
        { key: 'folder:/mnt/user/custom-configs', item_type: 'folder', item_name: 'custom-configs', path: '/mnt/user/custom-configs', preset: '', stale: false, pre_checked: true },
      ],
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
  { id: 10, name: 'Local Vault Array', type: 'local', config: '{"path":"/mnt/user/vault-backups"}', read_only: false, migration_source: '' },
  { id: 11, name: 'Imported AppData Source', type: 'local', config: '{"path":"/mnt/user/appdatabackups"}', read_only: true, migration_source: 'appdata.backup' },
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

  it('defaults to unified Migrate & Convert, starts Destination unselected, renders checklist with groups/stale/flash/folders, and commits only checked items', async () => {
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

    // Default mode is Convert to a new Vault Job.
    expect(screen.getByLabelText(/Convert to a new Vault Job/i).checked).toBe(true)

    // Both available sets checked by default.
    expect(screen.getByLabelText('Select backup set ab_20260115_030000').checked).toBe(true)
    expect(screen.getByLabelText('Select backup set ab_20260116_030000-failed').checked).toBe(true)

    // Partial warnings & non-blocking translation notes visible.
    expect(screen.getByText(/Backup set ended with errors/)).toBeTruthy()
    expect(screen.getByText(/unknown or unsupported format/)).toBeTruthy()
    expect(screen.getByText(/Heads up — translation notes \(2\)/i)).toBeTruthy()
    expect(screen.getByText(/Custom hook scripts require manual review/i)).toBeTruthy()
    expect(screen.getByText(/Daily \(15 3 \* \* \*\)/)).toBeTruthy()

    // Checklist displays containers (with Container Group & Stale Item badges), Flash Drive Backup, and extra folder.
    expect(screen.getByText('Group: media')).toBeTruthy()
    expect(screen.getByText('Group: old-stack')).toBeTruthy()
    expect(screen.getByText('Stale Item')).toBeTruthy()
    expect(screen.getByLabelText('Include container plex').checked).toBe(true)
    expect(screen.getByLabelText('Include container sonarr').checked).toBe(true)
    expect(screen.getByLabelText('Include container retired-app').checked).toBe(false)
    expect(screen.getByLabelText('Include Flash Drive Backup').checked).toBe(true)
    expect(screen.getByLabelText('Include folder custom-configs').checked).toBe(true)

    // Destination dropdown starts UNSELECTED and filters out read-only destination.
    const destSelect = screen.getByLabelText(/Storage Destination/i)
    await waitFor(() => {
      const optionTexts = Array.from(destSelect.options).map((o) => o.textContent)
      expect(optionTexts).toContain('Select a writable Destination…')
      expect(optionTexts).toContain('Local Vault Array (local)')
      expect(optionTexts.join(' ')).not.toContain('Imported AppData Source')
    })
    expect(destSelect.value).toBe('')

    // Attempting to submit without picking a Destination is blocked.
    await fireEvent.click(screen.getByRole('button', { name: /Migrate & Convert/i }))
    expect(screen.getByRole('alert').textContent).toMatch(/Select a writable Destination/i)
    expect(onImport).not.toHaveBeenCalled()
    expect(onReconstruct).not.toHaveBeenCalled()

    // Uncheck sonarr in checklist, pick writable Destination, and submit.
    await fireEvent.click(screen.getByLabelText('Include container sonarr'))
    await fireEvent.change(destSelect, { target: { value: '10' } })
    await fireEvent.click(screen.getByRole('button', { name: /Migrate & Convert/i }))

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
            selected_item_keys: [
              'container:plex',
              'flash:/boot',
              'folder:/mnt/user/custom-configs',
            ],
          },
        ],
      })
      expect(onComplete).toHaveBeenCalled()
    })
  })

  // A Destination that the daemon refuses as a Primary is not in the list.
  it('does not select a created Destination that cannot be a Primary', async () => {
    api.createStorage.mockResolvedValue({ id: 43, name: 'Backup Server', type: 'pbs', config: '{}', supports: { primary: false } })
    render(ImportStep, { props: { session: configSession, onImport: vi.fn(), onReconstruct: vi.fn() } })
    const destSelect = screen.getByLabelText(/Storage Destination/i)
    const before = destSelect.value
    await fireEvent.click(screen.getByRole('button', { name: /Create new destination/i }))
    const dialog = await screen.findByRole('dialog', { name: /Create Storage Destination/i })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Proxmox Backup Server' }))
    for (const [label, value] of [['Name', 'Backup Server'], ['Host', 'pbs.example.com'], ['Datastore', 'store'], ['API token ID', 'vault@pbs!unraid'], ['API token secret', 'typed']]) {
      await fireEvent.input(within(dialog).getByLabelText(label), { target: { value } })
    }
    await fireEvent.click(within(dialog).getByRole('button', { name: /Create Destination/i }))
    await waitFor(() => expect(screen.queryByRole('dialog', { name: /Create Storage Destination/i })).toBeNull())
    expect(api.createStorage).toHaveBeenCalled()
    expect(destSelect.value).toBe(before)
  })

  it('opens full StorageForm modal for Create new destination, rejects legacy-overlapping local path, auto-selects created destination, and skips history when zero sets selected', async () => {
    const onImport = vi.fn()
    const onReconstruct = vi.fn().mockResolvedValue({
      schedules: [{ schedule_key: 'main', mode: 'create_new', production_job_name: 'AppData Backup' }],
    })
    api.createStorage.mockResolvedValue({
      id: 42,
      name: 'Fresh Vault S3',
      type: 's3',
      config: '{"bucket":"vault-bkp","region":"us-east-1"}',
      read_only: false,
      migration_source: '',
    })

    render(ImportStep, {
      props: {
        session: configSession,
        onImport,
        onReconstruct,
      },
    })

    // Uncheck all backup sets -> zero-set config-only migration.
    await fireEvent.click(screen.getByRole('button', { name: /Clear Selection/i }))

    // Open Create new destination modal.
    await fireEvent.click(screen.getByRole('button', { name: /Create new destination/i }))
    const dialog = await screen.findByRole('dialog', { name: /Create Storage Destination/i })

    // Verify all 6 storage destination types are available inside StorageForm.
    expect(within(dialog).getByRole('button', { name: /Local Path/i })).toBeTruthy()
    expect(within(dialog).getByRole('button', { name: /SFTP/i })).toBeTruthy()
    expect(within(dialog).getByRole('button', { name: /SMB/i })).toBeTruthy()
    expect(within(dialog).getByRole('button', { name: /NFS/i })).toBeTruthy()
    expect(within(dialog).getByRole('button', { name: /WebDAV/i })).toBeTruthy()
    expect(within(dialog).getByRole('button', { name: /S3/i })).toBeTruthy()

    // Enter a local path overlapping the AppData Backup folder -> blocked inside StorageForm.
    const nameInput = within(dialog).getByLabelText(/^Name$/i)
    await fireEvent.input(nameInput, { target: { value: 'Bad Overlap' } })
    const pathInput = within(dialog).getByLabelText(/^Path$/i)
    await fireEvent.input(pathInput, { target: { value: '/mnt/user/appdatabackups/nested' } })
    expect(within(dialog).getByTestId('local-path-hint').textContent).toMatch(/must not overlap/i)
    await fireEvent.click(within(dialog).getByRole('button', { name: /Create Destination/i }))
    expect(api.createStorage).not.toHaveBeenCalled()

    // Switch to S3 and create a new S3 Destination -> auto-selected in dropdown.
    await fireEvent.click(within(dialog).getByRole('button', { name: /S3/i }))
    await fireEvent.input(within(dialog).getByLabelText('Bucket'), { target: { value: 'vault' } })
    await fireEvent.input(within(dialog).getByLabelText('Region'), { target: { value: 'us-east-1' } })
    await fireEvent.input(nameInput, { target: { value: 'Fresh Vault S3' } })
    await fireEvent.click(within(dialog).getByRole('button', { name: /Create Destination/i }))

    const destSelect = screen.getByLabelText(/Storage Destination/i)
    await waitFor(() => {
      expect(api.createStorage).toHaveBeenCalled()
      expect(destSelect.value).toBe('42')
    })

    // Submit with zero backup sets selected -> calls ONLY onReconstruct (never onImport).
    await fireEvent.click(screen.getByRole('button', { name: /Convert to Vault Job/i }))
    await waitFor(() => {
      expect(onImport).not.toHaveBeenCalled()
      expect(onReconstruct).toHaveBeenCalledWith({
        schedules: [
          {
            schedule_key: 'main',
            mode: 'create_new',
            production_job_name: 'AppData Backup',
            destination_id: 42,
            selected_item_keys: [
              'container:plex',
              'container:sonarr',
              'flash:/boot',
              'folder:/mnt/user/custom-configs',
            ],
          },
        ],
      })
    })
  })

  it('supports Append to an existing Vault Job with explicit checklist selection (including Stale Items)', async () => {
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
    await fireEvent.click(screen.getByLabelText(/Append to an existing Vault Job/i))

    const jobSelect = await screen.findByLabelText(/^Existing Vault Job$/i)
    expect(
      screen.getByText(/Appends selected items only — your existing Destination, schedule, and retention stay unchanged/i),
    ).toBeTruthy()
    expect(Array.from(jobSelect.options).map((o) => o.textContent)).toEqual(['Nightly Docker'])

    // Check the stale container in the checklist and uncheck Flash Drive Backup.
    await fireEvent.click(screen.getByLabelText('Include container retired-app'))
    await fireEvent.click(screen.getByLabelText('Include Flash Drive Backup'))
    await fireEvent.click(screen.getByRole('button', { name: /Convert to Vault Job/i }))

    await waitFor(() => {
      expect(onReconstruct).toHaveBeenCalledWith({
        schedules: [
          {
            schedule_key: 'main',
            mode: 'append_existing',
            target_job_id: 20,
            selected_item_keys: [
              'container:plex',
              'container:sonarr',
              'container:retired-app',
              'folder:/mnt/user/custom-configs',
            ],
          },
        ],
      })
    })
  })

  it('blocks submission when zero items are checked in the checklist', async () => {
    const onReconstruct = vi.fn()
    render(ImportStep, {
      props: {
        session: configSession,
        onReconstruct,
      },
    })

    const destSelect = screen.getByLabelText(/Storage Destination/i)
    await waitFor(() => {
      expect(Array.from(destSelect.options).map((o) => o.textContent)).toContain('Local Vault Array (local)')
    })
    await fireEvent.change(destSelect, { target: { value: '10' } })
    await fireEvent.click(screen.getByRole('button', { name: /^Clear$/i }))
    await fireEvent.click(screen.getByRole('button', { name: /Migrate & Convert/i }))

    expect(screen.getByRole('alert').textContent).toMatch(/Select at least one item/i)
    expect(onReconstruct).not.toHaveBeenCalled()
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
    expect(screen.queryByLabelText(/Convert to a new Vault Job/i)).toBeNull()

    await fireEvent.click(screen.getByRole('button', { name: /Import History & Continue/i }))

    await waitFor(() => {
      expect(onImport).toHaveBeenCalledWith({
        set_ids: [11, 12],
        confirm_conflicts: false,
      })
      expect(onReconstruct).not.toHaveBeenCalled()
    })
  })

  it('enables unified Migrate & Convert for folder-only sessions with inferred ab_* container candidates and stale badges', async () => {
    const folderInferredSession = {
      ...configSession,
      source_kind: 'manual',
      config_path: '',
      schedules: [
        {
          id: 1,
          schedule_key: 'main',
          label: 'Manual backup source',
          source_root: '/mnt/user/appdatabackups',
          proposed_production_job_name: 'AppData Backup',
          settings_summary: {
            schedule_key: 'main',
            label: 'Manual backup source',
            destination: '/mnt/user/appdatabackups',
          },
          missing_containers: ['retired-app'],
          preview_items: [
            { key: 'container:plex', item_type: 'container', item_name: 'plex', stale: false, pre_checked: true },
            { key: 'container:retired-app', item_type: 'container', item_name: 'retired-app', stale: true, pre_checked: false },
          ],
        },
      ],
    }

    const onImport = vi.fn().mockResolvedValue({ imported_sets: 2, reused_sets: 0 })
    const onReconstruct = vi.fn().mockResolvedValue({
      schedules: [{ schedule_key: 'main', mode: 'create_new', production_job_name: 'AppData Backup' }],
    })

    const { container } = render(ImportStep, {
      props: {
        session: folderInferredSession,
        onImport,
        onReconstruct,
      },
    })

    expect(container.textContent).not.toMatch(/legacy/i)
    expect(screen.getByText(/inferred from discovered/i)).toBeTruthy()
    expect(screen.getByLabelText(/Convert to a new Vault Job/i).checked).toBe(true)
    expect(screen.getByLabelText('Include container plex').checked).toBe(true)
    expect(screen.getByLabelText('Include container retired-app').checked).toBe(false)
    expect(screen.getByText('Stale Item')).toBeTruthy()

    const destSelect = screen.getByLabelText(/Storage Destination/i)
    await waitFor(() => {
      expect(Array.from(destSelect.options).map((o) => o.textContent)).toContain('Local Vault Array (local)')
    })
    expect(destSelect.value).toBe('')

    await fireEvent.change(destSelect, { target: { value: '10' } })
    await fireEvent.click(screen.getByRole('button', { name: /Migrate & Convert/i }))

    await waitFor(() => {
      expect(onImport).toHaveBeenCalled()
      expect(onReconstruct).toHaveBeenCalledWith({
        schedules: [
          {
            schedule_key: 'main',
            mode: 'create_new',
            production_job_name: 'AppData Backup',
            destination_id: 10,
            selected_item_keys: ['container:plex'],
          },
        ],
      })
    })
  })

  it('renders name conflicts and supports custom rename and confirm-suggested resolution in Import history only mode', async () => {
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

    await fireEvent.click(screen.getByLabelText(/Import history only/i))
    expect(screen.getByText(/Name conflicts require confirmation/i)).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: /Confirm & Use Suggested Names/i }))
    expect(onImport).toHaveBeenCalledWith({
      set_ids: [11, 12],
      confirm_conflicts: true,
    })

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

  it('restores saved production_dest_id and append_existing production_job_id when resuming', async () => {
    api.listStorage.mockResolvedValue([
      { id: 10, name: 'First Dest', type: 'local', config: '{"path":"/mnt/user/v1"}', read_only: false, migration_source: '' },
      { id: 15, name: 'Second Saved Dest', type: 'local', config: '{"path":"/mnt/user/v2"}', read_only: false, migration_source: '' },
    ])
    api.listJobs.mockResolvedValue([
      { id: 20, name: 'Nightly Docker', job_kind: 'standard', source_id: 0, migration_session_id: 0, storage_dest_id: 10 },
      { id: 25, name: 'AppData Backup', job_kind: 'standard', source_id: 0, migration_session_id: 7, storage_dest_id: 15 },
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
        },
        {
          ...configSession.schedules[0],
          id: 2,
          schedule_key: 'extra',
          label: 'Extra schedule',
          production_job_id: 20,
          production_dest_id: 10,
        },
      ],
    }

    render(ImportStep, { props: { session: resumedSession } })

    await waitFor(() => {
      const extraJobSelect = screen.getByLabelText(/^Existing Vault Job$/i)
      expect(extraJobSelect.value).toBe('20')
      const destSelect = screen.getByLabelText(/Storage Destination/i)
      expect(destSelect.value).toBe('15')
    })
  })

  it('skips schedules with an authoritative empty preview_items list instead of creating an empty Job', async () => {
    const onImport = vi.fn().mockResolvedValue({ imported_count: 1, legacy_jobs: [], conflicts: [] })
    const onReconstruct = vi.fn()
    const emptyPreviewSession = {
      ...configSession,
      schedules: [
        {
          ...configSession.schedules[0],
          preview_items: [],
          settings_summary: {
            ...configSession.schedules[0].settings_summary,
            include_files: ['/etc/shadow'],
          },
        },
      ],
    }

    render(ImportStep, {
      props: {
        session: emptyPreviewSession,
        onImport,
        onReconstruct,
      },
    })

    await waitFor(() => {
      expect(api.listStorage).toHaveBeenCalled()
    })

    const submitBtn = screen.getByRole('button', { name: /Import History & Continue/i })
    await fireEvent.click(submitBtn)

    await waitFor(() => {
      expect(onImport).toHaveBeenCalledTimes(1)
    })
    expect(onReconstruct).not.toHaveBeenCalled()
  })
})
