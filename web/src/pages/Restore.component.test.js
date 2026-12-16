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
    getAppdataMigrationSession: vi.fn(),
    getMigrationArtifactContents: vi.fn(),
    restoreMigrationArtifact: vi.fn(),
    planInPlaceLegacyRestore: vi.fn(),
    approveInPlaceLegacyRestore: vi.fn(),
    executeInPlaceLegacyRestore: vi.fn(),
    cancelAppdataMigrationOperation: vi.fn(),
    removeImportedHistory: vi.fn(),
    listStorage: vi.fn(),
    reconstructMigrationJobs: vi.fn(),
  },
  isReplicaMode: () => false,
}))

import { api } from '../lib/api.js'
import Restore from './Restore.svelte'

const standardJob = {
  id: 1,
  name: 'Nightly Docker',
  job_kind: 'standard',
  enabled: true,
  items: [
    { item_name: 'plex', item_type: 'container', item_id: 'plex' },
  ],
  historical_items: [],
}

const importedJobA = {
  id: 10,
  name: 'AppData Backup (Main)',
  description: 'Read-only imported AppData Backup legacy history (Main)',
  job_kind: 'legacy_history',
  migration_session_id: 7,
  enabled: false,
  items: [],
  historical_items: [],
}

const importedJobB = {
  id: 11,
  name: 'AppData Backup (Weekly)',
  description: 'Read-only imported AppData Backup legacy history (Weekly)',
  job_kind: 'legacy_history',
  migration_session_id: 8,
  enabled: false,
  items: [],
  historical_items: [],
}

const sampleImportedRestorePoints = [
  {
    id: 201,
    job_id: 10,
    backup_type: 'full',
    storage_path: 'ab_20260401_030000',
    size_bytes: 15728640,
    legacy_source: 'appdata.backup',
    legacy_set_id: 50,
    legacy_available: true,
    created_at: '2026-04-01T03:00:00Z',
    metadata: JSON.stringify({
      source: 'appdata.backup',
      migration_session_id: 7,
      schedule_key: 'main',
      set_id: 50,
      set_name: 'ab_20260401_030000',
      set_state: 'ok',
      flash_only: false,
      imported: true,
      legacy_history: true,
      valid_artifact_count: 2,
      warning_artifact_count: 0,
      warnings: [],
      artifacts: [
        {
          artifact_id: 301,
          name: 'mosquitto.tar.gz',
          type: 'container_archive',
          container_name: 'mosquitto',
          compression: 'gzip',
          size_bytes: 10485760,
          integrity_status: 'verified',
          available: true,
          supported: true,
          valid: true,
          warnings: [],
        },
        {
          artifact_id: 302,
          name: 'vm_meta.tgz',
          type: 'vm_metadata',
          compression: 'gzip',
          size_bytes: 5242880,
          integrity_status: 'unverified',
          available: true,
          supported: true,
          valid: true,
          warnings: [],
        },
      ],
    }),
  },
]

const sampleInPlacePlan = {
  session_id: 7,
  artifact_id: 301,
  artifact_name: 'mosquitto.tar.gz',
  artifact_type: 'container_archive',
  resolved_targets: ['/mnt/user/appdata/mosquitto'],
  containers_to_stop: [{ name: 'mosquitto', exists: true, running: true }],
  replaced_paths: ['/mnt/user/appdata/mosquitto/mosquitto.conf'],
  merged_paths: ['/mnt/user/appdata/mosquitto'],
  created_paths: [],
  unsupported_operations: ['Docker image will not be pulled or loaded.'],
  host_level_effects: ['Stops running Docker container "mosquitto" during extraction and restarts it afterward.'],
  warnings: [],
  plan_hash: 'deadbeef0123456789abcdef',
}

describe('Restore page — Imported History Jobs (#808)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    routerState.hash = '#/restore'
    api.getRunnerStatus.mockResolvedValue({ active: false })
    api.listRestoreRequests.mockResolvedValue({ requests: [] })
    api.listMounts.mockResolvedValue([])
    api.getAppdataMigrationSession.mockResolvedValue(null)
    api.getRestorePoints.mockResolvedValue(sampleImportedRestorePoints)
  })

  it('keeps normal Vault Restore view without Imported Backups tab when no Imported History Jobs exist', async () => {
    api.listJobsForRestore.mockResolvedValue([standardJob])
    render(Restore)

    expect(await screen.findByText('plex')).toBeTruthy()
    expect(screen.queryByRole('tab', { name: /Imported Backups/i })).toBeNull()
  })

  it('switches to Imported Backups, lists Restore Points and artifacts, and contains zero occurrences of Legacy', async () => {
    api.listJobsForRestore.mockResolvedValue([standardJob, importedJobA])
    const { container } = render(Restore)

    const importedTab = await screen.findByRole('tab', { name: /Imported Backups/i })
    await fireEvent.click(importedTab)

    await waitFor(() => {
      expect(api.getRestorePoints).toHaveBeenCalledWith(10)
    })

    expect(await screen.findByText('ab_20260401_030000')).toBeTruthy()
    expect(screen.getByText('mosquitto.tar.gz')).toBeTruthy()
    expect(screen.getByText('vm_meta.tgz')).toBeTruthy()
    expect(container.textContent).not.toMatch(/\blegacy\b/i)
  })

  it('defaults directly to Imported Backups when only Imported History Jobs exist', async () => {
    api.listJobsForRestore.mockResolvedValue([importedJobA])
    render(Restore)

    expect(await screen.findByText('ab_20260401_030000')).toBeTruthy()
    expect(screen.getByText('mosquitto.tar.gz')).toBeTruthy()
  })

  it('deep-links directly to an Imported History Job via #/restore?job=<id>', async () => {
    routerState.hash = '#/restore?job=11'
    api.listJobsForRestore.mockResolvedValue([standardJob, importedJobA, importedJobB])
    api.getRestorePoints.mockResolvedValue([
      {
        ...sampleImportedRestorePoints[0],
        id: 202,
        job_id: 11,
        storage_path: 'ab_20260408_030000',
        metadata: JSON.stringify({
          source: 'appdata.backup',
          migration_session_id: 8,
          set_id: 60,
          set_name: 'ab_20260408_030000',
          set_state: 'ok',
          artifacts: [],
        }),
      },
    ])

    render(Restore)

    await waitFor(() => {
      expect(api.getRestorePoints).toHaveBeenCalledWith(11)
    })
    expect(await screen.findByText('ab_20260408_030000')).toBeTruthy()
  })

  it('supports Browse Contents, Restore to Alternate, and approved In-Place Restore from the main Restore page', async () => {
    api.listJobsForRestore.mockResolvedValue([importedJobA])
    api.getMigrationArtifactContents.mockResolvedValue({
      entries: [
        { path: 'mnt/user/appdata/mosquitto/mosquitto.conf', type: 'file', size: 128, mode: '-rw-r--r--' },
      ],
      total_entries: 1,
      truncated: false,
    })
    api.restoreMigrationArtifact.mockResolvedValue({
      job_run_id: 99,
      artifact_id: 301,
      artifact_type: 'container_archive',
      destination_path: '/mnt/user/restore-staging/mosquitto',
      files_restored: 3,
      bytes_restored: 1024,
      export_only: false,
      warnings: [],
      what_was_not_restored: [],
    })
    api.planInPlaceLegacyRestore.mockResolvedValue(sampleInPlacePlan)
    api.approveInPlaceLegacyRestore.mockResolvedValue({
      approval_id: 88,
      plan_hash: sampleInPlacePlan.plan_hash,
    })
    api.executeInPlaceLegacyRestore.mockResolvedValue({
      job_run_id: 100,
      status: 'completed',
      files_restored: 2,
      bytes_restored: 2048,
      resolved_targets: ['/mnt/user/appdata/mosquitto'],
      container_outcomes: [{ name: 'mosquitto', was_running: true, stopped: true, restarted: true }],
      warnings: [],
    })

    const { container } = render(Restore)
    await screen.findByText('mosquitto.tar.gz')

    // 1. Browse Contents
    const browseBtns = screen.getAllByRole('button', { name: /Browse Contents/i })
    await fireEvent.click(browseBtns[0])
    await waitFor(() => {
      expect(api.getMigrationArtifactContents).toHaveBeenCalledWith(7, 301, {
        limit: 100,
        offset: 0,
        prefix: '',
      })
    })
    expect(await screen.findByText('mnt/user/appdata/mosquitto/mosquitto.conf')).toBeTruthy()
    expect(container.textContent).not.toMatch(/\blegacy\b/i)
    await fireEvent.click(screen.getByRole('button', { name: /Close archive browser/i }))

    // 2. Restore to Alternate
    await fireEvent.click(screen.getByRole('button', { name: /Restore to Alternate/i }))
    expect(await screen.findByText(/Restore Container Volumes to Alternate Location/i)).toBeTruthy()
    expect(container.textContent).not.toMatch(/\blegacy\b/i)
    await fireEvent.click(screen.getByRole('button', { name: /Restore to Alternate Location/i }))
    await waitFor(() => {
      expect(api.restoreMigrationArtifact).toHaveBeenCalledWith(7, 301, {
        destination_path: '/mnt/user/restore-staging/mosquitto',
        overwrite: false,
      })
    })
    expect(await screen.findByText(/Alternate restore completed/i)).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: /Close alternate restore dialog/i }))

    // 3. In-Place Restore (only eligible container_archive has this button; vm_metadata does not)
    const inPlaceBtns = screen.getAllByRole('button', { name: /In-Place Restore/i })
    expect(inPlaceBtns).toHaveLength(1)
    await fireEvent.click(inPlaceBtns[0])
    await waitFor(() => {
      expect(api.planInPlaceLegacyRestore).toHaveBeenCalledWith(7, 301)
    })
    expect(container.textContent).not.toMatch(/\blegacy\b/i)

    const confirmBox = await screen.findByRole('checkbox')
    await fireEvent.click(confirmBox)
    await fireEvent.click(screen.getByRole('button', { name: /Approve & Execute In-Place Restore/i }))
    await waitFor(() => {
      expect(api.approveInPlaceLegacyRestore).toHaveBeenCalledWith(7, 301, {
        plan_hash: sampleInPlacePlan.plan_hash,
        confirmed: true,
      })
      expect(api.executeInPlaceLegacyRestore).toHaveBeenCalledWith(7, 301, {
        approval_id: 88,
        plan_hash: sampleInPlacePlan.plan_hash,
      })
    })
    expect(await screen.findByText(/^In-place restore completed$/i)).toBeTruthy()
    expect(screen.getByText(/In-place restore completed for mosquitto\.tar\.gz/i)).toBeTruthy()
    expect(container.textContent).not.toMatch(/\blegacy\b/i)
  })

  it('switches between multiple Imported History Jobs and renders warnings and blocked artifact states', async () => {
    api.listJobsForRestore.mockResolvedValue([importedJobA, importedJobB])
    api.getRestorePoints
      .mockResolvedValueOnce(sampleImportedRestorePoints)
      .mockResolvedValueOnce([
        {
          id: 205,
          job_id: 11,
          backup_type: 'full',
          storage_path: 'ab_20260409_030000',
          size_bytes: 2048,
          legacy_source: 'appdata.backup',
          legacy_set_id: 61,
          legacy_available: true,
          created_at: '2026-04-09T03:00:00Z',
          metadata: JSON.stringify({
            source: 'appdata.backup',
            migration_session_id: 8,
            set_id: 61,
            set_name: 'ab_20260409_030000',
            set_state: 'incomplete',
            warnings: [{ code: 'set_incomplete', message: 'Set was interrupted during backup.' }],
            artifacts: [
              {
                artifact_id: 401,
                name: 'corrupt.tar.zst',
                type: 'container_archive',
                compression: 'zstd',
                size_bytes: 1024,
                integrity_status: 'failed',
                integrity_error: 'SHA-256 mismatch',
                available: true,
                supported: true,
                valid: false,
                warnings: [],
              },
              {
                artifact_id: 402,
                name: 'missing.tar.gz',
                type: 'container_archive',
                compression: 'gzip',
                size_bytes: 1024,
                integrity_status: 'missing',
                available: false,
                supported: true,
                valid: false,
                warnings: [],
              },
            ],
          }),
        },
      ])

    const { container } = render(Restore)
    await screen.findByText('ab_20260401_030000')

    // Switch to second Imported History Job
    await fireEvent.click(screen.getByRole('button', { name: /AppData Backup \(Weekly\)/i }))
    await waitFor(() => {
      expect(api.getRestorePoints).toHaveBeenCalledWith(11)
    })

    expect(await screen.findByText('ab_20260409_030000')).toBeTruthy()
    expect(screen.getByText(/Set was interrupted during backup/i)).toBeTruthy()
    expect(screen.getByText(/Restore blocked \(verification failed\)/i)).toBeTruthy()
    expect(screen.getByText(/Source file unavailable/i)).toBeTruthy()
    expect(screen.queryByRole('button', { name: /Restore to Alternate/i })).toBeNull()
    expect(screen.queryByRole('button', { name: /In-Place Restore/i })).toBeNull()

    // Collapse and re-expand the restore point
    const toggleBtn = screen.getByRole('button', { name: /ab_20260409_030000/i })
    await fireEvent.click(toggleBtn)
    expect(screen.queryByText('corrupt.tar.zst')).toBeNull()
    await fireEvent.click(toggleBtn)
    expect(await screen.findByText('corrupt.tar.zst')).toBeTruthy()

    // Switch to Vault Backups tab when no standard jobs exist
    await fireEvent.click(screen.getByRole('tab', { name: /Vault Backups/i }))
    expect(await screen.findByText(/No Vault backup jobs/i)).toBeTruthy()
    expect(container.textContent).not.toMatch(/\blegacy\b/i)
  })

  it('shows an error state with Retry when loading imported restore points fails', async () => {
    api.listJobsForRestore.mockResolvedValue([importedJobA])
    api.getRestorePoints
      .mockRejectedValueOnce(new Error('network timeout'))
      .mockResolvedValueOnce(sampleImportedRestorePoints)

    render(Restore)

    expect(await screen.findByText(/network timeout/i)).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: /Retry/i }))
    expect(await screen.findByText('ab_20260401_030000')).toBeTruthy()
  })

  it('overlays live migration session integrity status so repaired and verified archives unlock restore actions', async () => {
    api.listJobsForRestore.mockResolvedValue([importedJobA])
    api.getRestorePoints.mockResolvedValue([
      {
        id: 210,
        job_id: 10,
        backup_type: 'full',
        storage_path: 'ab_20260410_030000',
        size_bytes: 10485760,
        legacy_source: 'appdata.backup',
        legacy_set_id: 70,
        legacy_available: false,
        created_at: '2026-04-10T03:00:00Z',
        metadata: JSON.stringify({
          source: 'appdata.backup',
          migration_session_id: 7,
          schedule_key: 'main',
          set_id: 70,
          set_name: 'ab_20260410_030000',
          set_state: 'failed',
          artifacts: [
            {
              artifact_id: 501,
              name: 'mosquitto.tar.gz',
              type: 'container_archive',
              container_name: 'mosquitto',
              compression: 'gzip',
              size_bytes: 10485760,
              integrity_status: 'failed',
              integrity_error: 'SHA-256 mismatch',
              available: false,
              supported: true,
              valid: false,
              warnings: [],
            },
          ],
        }),
      },
    ])
    api.getAppdataMigrationSession.mockResolvedValue({
      id: 7,
      sets: [
        {
          id: 70,
          set_name: 'ab_20260410_030000',
          set_state: 'ok',
          available: true,
          artifacts: [
            {
              id: 501,
              artifact_name: 'mosquitto.tar.gz',
              integrity_status: 'verified',
              integrity_error: '',
              available: true,
              supported: true,
            },
          ],
        },
      ],
    })

    render(Restore)

    expect(await screen.findByText('ab_20260410_030000')).toBeTruthy()
    await waitFor(() => {
      expect(api.getAppdataMigrationSession).toHaveBeenCalledWith(7)
      expect(screen.getByRole('button', { name: /Browse Contents/i })).toBeTruthy()
      expect(screen.getByRole('button', { name: /Restore to Alternate/i })).toBeTruthy()
      expect(screen.getByRole('button', { name: /In-Place Restore/i })).toBeTruthy()
    })
    expect(screen.getByText('Verified')).toBeTruthy()
    expect(screen.queryByText(/Restore blocked/i)).toBeNull()
  })

  it('opens confirmation dialog explaining DB-only removal and removes imported history on confirm', async () => {
    api.listJobsForRestore
      .mockResolvedValueOnce([standardJob, importedJobA])
      .mockResolvedValueOnce([standardJob])
    api.getRestorePoints.mockResolvedValue(sampleImportedRestorePoints)
    api.removeImportedHistory.mockResolvedValue({
      job_id: 10,
      job_name: 'AppData Backup (Main)',
      removed_restore_points: 1,
      removed_destination_id: 42,
      removed_destination_name: 'AppData Backup (Main)',
      cleared_schedules: 1,
      cleared_sets: 1,
    })

    render(Restore)

    const importedTab = await screen.findByRole('tab', { name: /Imported Backups/i })
    await fireEvent.click(importedTab)
    expect(await screen.findByText('ab_20260401_030000')).toBeTruthy()

    // Open confirmation dialog and cancel first.
    await fireEvent.click(screen.getByRole('button', { name: /Remove Imported History/i }))
    expect(await screen.findByText(/only Vault's imported history records/i)).toBeTruthy()
    expect(screen.getByText(/files on disk.*never/i)).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: /^Cancel$/i }))
    expect(api.removeImportedHistory).not.toHaveBeenCalled()

    // Open again and confirm removal.
    await fireEvent.click(screen.getByRole('button', { name: /Remove Imported History/i }))
    const dialogButtons = screen.getAllByRole('button', { name: /Remove Imported History/i })
    await fireEvent.click(dialogButtons[dialogButtons.length - 1])

    await waitFor(() => {
      expect(api.removeImportedHistory).toHaveBeenCalledWith(10)
    })
    await waitFor(() => {
      expect(api.listJobsForRestore).toHaveBeenCalledTimes(2)
    })
    expect(await screen.findByText(/Files on disk were not touched/i)).toBeTruthy()
  })

  it('shows an error alert when removeImportedHistory fails', async () => {
    api.listJobsForRestore.mockResolvedValue([importedJobA])
    api.getRestorePoints.mockResolvedValue(sampleImportedRestorePoints)
    api.removeImportedHistory.mockRejectedValue(new Error('database busy'))

    render(Restore)

    expect(await screen.findByText('ab_20260401_030000')).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: /Remove Imported History/i }))
    const dialogButtons = screen.getAllByRole('button', { name: /Remove Imported History/i })
    await fireEvent.click(dialogButtons[dialogButtons.length - 1])

    expect(await screen.findByText(/database busy/i)).toBeTruthy()
  })

  it('shows Convert to Vault Job alongside Remove Imported History when unlinked and creates a linked Vault Job via shared modal', async () => {
    const unlinkedSession = {
      id: 7,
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
          preview_items: [
            { key: 'container:mosquitto', item_type: 'container', item_name: 'mosquitto', stale: false, pre_checked: true },
            { key: 'container:old-svc', item_type: 'container', item_name: 'old-svc', stale: true, pre_checked: false },
          ],
        },
      ],
      sets: [],
    }
    const linkedSession = {
      ...unlinkedSession,
      schedules: [{ ...unlinkedSession.schedules[0], production_job_id: 88 }],
    }

    api.listJobsForRestore.mockResolvedValue([importedJobA])
    api.getRestorePoints.mockResolvedValue(sampleImportedRestorePoints)
    api.getAppdataMigrationSession.mockResolvedValue(unlinkedSession)
    api.listStorage.mockResolvedValue([
      { id: 12, name: 'Vault Local', type: 'local', config: '{"path":"/mnt/user/vault"}', read_only: false, migration_source: '' },
    ])
    api.reconstructMigrationJobs.mockResolvedValue({
      session: linkedSession,
      schedules: [{ schedule_key: 'main', mode: 'create_new', production_job_id: 88, production_job_name: 'AppData Backup' }],
    })

    render(Restore)

    // Both Convert to Vault Job and Remove Imported History buttons appear together.
    const convertBtn = await screen.findByRole('button', { name: /Convert to Vault Job/i })
    expect(screen.getByRole('button', { name: /Remove Imported History/i })).toBeTruthy()

    await fireEvent.click(convertBtn)
    const destSelect = await screen.findByLabelText(/Storage Destination/i)
    await waitFor(() => {
      expect(Array.from(destSelect.options).map((o) => o.textContent)).toContain('Vault Local (local)')
    })
    expect(destSelect.value).toBe('')
    await fireEvent.change(destSelect, { target: { value: '12' } })
    await fireEvent.click(screen.getByRole('button', { name: /Create Vault Job/i }))

    await waitFor(() => {
      expect(api.reconstructMigrationJobs).toHaveBeenCalledWith(7, {
        schedules: [
          {
            schedule_key: 'main',
            mode: 'create_new',
            production_job_name: 'AppData Backup',
            destination_id: 12,
            selected_item_keys: ['container:mosquitto'],
          },
        ],
      })
    })
    expect(await screen.findByText(/Created Vault Job "AppData Backup"/i)).toBeTruthy()
    await waitFor(() => {
      expect(screen.queryByRole('button', { name: /Convert to Vault Job/i })).toBeNull()
    })
  })
})

describe('Restore page — historical items sharing a name with different types (#843)', () => {
  const reusedNameJob = {
    id: 1,
    name: 'Mixed Job',
    job_kind: 'standard',
    enabled: true,
    encryption: 'none',
    items: [],
    historical_items: [
      { item_name: 'app', item_type: 'container', last_backup_at: '2026-10-03T02:00:00Z', restore_points: 1 },
      { item_name: 'app', item_type: 'folder', last_backup_at: '2026-10-02T02:00:00Z', restore_points: 2 },
    ],
  }

  const folderPoint = {
    id: 101,
    job_id: 1,
    backup_type: 'full',
    created_at: '2026-10-02T02:00:00Z',
    size_bytes: 1024,
    metadata: JSON.stringify({ item_sizes: { app: 1024 }, item_types: { app: 'folder' } }),
  }

  const containerPoint = {
    id: 102,
    job_id: 1,
    backup_type: 'full',
    created_at: '2026-10-03T02:00:00Z',
    size_bytes: 2048,
    metadata: JSON.stringify({ item_sizes: { app: 2048 }, item_types: { app: 'container' } }),
  }

  beforeEach(() => {
    vi.clearAllMocks()
    routerState.hash = '#/restore'
    api.getRunnerStatus.mockResolvedValue({ active: false })
    api.listRestoreRequests.mockResolvedValue({ requests: [] })
    api.listMounts.mockResolvedValue([])
    api.listJobsForRestore.mockResolvedValue([reusedNameJob])
    api.getRestorePoints.mockResolvedValue([containerPoint, folderPoint])
    api.preflightRestore.mockResolvedValue({ ok: true, checks: [{ id: 'storage', label: 'Storage reachable', status: 'ok' }] })
    api.restoreWriteTargets.mockResolvedValue({ items: [] })
    api.restoreJob.mockResolvedValue({ message: 'restore started' })
  })

  it('shows both app entries distinctly and restores the chosen folder type with its Restore Point', async () => {
    render(Restore)

    const containerCard = await screen.findByRole('button', { name: /app\s+Container/i })
    const folderCard = screen.getByRole('button', { name: /app\s+Folder/i })
    expect(containerCard).toBeTruthy()
    expect(folderCard).toBeTruthy()

    await fireEvent.click(folderCard)
    await fireEvent.click(screen.getByRole('button', { name: /^Next/ }))

    // Only the folder Restore Point (101) covers app (Folder), not the container point (102).
    const pointBtns = await waitFor(() => {
      const btns = screen.getAllByRole('button', { pressed: false }).filter((b) => b.getAttribute('aria-describedby')?.includes('-rp-'))
      expect(btns).toHaveLength(1)
      return btns
    })
    expect(pointBtns[0].getAttribute('aria-describedby')).toContain('-rp-101')

    await fireEvent.click(pointBtns[0])
    await fireEvent.click(await screen.findByRole('radio', { name: 'Custom destination' }))
    await fireEvent.input(screen.getByRole('textbox', { name: 'Custom restore destination' }), { target: { value: '/mnt/user/restored-app' } })
    await fireEvent.click(screen.getByRole('button', { name: /Run checks|Re-check/ }))

    await waitFor(() => {
      expect(api.preflightRestore).toHaveBeenCalledWith(1, 101, expect.objectContaining({
        items: ['app'],
        item_types: { app: 'folder' },
        destination: '/mnt/user/restored-app',
      }))
    })

    const startBtn = screen.getAllByRole('button', { name: /Start Restore/ })[0]
    await waitFor(() => expect(startBtn.disabled).toBe(false))
    await fireEvent.click(startBtn)
    const dialog = await screen.findByRole('dialog', { name: 'Restore and Delete Extra Files' })
    await fireEvent.input(within(dialog).getByRole('textbox'), { target: { value: 'RESTORE' } })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Start Restore' }))

    await waitFor(() => {
      expect(api.restoreJob).toHaveBeenCalledWith(1, expect.objectContaining({
        restore_point_id: 101,
        items: ['app'],
        item_types: { app: 'folder' },
        destination: '/mnt/user/restored-app',
      }))
    })
  })

  it('restores the chosen container type with its own Restore Point', async () => {
    render(Restore)

    const containerCard = await screen.findByRole('button', { name: /app\s+Container/i })
    await fireEvent.click(containerCard)
    await fireEvent.click(screen.getByRole('button', { name: /^Next/ }))

    const pointBtns = await waitFor(() => {
      const btns = screen.getAllByRole('button', { pressed: false }).filter((b) => b.getAttribute('aria-describedby')?.includes('-rp-'))
      expect(btns).toHaveLength(1)
      return btns
    })
    expect(pointBtns[0].getAttribute('aria-describedby')).toContain('-rp-102')

    await fireEvent.click(pointBtns[0])
    await fireEvent.click(await screen.findByRole('button', { name: /Run checks|Re-check/ }))

    await waitFor(() => {
      expect(api.preflightRestore).toHaveBeenCalledWith(1, 102, expect.objectContaining({
        items: ['app'],
        item_types: { app: 'container' },
      }))
    })

    const startBtn = screen.getAllByRole('button', { name: /Start Restore/ })[0]
    await waitFor(() => expect(startBtn.disabled).toBe(false))
    await fireEvent.click(startBtn)
    const dialog = await screen.findByRole('dialog', { name: 'Restore and Delete Extra Files' })
    await fireEvent.input(within(dialog).getByRole('textbox'), { target: { value: 'RESTORE' } })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Start Restore' }))

    await waitFor(() => {
      expect(api.restoreJob).toHaveBeenCalledWith(1, expect.objectContaining({
        restore_point_id: 102,
        items: ['app'],
        item_types: { app: 'container' },
      }))
    })
  })
})
