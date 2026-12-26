// Disaster Recovery wizard: Step 1 uses the Storage form's recovery mode, and
// passphrase guidance points at the real Settings tab (#887).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'

const api = vi.hoisted(() => ({
  listJobs: vi.fn(async () => []),
  listStorage: vi.fn(async () => []),
  createStorage: vi.fn(async (p) => ({ id: 7, ...p })),
  updateStorage: vi.fn(async (id, p) => ({ id, ...p })),
  deleteStorage: vi.fn(async () => null),
  detectStorageDedup: vi.fn(async () => ({ dedup_repository: false })),
  listDBBackups: vi.fn(),
  restoreDB: vi.fn(async () => {
    throw new Error('')
  }),
}))
vi.mock('../lib/api.js', () => ({ api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }) }))

import RecoverWizard from './RecoverWizard.svelte'

const backup = (encrypted) => ({ path: '_vault/vault.db.gz', name: 'vault.db.gz', size: 1024, timestamp: '2026-12-01T00:00:00Z', is_latest: true, encrypted })

async function connect() {
  await fireEvent.input(screen.getByLabelText(/^Name/), { target: { value: 'old nas' } })
  const path = screen.getByRole('textbox', { name: 'Path' })
  await fireEvent.input(path, { target: { value: '/mnt/remotes/old/vault' } })
  await fireEvent.submit(path.closest('form'))
}

describe('RecoverWizard', () => {
  beforeEach(() => vi.clearAllMocks())

  it('Step 1 hides the write-time destination options', () => {
    render(RecoverWizard)
    expect(screen.getByRole('heading', { name: /Connect the storage/ })).toBeTruthy()
    expect(screen.queryByText('Stage temporary backups beside this destination')).toBeNull()
    expect(screen.queryByLabelText(/Disk write speed limit/)).toBeNull()
    expect(screen.queryByRole('checkbox', { name: 'Enable deduplication' })).toBeNull()
    expect(screen.queryByRole('combobox', { name: 'Counts as offsite copy' })).toBeNull()
    expect(screen.getByRole('button', { name: 'Test connection' })).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Connect' })).toBeTruthy()
  })

  it('points the passphrase step at Settings → Security', async () => {
    api.listDBBackups.mockResolvedValue([backup(true)])
    render(RecoverWizard)
    await connect()
    expect(await screen.findByRole('heading', { name: 'Enter your Backup Passphrase' })).toBeTruthy()
    expect(screen.getByText(/Settings → Security/)).toBeTruthy()
    expect(screen.getByLabelText('Your Backup Passphrase')).toBeTruthy()

    await fireEvent.input(screen.getByLabelText('Your Backup Passphrase'), { target: { value: 'wrong' } })
    await fireEvent.submit(screen.getByLabelText('Your Backup Passphrase').closest('form'))
    expect(await screen.findByText(/in Settings → Security on your old server/)).toBeTruthy()
    expect(document.body.textContent).not.toMatch(/Settings → Encryption|backup password/i)
  })

  // A connection saved for storage with no backups is discarded, so the
  // corrected one is checked for deduplicated backups again rather than
  // keeping dedup_enabled from the wrong path (#900).
  it.each([
    ['finds no backups', () => api.listDBBackups.mockResolvedValueOnce([])],
    ['cannot list backups', () => api.listDBBackups.mockRejectedValueOnce(new Error('timeout'))],
  ])('discards a connection that %s, and the next Connect detects again', async (_, firstList) => {
    firstList()
    api.listDBBackups.mockResolvedValueOnce([backup(false)])
    api.detectStorageDedup.mockResolvedValueOnce({ dedup_repository: false }).mockResolvedValueOnce({ dedup_repository: true })
    render(RecoverWizard)
    await connect()
    await vi.waitFor(() => expect(api.deleteStorage).toHaveBeenCalledWith(7))
    expect(screen.getByRole('heading', { name: /Connect the storage/ })).toBeTruthy()

    const path = screen.getByRole('textbox', { name: 'Path' })
    expect(path.value).toBe('/mnt/remotes/old/vault')
    await fireEvent.input(path, { target: { value: '/mnt/remotes/old/backups' } })
    await fireEvent.submit(path.closest('form'))
    expect(await screen.findByRole('heading', { name: /Choose which backup/ })).toBeTruthy()
    expect(api.updateStorage).not.toHaveBeenCalled()
    expect(api.createStorage).toHaveBeenCalledTimes(2)
    expect(api.createStorage.mock.calls[1][0].dedup_enabled).toBe(true)
    expect(screen.getByTestId('recover-dedup-notice').textContent).toBe('Deduplicated backups found on this storage.')
  })

  // Connect stays busy while the saved connection is listed, so a second
  // click cannot save it again under the same name (#900).
  it('keeps Connect disabled while it lists the backups', async () => {
    let list
    api.listDBBackups.mockImplementationOnce(() => new Promise((resolve) => { list = resolve }))
    render(RecoverWizard)
    await connect()
    await vi.waitFor(() => expect(api.listDBBackups).toHaveBeenCalled())
    const busy = screen.getByRole('button', { name: 'Saving...' })
    expect(busy.disabled).toBe(true)
    await fireEvent.submit(screen.getByRole('textbox', { name: 'Path' }).closest('form'))
    expect(api.createStorage).toHaveBeenCalledTimes(1)
    list([backup(false)])
    expect(await screen.findByRole('heading', { name: /Choose which backup/ })).toBeTruthy()
  })

  it('points unencrypted backups at Settings → Security', async () => {
    api.listDBBackups.mockResolvedValue([backup(false)])
    render(RecoverWizard)
    await connect()
    expect(await screen.findByRole('heading', { name: /Choose which backup/ })).toBeTruthy()
    expect(screen.getByText(/set a Backup Passphrase in Settings → Security/)).toBeTruthy()
    expect(document.body.textContent).not.toMatch(/Settings → Encryption|backup password/i)
  })

  it('calls only the newest backup the most recent one (#1042)', async () => {
    api.listDBBackups.mockResolvedValue([
      { ...backup(false), path: 'a', name: 'vault.db.latest.gz' },
      { ...backup(false), path: 'b', name: 'vault.db.latest', timestamp: '2026-11-01T00:00:00Z' },
    ])
    render(RecoverWizard)
    await connect()
    await screen.findByRole('heading', { name: 'Choose which backup to restore' })
    expect(screen.getAllByRole('radio')).toHaveLength(2)
    expect(screen.getAllByText('Most recent backup')).toHaveLength(1)
  })

  it('removes its connection when the person leaves before a restore', async () => {
    api.listDBBackups.mockResolvedValue([backup(false)])
    const { unmount } = render(RecoverWizard)
    await connect()
    await screen.findByRole('heading', { name: 'Choose which backup to restore' })
    expect(api.deleteStorage).not.toHaveBeenCalled()
    unmount()
    expect(api.deleteStorage).toHaveBeenCalledExactlyOnceWith(7)
  })

  it('removes a connection whose backup list arrives after the person left', async () => {
    let answer
    api.listDBBackups.mockReturnValue(new Promise((resolve) => { answer = resolve }))
    const { unmount } = render(RecoverWizard)
    await connect()
    await vi.waitFor(() => expect(api.listDBBackups).toHaveBeenCalled())
    unmount()
    expect(api.deleteStorage).not.toHaveBeenCalled()
    answer([backup(false)])
    await vi.waitFor(() => expect(api.deleteStorage).toHaveBeenCalledExactlyOnceWith(7))
  })

  it('never removes a Destination once a restore has started', async () => {
    api.listDBBackups.mockResolvedValue([backup(false)])
    api.restoreDB.mockResolvedValueOnce({})
    const { unmount } = render(RecoverWizard)
    await connect()
    await fireEvent.click(await screen.findByRole('button', { name: 'Restore this backup' }))
    await fireEvent.click(await screen.findByRole('button', { name: 'Yes, restore my settings' }))
    await vi.waitFor(() => expect(api.restoreDB).toHaveBeenCalled())
    unmount()
    expect(api.deleteStorage).not.toHaveBeenCalled()
  })
})
