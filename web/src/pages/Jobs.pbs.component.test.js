import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, fireEvent, waitFor } from '@testing-library/svelte'

vi.mock('../lib/router.svelte.js', () => ({
  getRawHash: () => '#/jobs',
  navigate: vi.fn(),
}))

const ws = vi.hoisted(() => ({ send: () => {} }))
vi.mock('../lib/ws.svelte.js', () => ({
  onWsMessage: (fn) => { ws.send = fn; return () => {} },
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
    deleteJob: vi.fn(async () => null),
    getRetentionPreview: vi.fn(),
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

// Vault neither deletes nor verifies backups on a PBS Destination, and has no
// Backup Chains there (#1119).
const only = (...actions) => Object.fromEntries(
  ['primary', 'backup_folder', 'backup_container', 'restore', 'incremental', 'delete_backups', 'verification', 'encryption', 'restore_drills'].map((a) => [a, actions.includes(a)]))
const local = { id: 10, name: 'Local', type: 'local', read_only: false, dedup_enabled: false }
const pbs = { id: 11, name: 'Backup Server', type: 'pbs', read_only: false, dedup_enabled: false, supports: only('primary', 'secondary', 'backup_folder', 'backup_container', 'restore', 'delete_backups') }
const managed = { ...pbs, config: '{"retention_mode":"vault"}' }
const job = {
  id: 1, name: 'Documents', job_kind: 'standard', enabled: true, schedule: '0 2 * * *',
  storage_dest_id: 10, secondary_destinations: [], compression: 'zstd', backup_type_chain: 'incremental',
  retention_count: 7, retention_days: 0, encryption: 'none', verify_backup: true,
  items: [{ item_type: 'folder', item_name: 'docs', item_id: '/mnt/user/docs', settings: '{"path":"/mnt/user/docs"}' }],
}

function review(name) {
  return screen.getAllByText(name, { selector: 'span' })[0].nextElementSibling.textContent.trim()
}

describe('Jobs page with a PBS Destination (#1119)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    localStorage.clear()
    api.listStorage.mockResolvedValue([local, pbs])
    api.listJobs.mockResolvedValue([job])
    api.getNextRuns.mockResolvedValue({})
    api.getRunnerStatus.mockResolvedValue({ active: false, queue: [] })
    api.updateJob.mockResolvedValue({ id: 1 })
  })

  it('says who manages retention, and saves full backups', async () => {
    api.getJob.mockResolvedValueOnce({ job, items: job.items })
    render(Jobs)
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Documents' }))
    const storage = await screen.findByLabelText('Storage Destination')
    expect(screen.queryByText(/Proxmox Backup Server manages the retention/)).toBeNull()
    expect(review('Retention')).toBe('Last 7 · No age limit')

    await fireEvent.change(storage, { target: { value: '11' } })
    await waitFor(() => expect(screen.getAllByText(/Vault does not delete backups on Backup Server.*Proxmox Backup Server manages the retention/)).toHaveLength(2))
    expect(review('Retention')).toBe('Managed by Backup Server')
    expect(review('Verification')).toBe('Disabled')
    expect(screen.getByText(/Vault cannot verify backups on Backup Server: set up a verify job on Proxmox Backup Server instead/)).toBeTruthy()
    const verify = document.getElementById('job-verify-backup')
    expect([verify.disabled, verify.checked]).toEqual([true, false])
    await fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }))
    await waitFor(() => expect(api.updateJob).toHaveBeenCalled())
    expect(api.updateJob.mock.calls[0][1]).toMatchObject({ storage_dest_id: 11, backup_type_chain: 'full', verify_backup: true })
  })

  it('says what a cleanup left on the server (#1093)', async () => {
    render(Jobs)
    await screen.findByRole('button', { name: 'Edit job: Documents' })
    ws.send({ type: 'job_cleanup_complete', job_id: 9, job_name: 'Old', kept: 2, not_found: 1 })
    expect(await screen.findByText('Cleanup for "Old" finished: 2 kept on Proxmox Backup Server, 1 not found there (see Activity Log)')).toBeTruthy()
  })

  it('accepts containers, and says how their images are stored (#1124)', async () => {
    const items = [{ item_type: 'container', item_name: 'plex', item_id: 'plex', settings: '{}' }]
    api.getJob.mockResolvedValueOnce({ job: { ...job, storage_dest_id: 11, container_image_digest_only: true, items }, items })
    render(Jobs)
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Documents' }))
    expect(await screen.findByTestId('container-image-digest-pbs-note')).toBeTruthy()
    expect(screen.queryByRole('checkbox', { name: 'Digest-only container images' })).toBeNull()
    expect(screen.queryByText(/does not support container backups/)).toBeNull()
    expect(screen.queryByText('Container Images')).toBeNull()
  })

  // The keyfile of the Destination protects the data, not the Backup Passphrase (#1126).
  it('offers encryption only with a keyfile', async () => {
    const supports = { ...pbs.supports, keyfile_encryption: true }
    const keyed = { ...pbs, id: 12, name: 'Keyed', supports, config: '{"encryption_key":"••••••••"}' }
    api.listStorage.mockResolvedValue([local, { ...pbs, supports, config: '{}' }, keyed])
    api.getJob.mockResolvedValueOnce({ job, items: job.items })
    render(Jobs)
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Documents' }))
    const storage = await screen.findByLabelText('Storage Destination')
    const encryption = screen.getByLabelText('Encryption')
    const age = () => encryption.querySelector('option[value="age"]')
    expect(age().textContent).toBe('Age Encryption')

    await fireEvent.change(storage, { target: { value: '11' } })
    await waitFor(() => expect(age().disabled).toBe(true))
    expect(screen.getByText('Backup Server has no PBS keyfile to encrypt with. Import one under Storage to encrypt this Job.')).toBeTruthy()

    await fireEvent.change(storage, { target: { value: '12' } })
    await waitFor(() => expect(age().disabled).toBe(false))
    expect(age().textContent).toBe('PBS keyfile')
    expect(screen.getByText(/^Keyed encrypts all backups with its own PBS keyfile.*also when this is set to None\.$/)).toBeTruthy()
    expect(review('Encryption')).toBe('PBS keyfile')

    await fireEvent.change(encryption, { target: { value: 'age' } })
    expect(screen.queryByText(/Requires a global encryption passphrase/)).toBeNull()
    expect(screen.getByText(/not with the Backup Passphrase\.$/)).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }))
    await waitFor(() => expect(api.updateJob).toHaveBeenCalled())
    expect(api.updateJob.mock.calls[0][1]).toMatchObject({ storage_dest_id: 12, encryption: 'age' })
  })

  it('says what a PBS Destination skips next to another one (#1127)', async () => {
    const mixed = { ...job, secondary_destinations: [{ storage_dest_id: 11, inherit_retention: true }] }
    api.getJob.mockResolvedValueOnce({ job: mixed, items: job.items })
    render(Jobs)
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Documents' }))
    expect(await screen.findByText(/Backup Server always gets a full backup/)).toBeTruthy()
    expect(screen.getByText(/Vault skips Backup Server: run a verify job there/)).toBeTruthy()
    expect(screen.getByText(/Restore Drills skip Backup Server/)).toBeTruthy()
    expect(review('Verification')).toBe('Enabled')
    await fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }))
    await waitFor(() => expect(api.updateJob).toHaveBeenCalled())
    expect(api.updateJob.mock.calls[0][1]).toMatchObject({ storage_dest_id: 10, backup_type_chain: 'incremental' })
  })

  it('applies the policy where Vault manages the retention (#1128)', async () => {
    api.listStorage.mockResolvedValue([local, managed])
    api.getJob.mockResolvedValueOnce({ job: { ...job, storage_dest_id: 11, backup_type_chain: 'full' }, items: job.items })
    render(Jobs)
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Documents' }))
    await screen.findByLabelText('Storage Destination')
    expect(screen.queryByText(/Proxmox Backup Server manages the retention/)).toBeNull()
    expect(review('Retention')).toBe('Last 7 · No age limit')
  })

  it('names the kept points whose retention PBS manages in the preview (#1128)', async () => {
    const both = { ...job, keep_latest: 1, secondary_destinations: [{ storage_dest_id: 11, inherit_retention: true }] }
    api.getJob.mockResolvedValueOnce({ job: both, items: job.items })
    api.getRetentionPreview.mockResolvedValue({ policy_active: true, total_restore_points: 4, kept_directly: [4, 3, 1], kept_with_ancestors: [4, 3, 1], would_delete: [2], server_managed: [3, 1] })
    render(Jobs)
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Documents' }))
    expect(await screen.findByText(/2 of the kept ones are on Proxmox Backup Server, which manages the retention there/)).toBeTruthy()
  })

  it.each([
    ['only PBS, which manages the retention', [local, pbs], { storage_dest_id: 11 }, true, true],
    ['only PBS, where Vault manages it', [local, managed], { storage_dest_id: 11 }, false, false],
    ['PBS next to another Destination', [local, pbs], { secondary_destinations: [{ storage_dest_id: 11, inherit_retention: true }] }, true, false],
  ])('says before a Job is deleted what happens to its backups: %s', async (_, storage, change, note, disabled) => {
    api.listStorage.mockResolvedValue(storage)
    api.listJobs.mockResolvedValue([{ ...job, ...change }])
    render(Jobs)
    await fireEvent.click(await screen.findByRole('button', { name: 'Delete job: Documents' }))
    const files = await screen.findByRole('radio', { name: /Delete backup files/ })
    expect(files.disabled).toBe(disabled)
    expect(!!screen.queryByText(/Vault removes only its records and leaves the backups there/)).toBe(note)
  })

  it('offers to delete the backups that a former Destination still holds (#1093)', async () => {
    api.listJobs.mockResolvedValue([{ ...job, storage_dest_id: 11 }])
    api.getJob.mockResolvedValueOnce({ job, items: job.items, restore_point_destinations: [{ storage_dest_id: 10, restore_point_count: 3 }] })
    render(Jobs)
    await fireEvent.click(await screen.findByRole('button', { name: 'Delete job: Documents' }))
    const files = await screen.findByRole('radio', { name: /Delete backup files/ })
    await waitFor(() => expect(files.disabled).toBe(false))
    expect(screen.getByText(/Vault removes only its records and leaves the backups there/)).toBeTruthy()
  })
})
