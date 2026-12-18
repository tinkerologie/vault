// Disaster Recovery wizard: Step 1 uses the Storage form's recovery mode, and
// passphrase guidance points at the real Settings tab (#887).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'

const api = vi.hoisted(() => ({
  listJobs: vi.fn(async () => []),
  listStorage: vi.fn(async () => []),
  createStorage: vi.fn(async (p) => ({ id: 7, ...p })),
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

  it('points unencrypted backups at Settings → Security', async () => {
    api.listDBBackups.mockResolvedValue([backup(false)])
    render(RecoverWizard)
    await connect()
    expect(await screen.findByRole('heading', { name: /Choose which backup/ })).toBeTruthy()
    expect(screen.getByText(/set a Backup Passphrase in Settings → Security/)).toBeTruthy()
    expect(document.body.textContent).not.toMatch(/Settings → Encryption|backup password/i)
  })
})
