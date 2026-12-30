// Import from Proxmox Backup Server: the dialog names the server and the Job of
// each backup, and explains an empty scan (#1129).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, within } from '@testing-library/svelte'

const api = vi.hoisted(() => ({
  listStorage: vi.fn(),
  getDependentJobs: vi.fn(async () => ({ job_count: 1 })),
  getCapacityTrajectory: vi.fn(async () => ({ samples: [] })),
  scanStorage: vi.fn(),
  importBackups: vi.fn(),
}))

vi.mock('../lib/api.js', () => ({
  api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }),
  isReplicaMode: () => false,
}))
vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: () => () => {} }))

import Storage from './Storage.svelte'

const DOCS = {
  storage_path: 'host/tower-1a2b3c4d-job-7/2026-10-01T02:00:00Z', job_name: 'Documents', job_id: 7,
  server_id: 'tower-1a2b3c4d', server_name: 'Tower', this_server: false, signed: true, unsigned: false, backup_type: 'full', encryption: 'keyfile',
  items: ['a', 'b', 'c', 'd', 'e', 'f'].map((name) => ({ name, type: 'folder' })), items_total: 30, items_missing: 1,
}
const OWN = { ...DOCS, storage_path: 'host/me-job-7/2026-10-01T02:00:00Z', this_server: true, items: [{ name: 'a', type: 'folder' }], items_total: 1, items_missing: 0 }
const scan = (over) => ({ backups: [], skipped: [], already_imported: 0, notice: '', vault_db: null, ...over })

async function openDialog(result, mode = 'pbs') {
  api.listStorage.mockResolvedValue([{
    id: 1, name: 'PBS', type: 'pbs', config: JSON.stringify({ host: 'pbs.example', datastore: 'store', retention_mode: mode }),
    supports: { import: true, delete_backups: true, file_storage: false },
    last_health_check_status: 'ok', breaker_state: 'closed', created_at: '2026-10-01T00:00:00Z',
  }])
  api.scanStorage.mockResolvedValue(result)
  render(Storage)
  await fireEvent.click(await screen.findByRole('button', { name: 'Import backups: PBS' }))
  return within(await screen.findByRole('dialog', { name: /Import Backups/ }))
}

describe('Import from Proxmox Backup Server (#1129)', () => {
  beforeEach(() => vi.clearAllMocks())

  it('shows the server, the Job and the items, and asks for no folder or passphrase', async () => {
    const dialog = await openDialog(scan({ backups: [DOCS, OWN] }))
    await dialog.findByText('From "Tower" (tower-1a2b3c4d), Job 7: a, b, c, d, e and 25 more. 1 item is not in the snapshot')
    expect(dialog.getByText('From this server, Job 7: a')).toBeTruthy()
    expect(dialog.queryByLabelText(/Subfolder/)).toBeNull()
    expect(dialog.getByText(/retention never deletes an imported backup, because/).textContent).toContain('the snapshots stay on Proxmox Backup Server')
  })

  it('says what a deletion does when Vault manages the retention', async () => {
    const dialog = await openDialog(scan({ backups: [DOCS] }), 'vault')
    expect((await dialog.findByText(/retention never deletes/)).textContent).toContain('Vault also deletes the snapshots')
  })

  it('sends only the names, and asks for no Backup Passphrase when the keyfile is missing', async () => {
    const dialog = await openDialog(scan({ backups: [DOCS] }))
    await dialog.findByText(/^From "Tower"/)
    api.importBackups.mockResolvedValueOnce({
      imported: 0, total: 1, already_imported: 0,
      not_imported: [{ storage_path: DOCS.storage_path, job_name: 'Documents', reason: 'locked', message: 'This backup is encrypted, and this Destination has no PBS keyfile.' }],
    })
    await fireEvent.click(dialog.getByRole('button', { name: /^Import \d+ Backup/ }))
    await dialog.findByText(/has no PBS keyfile/)
    expect(api.importBackups).toHaveBeenCalledWith(1, [{ storage_path: DOCS.storage_path, job_name: 'Documents' }], '')
    expect(dialog.queryByLabelText('Backup Passphrase')).toBeNull()
  })

  it('explains an empty scan and scans again', async () => {
    const dialog = await openDialog(scan({ notice: 'Give the login the role DatastoreReader.' }))
    await dialog.findByText('Give the login the role DatastoreReader.')
    expect(dialog.queryByRole('button', { name: 'Look for older backups' })).toBeNull()
    api.scanStorage.mockResolvedValue(scan({ backups: [DOCS], notice: 'Vault did not read 4 more backups.' }))
    await fireEvent.click(dialog.getByRole('button', { name: 'Scan again' }))
    await dialog.findByText(/^From "Tower"/)
    expect(dialog.getByText('Vault did not read 4 more backups.')).toBeTruthy()
  })

  it('does not select a backup that anybody could have made, and does not call it its own', async () => {
    const plain = { ...DOCS, storage_path: 'host/plain-job-7/2026-10-01T02:00:00Z', encryption: 'none', signed: false, unsigned: true }
    const claims = { ...OWN, encryption: 'none', signed: false }
    const dialog = await openDialog(scan({ backups: [plain, claims] }))
    await dialog.findByText('Not encrypted: anyone who can write to the datastore could have made it')
    expect(dialog.getByText('Says it is from this server, Job 7: a')).toBeTruthy()
    expect(dialog.getByRole('button', { name: 'Import 1 Backup' })).toBeTruthy()
    await fireEvent.click(dialog.getByLabelText('Select All'))
    expect(dialog.getByRole('button', { name: 'Import 2 Backups' })).toBeTruthy()
  })

  it('goes on to the older backups', async () => {
    const skipped = [{ storage_path: 'host/x-job-1/2026-10-02T02:00:00Z', job_name: 'x', reason: 'locked', message: 'Another keyfile.' }]
    const dialog = await openDialog(scan({ skipped, next: skipped[0].storage_path, notice: 'It did not look at 2 older ones yet.' }))
    api.scanStorage.mockResolvedValue(scan({ backups: [DOCS], next: '' }))
    await fireEvent.click(await dialog.findByRole('button', { name: 'Look for older backups' }))
    await dialog.findByText(/^From "Tower"/)
    expect(api.scanStorage).toHaveBeenLastCalledWith(1, '', '', skipped[0].storage_path)
    expect(dialog.getByText('Another keyfile.')).toBeTruthy()
    expect(dialog.queryByRole('button', { name: 'Look for older backups' })).toBeNull()
    expect(dialog.getByRole('button', { name: 'Import 1 Backup' })).toBeTruthy()
  })
})
