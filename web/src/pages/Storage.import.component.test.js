// The Import Backups dialog says what happened to every backup, and never
// presents an incomplete import as a success (#1014).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, within } from '@testing-library/svelte'

const api = vi.hoisted(() => ({
  listStorage: vi.fn(),
  getDependentJobs: vi.fn(async () => ({ job_count: 1 })),
  getCapacityTrajectory: vi.fn(async () => ({ samples: [] })),
  dedupStats: vi.fn(async () => null),
  scanStorage: vi.fn(),
  importBackups: vi.fn(),
  restoreDB: vi.fn(async () => ({})),
}))

vi.mock('../lib/api.js', () => ({
  api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }),
  isReplicaMode: () => false,
}))
vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: () => () => {} }))

import Storage from './Storage.svelte'

const PHOTOS = { job_name: 'photos', storage_path: 'photos/run1', backup_type: 'full' }
const DOCS = { job_name: 'docs', storage_path: 'docs/run1', encrypted: true, key: 'dedup' }
const MUSIC = { job_name: 'music', storage_path: 'music/run1', encrypted: true, key: 'dedup' }

const locked = (b, message = 'The Backup Passphrase does not open this backup.') => ({
  storage_path: b.storage_path, job_name: b.job_name, reason: 'locked', message,
})
const result = (over) => ({ imported: 0, total: 0, already_imported: 0, not_imported: [], ...over })

async function openDialog(backups) {
  api.scanStorage.mockResolvedValue({ backups })
  render(Storage)
  await fireEvent.click(await screen.findByRole('button', { name: 'Import backups: NAS' }))
  const dialog = await screen.findByRole('dialog', { name: /Import Backups/ })
  await within(dialog).findByText(backups[0].storage_path)
  return within(dialog)
}

const importButton = (dialog) => dialog.getByRole('button', { name: /^Import \d+ Backup/ })
const dialogOpen = () => screen.queryByRole('dialog', { name: /Import Backups/ }) !== null
const toast = (type) => document.querySelector(`[data-toast="${type}"]`)

describe('Import Backups results (#1014)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.listStorage.mockResolvedValue([{
      id: 1, name: 'NAS', type: 'local', config: '{"path":"/mnt/nas"}', dedup_enabled: true,
      last_health_check_status: 'ok', breaker_state: 'closed', created_at: '2026-10-01T00:00:00Z',
    }])
  })

  it('closes with a success when every backup was imported', async () => {
    const dialog = await openDialog([PHOTOS])
    api.importBackups.mockResolvedValueOnce(result({ imported: 1, total: 1 }))
    await fireEvent.click(importButton(dialog))
    await vi.waitFor(() => expect(toast('success')?.textContent).toContain('Imported 1 of 1 backup'))
    expect(dialogOpen()).toBe(false)
  })

  it('treats backups Vault already has as a success', async () => {
    const dialog = await openDialog([PHOTOS])
    api.importBackups.mockResolvedValueOnce(result({ total: 1, already_imported: 1 }))
    await fireEvent.click(importButton(dialog))
    await vi.waitFor(() => expect(toast('success')?.textContent).toContain('1 already imported'))
    expect(dialogOpen()).toBe(false)
  })

  it('warns, stays open and lists the reasons when some were not imported', async () => {
    const dialog = await openDialog([PHOTOS, DOCS])
    await fireEvent.input(dialog.getByLabelText('Backup Passphrase'), { target: { value: 'wrong' } })
    api.importBackups.mockResolvedValueOnce(result({ imported: 1, total: 2, not_imported: [locked(DOCS)] }))
    await fireEvent.click(importButton(dialog))

    const alert = await dialog.findByRole('alert')
    expect(alert.textContent).toContain('1 of 2 backups was not imported')
    const items = within(dialog.getByRole('list', { name: 'Backups not imported' })).getAllByRole('listitem')
    expect(items).toHaveLength(1)
    expect(items[0].textContent).toContain('docs')
    expect(items[0].textContent).toContain('docs/run1')
    expect(items[0].textContent).toContain('The Backup Passphrase does not open this backup.')
    expect(alert.dataset.inlineNotice).toBe('warning')
    expect(dialogOpen()).toBe(true)
    expect(toast('success')).toBeNull()
  })

  it('shows an error and stays open when nothing was imported', async () => {
    const dialog = await openDialog([DOCS])
    await fireEvent.input(dialog.getByLabelText('Backup Passphrase'), { target: { value: 'wrong' } })
    api.importBackups.mockResolvedValueOnce(result({ total: 1, not_imported: [locked(DOCS)] }))
    await fireEvent.click(importButton(dialog))

    const alert = await dialog.findByRole('alert')
    expect(alert.dataset.inlineNotice).toBe('danger')
    expect(alert.textContent).toContain('No backups were imported')
    expect(dialogOpen()).toBe(true)
    expect(toast('success')).toBeNull()
  })

  it('imports the rest with another passphrase, without a new scan', async () => {
    const dialog = await openDialog([PHOTOS, DOCS, MUSIC])
    const passphrase = dialog.getByLabelText('Backup Passphrase')
    await fireEvent.input(passphrase, { target: { value: 'wrong' } })
    api.importBackups
      .mockResolvedValueOnce(result({ imported: 1, total: 3, not_imported: [locked(DOCS), locked(MUSIC)] }))
      .mockResolvedValueOnce(result({ imported: 2, total: 2 }))
    await fireEvent.click(importButton(dialog))
    await dialog.findByRole('alert')

    // Only the backups that are still missing stay selected.
    expect(importButton(dialog).textContent).toContain('Import 2 Backups')
    await fireEvent.input(passphrase, { target: { value: 'right' } })
    await fireEvent.click(importButton(dialog))

    await vi.waitFor(() => expect(dialogOpen()).toBe(false))
    expect(api.importBackups).toHaveBeenLastCalledWith(1, [DOCS, MUSIC], 'right')
    expect(api.scanStorage).toHaveBeenCalledTimes(1)
  })

  it('lets a person import without a passphrase and learn which backups are locked', async () => {
    const dialog = await openDialog([PHOTOS, DOCS])
    api.importBackups.mockResolvedValueOnce(result({
      imported: 1, total: 2, not_imported: [locked(DOCS, 'This backup is locked. Enter the Backup Passphrase it was made with.')],
    }))
    expect(importButton(dialog).disabled).toBe(false)
    await fireEvent.click(importButton(dialog))
    await dialog.findByRole('alert')
    expect(dialog.getByRole('list', { name: 'Backups not imported' }).textContent).toContain('Enter the Backup Passphrase')
  })

  it('offers the passphrase when only the import found a backup locked', async () => {
    const dialog = await openDialog([PHOTOS])
    expect(dialog.queryByLabelText('Backup Passphrase')).toBeNull()
    api.importBackups.mockResolvedValueOnce(result({ total: 1, not_imported: [locked(PHOTOS)] }))
    await fireEvent.click(importButton(dialog))
    expect(await dialog.findByLabelText('Backup Passphrase')).toBeTruthy()
  })

  it('forgets the last result when the storage is scanned again', async () => {
    const dialog = await openDialog([PHOTOS])
    api.importBackups.mockResolvedValueOnce(result({ total: 1, not_imported: [locked(PHOTOS)] }))
    await fireEvent.click(importButton(dialog))
    await dialog.findByRole('alert')
    await fireEvent.click(dialog.getByRole('button', { name: 'Scan' }))
    await vi.waitFor(() => expect(dialog.queryByRole('alert')).toBeNull())
  })
})

describe('Backups a scan leaves out (#1015)', () => {
  const NEWER = { storage_path: 'docs/run9', job_name: 'docs', reason: 'unsupported_format', message: 'A newer Vault made this backup.' }
  const FOLDER = { storage_path: 'music', job_name: '', reason: 'storage_unreadable', message: 'Vault could not read this folder.' }

  async function scanWith(response) {
    api.scanStorage.mockResolvedValue(response)
    render(Storage)
    await fireEvent.click(await screen.findByRole('button', { name: 'Import backups: NAS' }))
    return within(await screen.findByRole('dialog', { name: /Import Backups/ }))
  }

  beforeEach(() => {
    vi.clearAllMocks()
    api.listStorage.mockResolvedValue([{
      id: 1, name: 'NAS', type: 'local', config: '{"path":"/mnt/nas"}', dedup_enabled: true,
      last_health_check_status: 'ok', breaker_state: 'closed', created_at: '2026-10-01T00:00:00Z',
    }])
  })

  it('lists them with their reasons beside the backups that can be imported', async () => {
    const dialog = await scanWith({ backups: [PHOTOS], skipped: [NEWER, FOLDER] })
    expect((await dialog.findByRole('alert')).textContent).toContain('2 backups or folders on this storage cannot be imported')
    const items = within(dialog.getByRole('list', { name: 'Backups that cannot be imported' })).getAllByRole('listitem')
    expect(items.map((i) => i.textContent)).toEqual([
      expect.stringMatching(/docs.*docs\/run9.*A newer Vault made this backup\./s),
      expect.stringMatching(/Unknown Job.*music.*could not read this folder\./s),
    ])
    expect(importButton(dialog).textContent).toContain('Import 1 Backup')
  })

  it('does not say the storage is empty when every backup was left out', async () => {
    const dialog = await scanWith({ backups: [], skipped: [NEWER] })
    expect((await dialog.findByRole('alert')).textContent).toContain('1 backup or folder on this storage cannot be imported')
    expect(dialog.getByText('No backups to import')).toBeTruthy()
    expect(dialog.queryByText('No native Vault backups found')).toBeNull()
  })

  it('says nothing when none was left out, and forgets them on a new scan', async () => {
    const dialog = await scanWith({ backups: [], skipped: [NEWER] })
    await dialog.findByRole('alert')
    api.scanStorage.mockResolvedValue({ backups: [], skipped: [] })
    await fireEvent.click(dialog.getByRole('button', { name: 'Scan' }))
    expect(await dialog.findByText('No native Vault backups found')).toBeTruthy()
    expect(dialog.queryByRole('alert')).toBeNull()
  })
})

describe('Import Backups for the destination on screen (#1050)', () => {
  const dest = (id, name) => ({ id, name, type: 'local', config: '{"path":"/mnt/x"}', created_at: '2026-10-01T00:00:00Z' })
  const open = async (name) => {
    await fireEvent.click(await screen.findByRole('button', { name: `Import backups: ${name}` }))
    return within(await screen.findByRole('dialog', { name: new RegExp(`Import Backups.*${name}`) }))
  }

  beforeEach(() => {
    vi.clearAllMocks()
    api.listStorage.mockResolvedValue([dest(1, 'Slow'), dest(2, 'Fast')])
  })

  it('ignores a scan of a destination whose dialog was closed', async () => {
    let finishSlow
    api.scanStorage.mockImplementation((id) => (id === 1 ? new Promise((r) => { finishSlow = r }) : Promise.resolve({ backups: [MUSIC] })))
    render(Storage)
    const slow = await open('Slow')
    await fireEvent.click(slow.getByRole('button', { name: 'Close' }))
    await vi.waitFor(() => expect(dialogOpen()).toBe(false))
    const dialog = await open('Fast')
    await dialog.findByText(MUSIC.storage_path)
    finishSlow({ backups: [PHOTOS] })
    await new Promise((r) => setTimeout(r, 20))
    expect(dialog.queryByText(PHOTOS.storage_path)).toBeNull()
    expect(dialog.getByText(MUSIC.storage_path)).toBeTruthy()
  })

  it('offers an encrypted database copy when there is nothing else to import', async () => {
    api.scanStorage.mockResolvedValue({ backups: [], vault_db: { path: '_vault/vault.db.latest.age', encrypted: true, modified_at: '2026-10-01T04:00:00Z' } })
    render(Storage)
    const dialog = await open('Fast')
    await fireEvent.click(await dialog.findByText('Restore Full Database'))
    const button = dialog.getByRole('button', { name: /Vault Database/ })
    expect(button.disabled).toBe(true)
    await fireEvent.input(dialog.getByLabelText('Backup Passphrase of this database copy'), { target: { value: 'secret' } })
    await fireEvent.click(button)
    const confirm = within(await screen.findByRole('dialog', { name: 'Replace Vault Database' }))
    await fireEvent.input(confirm.getByRole('textbox'), { target: { value: 'REPLACE' } })
    await fireEvent.click(confirm.getByRole('button', { name: 'Replace Database' }))
    await vi.waitFor(() => expect(api.restoreDB).toHaveBeenCalledWith(2, '_vault/vault.db.latest.age', 'secret'))
  })
})

describe('Storage list (#1051)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.listStorage.mockResolvedValue([{ id: 1, name: 'NAS', type: 'local', config: '{"path":"/mnt/x"}', created_at: '2026-10-01T00:00:00Z' }])
  })

  it('says when it could not check what uses a destination', async () => {
    render(Storage)
    const button = await screen.findByRole('button', { name: 'Delete storage: NAS' })
    api.getDependentJobs.mockRejectedValueOnce(new Error('db busy'))
    await fireEvent.click(button)
    expect((await screen.findByText(/could not check which jobs/)).textContent).toContain('db busy')
  })

  it('keeps the list on the page while it reloads', async () => {
    render(Storage)
    const button = await screen.findByRole('button', { name: 'Test: NAS' })
    let finish
    api.listStorage.mockImplementationOnce(() => new Promise((r) => { finish = r }))
    await fireEvent.click(button)
    await vi.waitFor(() => expect(finish).toBeTypeOf('function'))
    expect(screen.getByRole('button', { name: 'Delete storage: NAS' })).toBeTruthy()
    finish([])
  })
})
