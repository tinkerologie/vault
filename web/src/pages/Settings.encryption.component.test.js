// Settings → Security: turning encryption off names the Jobs that need it (#1055).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import Settings from './Settings.svelte'
import { navigate } from '../lib/router.svelte.js'
import { api } from '../lib/api.js'

const client = vi.hoisted(() => ({ remote: false }))

vi.mock('../lib/auth.svelte.js', async (original) => ({ .../** @type {object} */ (await original()), isRemoteKeyClient: () => client.remote }))
vi.mock('../lib/api.js', () => ({
  isReplicaMode: () => false,
  isRemoteKeyClient: () => false,
  api: {
    health: vi.fn(async () => ({ version: 'test' })),
    getSettings: vi.fn(async () => ({ replication_enabled: 'false' })),
    getEncryptionStatus: vi.fn(async () => ({ encryption_enabled: true })),
    getStagingInfo: vi.fn(async () => null),
    getDatabaseInfo: vi.fn(async () => null),
    getAPIKeyStatus: vi.fn(async () => ({ enabled: false })),
    listJobs: vi.fn(),
    setEncryption: vi.fn(),
    getChangelog: vi.fn(async () => []),
    getLatestRelease: vi.fn(async () => null),
    getAppdataPath: vi.fn(async () => null),
    getRuntime: vi.fn(async () => null),
    listAssistantKeys: vi.fn(async () => []),
  },
}))

describe('Settings disable encryption', () => {
  beforeEach(() => vi.clearAllMocks())

  async function openDialog() {
    await navigate('/settings/security')
    render(Settings)
    await fireEvent.click(await screen.findByRole('button', { name: 'Disable encryption' }))
    return (await screen.findByRole('dialog', { name: 'Remove Encryption' })).textContent
  }

  it('names every Job that encrypts its backups', async () => {
    vi.mocked(api.listJobs).mockResolvedValue([
      { id: 1, name: 'Photos', encryption: 'age' }, { id: 2, name: 'Plain', encryption: 'none' }, { id: 3, name: 'Appdata', encryption: 'age' },
    ])
    const text = await openDialog()
    expect(text).toContain('2 Jobs encrypt their backups and will fail')
    expect(text).toContain('Photos, Appdata.')
    expect(text).not.toContain('Plain')
  })

  it('says nothing about Jobs when none encrypts', async () => {
    vi.mocked(api.listJobs).mockResolvedValue([{ id: 2, name: 'Plain', encryption: 'none' }])
    expect(await openDialog()).not.toContain('will fail')
  })

  it('still warns when the Jobs cannot be loaded', async () => {
    vi.mocked(api.listJobs).mockRejectedValue(new Error('offline'))
    expect(await openDialog()).toContain('could not check which Jobs encrypt')
  })
})

// Issue #1068: an API key alone can't remove or replace the passphrase.
describe('Settings current passphrase', () => {
  const refused = (code) => Object.assign(new Error('refused'), { status: 403, code })

  beforeEach(async () => {
    vi.resetAllMocks()
    client.remote = true
    vi.mocked(api.getEncryptionStatus).mockResolvedValue({ encryption_enabled: true })
    vi.mocked(api.listJobs).mockResolvedValue([])
    await navigate('/settings/security')
    render(Settings)
    await screen.findByRole('button', { name: 'Disable encryption' })
    return () => { client.remote = false }
  })

  const type = (label, value) => fireEvent.input(screen.getByLabelText(label), { target: { value } })

  async function openRemoval() {
    await fireEvent.click(screen.getByRole('button', { name: 'Disable encryption' }))
    return within(await screen.findByRole('dialog', { name: 'Remove Encryption' }))
  }

  it('removes the passphrase only with the current one, and lets you try again', async () => {
    const dialog = await openRemoval()
    const remove = dialog.getByRole('button', { name: 'Remove' })
    expect(remove).toHaveProperty('disabled', true)

    await type('Current passphrase', 'wrong')
    vi.mocked(api.setEncryption).mockRejectedValueOnce(refused('current_passphrase_wrong'))
    await fireEvent.click(remove)
    expect((await dialog.findByRole('alert')).textContent).toBe('The current passphrase is wrong')

    await type('Current passphrase', 'right')
    vi.mocked(api.setEncryption).mockResolvedValueOnce({})
    await fireEvent.click(dialog.getByRole('button', { name: 'Remove' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    expect(vi.mocked(api.setEncryption).mock.calls).toEqual([['', 'wrong'], ['', 'right']])
    expect(await screen.findByText('No encryption passphrase set')).toBeTruthy()
  })

  it('forgets the typed passphrase when the dialog is cancelled', async () => {
    let dialog = await openRemoval()
    await type('Current passphrase', 'typed')
    await fireEvent.click(dialog.getByRole('button', { name: 'Cancel' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    dialog = await openRemoval()
    expect(dialog.getByLabelText('Current passphrase')).toHaveProperty('value', '')
  })

  it('sends the current passphrase with a new one', async () => {
    vi.mocked(api.setEncryption).mockResolvedValue({})
    await fireEvent.click(screen.getByRole('button', { name: 'Change' }))
    await type('New passphrase', 'walnut-harbour-77')
    await type('Confirm new passphrase', 'walnut-harbour-77')
    const update = screen.getByRole('button', { name: 'Update Passphrase' })
    expect(update).toHaveProperty('disabled', true)
    await type('Current passphrase', 'right')
    await fireEvent.click(update)
    await waitFor(() => expect(api.setEncryption).toHaveBeenCalledWith('walnut-harbour-77', 'right'))
    await waitFor(() => expect(screen.queryByLabelText('Current passphrase')).toBeNull())
  })

  it('closes the dialog on any other failure', async () => {
    const dialog = await openRemoval()
    await type('Current passphrase', 'right')
    vi.mocked(api.setEncryption).mockRejectedValueOnce(new Error('internal server error'))
    await fireEvent.click(dialog.getByRole('button', { name: 'Remove' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    expect(screen.getByRole('button', { name: 'Disable encryption' })).toBeTruthy()
  })
})

describe('Settings current passphrase, without a key in the browser', () => {
  beforeEach(async () => {
    vi.resetAllMocks()
    vi.mocked(api.getEncryptionStatus).mockResolvedValue({ encryption_enabled: true })
    await navigate('/settings/security')
    render(Settings)
    await fireEvent.click(await screen.findByRole('button', { name: 'Change' }))
  })

  // A proxy can add the key without the page knowing.
  it('asks for it once the daemon does', async () => {
    expect(screen.queryByLabelText('Current passphrase')).toBeNull()
    for (const label of ['New passphrase', 'Confirm new passphrase']) {
      await fireEvent.input(screen.getByLabelText(label), { target: { value: 'walnut-harbour-77' } })
    }
    vi.mocked(api.setEncryption).mockRejectedValueOnce(Object.assign(new Error('refused'), { code: 'current_passphrase_required' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Update Passphrase' }))
    expect(await screen.findByLabelText('Current passphrase')).toBeTruthy()
    expect((screen.getByRole('alert')).textContent).toBe('Enter the current passphrase')
    expect(screen.getByLabelText('New passphrase')).toHaveProperty('value', 'walnut-harbour-77')
  })
})
