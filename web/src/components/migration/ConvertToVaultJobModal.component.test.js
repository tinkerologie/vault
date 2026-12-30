import { render, screen, fireEvent, waitFor, within } from '@testing-library/svelte'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { api } from '../../lib/api.js'
import ConvertToVaultJobModal from './ConvertToVaultJobModal.svelte'

vi.mock('../../lib/api.js', () => ({
  api: {
    listStorage: vi.fn(),
    createStorage: vi.fn(),
    pathExists: vi.fn(async () => ({ exists: true, is_dir: true })),
    testStorageConfig: vi.fn(),
    browse: vi.fn().mockResolvedValue({ path: '/mnt/user/vault-backups', entries: [] }),
    reconstructMigrationJobs: vi.fn(),
  },
}))

const folderSession = {
  id: 9,
  source_kind: 'manual',
  config_path: '',
  schedules: [
    {
      id: 1,
      schedule_key: 'main',
      label: 'Manual backup source',
      source_root: '/mnt/user/appdatabackups',
      legacy_job_id: 10,
      production_job_id: 0,
      proposed_production_job_name: 'AppData Backup',
      settings_summary: {
        schedule_key: 'main',
        label: 'Manual backup source',
        destination: '/mnt/user/appdatabackups',
      },
      preview_items: [
        { key: 'container:plex', item_type: 'container', item_name: 'plex', stale: false, pre_checked: true },
        { key: 'container:sonarr', item_type: 'container', item_name: 'sonarr', stale: false, pre_checked: true },
        { key: 'container:old-app', item_type: 'container', item_name: 'old-app', stale: true, pre_checked: false },
      ],
    },
  ],
}

const destinations = [
  { id: 10, name: 'Local Vault Array', type: 'local', config: '{"path":"/mnt/user/vault-backups"}', read_only: false, migration_source: '' },
  { id: 11, name: 'Read-Only Source', type: 'local', config: '{"path":"/mnt/user/appdatabackups"}', read_only: true, migration_source: 'appdata.backup' },
]

describe('ConvertToVaultJobModal', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.listStorage.mockResolvedValue(destinations)
  })

  // A Destination that the daemon refuses as a Primary is not in the list.
  it('does not select a created Destination that cannot be a Primary', async () => {
    api.createStorage.mockResolvedValue({ id: 43, name: 'Backup Server', type: 'pbs', config: '{}', supports: { primary: false } })
    render(ConvertToVaultJobModal, { props: { show: true, session: folderSession, scheduleKey: 'main', onconverted: vi.fn(), onclose: vi.fn() } })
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

  it('requires explicit writable Destination, supports inline StorageForm creation with overlap guard, and submits selected checklist items', async () => {
    const onconverted = vi.fn()
    const onclose = vi.fn()
    api.createStorage.mockResolvedValue({
      id: 42,
      name: 'Fresh S3 Vault',
      type: 's3',
      config: '{"bucket":"vault-bkp"}',
      read_only: false,
      migration_source: '',
    })
    api.reconstructMigrationJobs.mockResolvedValue({
      session: { ...folderSession, schedules: [{ ...folderSession.schedules[0], production_job_id: 88 }] },
      schedules: [{ schedule_key: 'main', mode: 'create_new', production_job_id: 88, production_job_name: 'My Converted Job' }],
    })

    const { container } = render(ConvertToVaultJobModal, {
      props: {
        show: true,
        session: folderSession,
        scheduleKey: 'main',
        onconverted,
        onclose,
      },
    })

    expect(container.textContent).not.toMatch(/\blegacy\b/i)
    expect(screen.getByText(/inferred from imported/i)).toBeTruthy()
    expect(screen.getByLabelText('Include container plex').checked).toBe(true)
    expect(screen.getByLabelText('Include container sonarr').checked).toBe(true)
    expect(screen.getByLabelText('Include container old-app').checked).toBe(false)
    expect(screen.getByText('Stale Item')).toBeTruthy()

    const destSelect = screen.getByLabelText(/Storage Destination/i)
    await waitFor(() => {
      const texts = Array.from(destSelect.options).map((o) => o.textContent)
      expect(texts).toContain('Local Vault Array (local)')
      expect(texts.join(' ')).not.toContain('Read-Only Source')
    })
    expect(destSelect.value).toBe('')

    // Blocks submit when Destination unselected.
    await fireEvent.click(screen.getByRole('button', { name: /Create Vault Job/i }))
    expect(screen.getByRole('alert').textContent).toMatch(/Select a writable Destination/i)
    expect(api.reconstructMigrationJobs).not.toHaveBeenCalled()

    // Inline Create new destination with overlap check.
    await fireEvent.click(screen.getByRole('button', { name: /Create new destination/i }))
    const createDialog = await screen.findByRole('dialog', { name: /Create Storage Destination/i })
    await fireEvent.input(within(createDialog).getByLabelText(/^Name$/i), { target: { value: 'Bad Overlap' } })
    await fireEvent.input(within(createDialog).getByLabelText(/^Path$/i), { target: { value: '/mnt/user/appdatabackups/sub' } })
    expect(within(createDialog).getByTestId('local-path-hint').textContent).toMatch(/must not overlap/i)
    await fireEvent.click(within(createDialog).getByRole('button', { name: /Create Destination/i }))
    expect(api.createStorage).not.toHaveBeenCalled()

    await fireEvent.click(within(createDialog).getByRole('button', { name: /S3/i }))
    await fireEvent.input(within(createDialog).getByLabelText('Bucket'), { target: { value: 'vault' } })
    await fireEvent.input(within(createDialog).getByLabelText('Region'), { target: { value: 'us-east-1' } })
    await fireEvent.input(within(createDialog).getByLabelText(/^Name$/i), { target: { value: 'Fresh S3 Vault' } })
    await fireEvent.click(within(createDialog).getByRole('button', { name: /Create Destination/i }))

    await waitFor(() => {
      expect(api.createStorage).toHaveBeenCalled()
      expect(destSelect.value).toBe('42')
    })

    // Rename job, uncheck sonarr, submit.
    await fireEvent.input(screen.getByLabelText(/Vault Job name/i), { target: { value: 'My Converted Job' } })
    await fireEvent.click(screen.getByLabelText('Include container sonarr'))
    await fireEvent.click(screen.getByRole('button', { name: /Create Vault Job/i }))

    await waitFor(() => {
      expect(api.reconstructMigrationJobs).toHaveBeenCalledWith(9, {
        schedules: [
          {
            schedule_key: 'main',
            mode: 'create_new',
            production_job_name: 'My Converted Job',
            destination_id: 42,
            selected_item_keys: ['container:plex'],
          },
        ],
      })
      expect(onconverted).toHaveBeenCalled()
      expect(onclose).toHaveBeenCalled()
    })
  })

  it('blocks converting a folder-only session with zero convertible items', async () => {
    const emptyFolderSession = {
      id: 12,
      source_kind: 'manual',
      config_path: '',
      schedules: [
        {
          id: 2,
          schedule_key: 'main',
          label: 'Flash-only backup source',
          source_root: '/mnt/user/flash-only-backups',
          legacy_job_id: 20,
          production_job_id: 0,
          proposed_production_job_name: 'AppData Backup',
          settings_summary: {
            schedule_key: 'main',
            label: 'Flash-only backup source',
            destination: '/mnt/user/flash-only-backups',
          },
          preview_items: [],
        },
      ],
    }

    render(ConvertToVaultJobModal, {
      props: {
        show: true,
        session: emptyFolderSession,
        scheduleKey: 'main',
      },
    })

    expect(screen.getByRole('status').textContent).toMatch(/No convertible items were found/i)
    const submitBtn = screen.getByRole('button', { name: /Create Vault Job/i })
    expect(submitBtn.disabled).toBe(true)

    await fireEvent.click(submitBtn)
    expect(api.reconstructMigrationJobs).not.toHaveBeenCalled()
  })

  it('allows converting usable schedules while automatically skipping empty schedules in a multi-schedule session', async () => {
    const onconverted = vi.fn()
    const onclose = vi.fn()
    const mixedSession = {
      id: 15,
      source_kind: 'appdata.backup',
      config_path: '/boot/config/plugins/appdata.backup/config.json',
      schedules: [
        {
          id: 1,
          schedule_key: 'main',
          label: 'Main Schedule',
          source_root: '/mnt/user/appdatabackups',
          legacy_job_id: 30,
          production_job_id: 0,
          proposed_production_job_name: 'AppData Main',
          settings_summary: {
            schedule_key: 'main',
            label: 'Main Schedule',
            destination: '/mnt/user/appdatabackups',
          },
          preview_items: [
            { key: 'container:plex', item_type: 'container', item_name: 'plex', stale: false, pre_checked: true },
          ],
        },
        {
          id: 2,
          schedule_key: 'extra',
          label: 'Extra Schedule',
          source_root: '/mnt/user/appdata-extra',
          legacy_job_id: 31,
          production_job_id: 0,
          proposed_production_job_name: 'AppData Extra',
          settings_summary: {
            schedule_key: 'extra',
            label: 'Extra Schedule',
            destination: '/mnt/user/appdata-extra',
          },
          preview_items: [],
        },
      ],
    }

    api.reconstructMigrationJobs.mockResolvedValue({
      session: {
        ...mixedSession,
        schedules: [
          { ...mixedSession.schedules[0], production_job_id: 99 },
          mixedSession.schedules[1],
        ],
      },
      schedules: [
        { schedule_key: 'main', mode: 'create_new', production_job_id: 99, production_job_name: 'AppData Main' },
        { schedule_key: 'extra', mode: 'skip' },
      ],
    })

    render(ConvertToVaultJobModal, {
      props: {
        show: true,
        session: mixedSession,
        scheduleKey: '',
        onconverted,
        onclose,
      },
    })

    // Empty schedule shows inline status notice, but submit stays enabled for the usable schedule.
    expect(screen.getByRole('status').textContent).toMatch(/No convertible items were found/i)
    const submitBtn = screen.getByRole('button', { name: /Create Vault Job/i })
    expect(submitBtn.disabled).toBe(false)

    const destSelect = screen.getByLabelText(/Storage Destination/i)
    await waitFor(() => {
      const texts = Array.from(destSelect.options).map((o) => o.textContent)
      expect(texts).toContain('Local Vault Array (local)')
    })
    await fireEvent.change(destSelect, { target: { value: '10' } })
    await fireEvent.click(submitBtn)

    await waitFor(() => {
      expect(api.reconstructMigrationJobs).toHaveBeenCalledWith(15, {
        schedules: [
          {
            schedule_key: 'main',
            mode: 'create_new',
            production_job_name: 'AppData Main',
            destination_id: 10,
            selected_item_keys: ['container:plex'],
          },
          {
            schedule_key: 'extra',
            mode: 'skip',
          },
        ],
      })
      expect(onconverted).toHaveBeenCalled()
      expect(onclose).toHaveBeenCalled()
    })
  })
})
