// Proxmox Backup Server inside the destination form (#1118).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte'

const api = vi.hoisted(() => ({ createStorage: vi.fn(), updateStorage: vi.fn(), testStorageConfig: vi.fn(), getDependentJobs: vi.fn() }))
vi.mock('../lib/api.js', () => ({ api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }) }))

import StorageForm from './StorageForm.svelte'

const MARKER = '••••••••'
const saved = {
  id: 7, name: 'Backup Server', type: 'pbs', dedup_enabled: false,
  config: JSON.stringify({ host: 'pbs.example.com', port: 8007, datastore: 'store', token_id: 'vault@pbs!unraid', token_secret: MARKER, fingerprint: 'AB:CD' }),
}
const field = (name) => screen.getByLabelText(name)
const type = (name, value) => fireEvent.input(field(name), { target: { value } })
const click = (name) => fireEvent.click(screen.getByRole('button', { name }))
const sent = (mock, arg = 0) => JSON.parse(mock.mock.calls.at(-1)[arg].config)

beforeEach(() => {
  api.createStorage.mockReset().mockResolvedValue({ id: 1 })
  api.updateStorage.mockReset().mockResolvedValue({ id: 7 })
  api.testStorageConfig.mockReset().mockResolvedValue({ success: true })
  api.getDependentJobs.mockReset().mockResolvedValue({ restore_point_count: 0 })
})

describe('Proxmox Backup Server destination', () => {
  it('saves a new destination without deduplication', async () => {
    render(StorageForm)
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Enable deduplication' }))
    await click('Proxmox Backup Server')
    expect(screen.queryByRole('checkbox', { name: 'Enable deduplication' })).toBeNull()
    expect(screen.getByText('DatastorePowerUser')).toBeTruthy()
    expect(screen.getByText(/Automatic: yes/)).toBeTruthy()

    await type('Name', 'Backup Server')
    await click('Add Storage')
    expect(screen.getByRole('alert').textContent).toBe('Enter the host and the datastore and the API token ID and the API token secret.')
    expect(field('Host').getAttribute('aria-invalid')).toBe('true')
    expect(api.createStorage).not.toHaveBeenCalled()

    await type('Host', 'pbs.example.com')
    await type('Datastore', 'store')
    await type('Namespace (optional)', 'unraid')
    await type('API token ID', 'vault@pbs!unraid')
    await type('API token secret', 'typed')
    await click('Add Storage')
    await waitFor(() => expect(api.createStorage).toHaveBeenCalled())
    expect(api.createStorage.mock.calls[0][0]).toMatchObject({ type: 'pbs', dedup_enabled: false, counts_as_offsite: null })
    expect(sent(api.createStorage)).toEqual({
      host: 'pbs.example.com', port: 8007, datastore: 'store', namespace: 'unraid',
      token_id: 'vault@pbs!unraid', token_secret: 'typed', fingerprint: '', retention_mode: 'pbs', bandwidth_limit_mbps: 0,
    })
  })

  it('says what each retention mode does, and saves it (#1128)', async () => {
    render(StorageForm, { props: { initial: saved, submitLabel: 'Save' } })
    expect(field('Retention').value).toBe('pbs') // a Destination saved before the setting
    expect(screen.getByText(/Set up a prune job in Proxmox Backup Server/)).toBeTruthy()
    await fireEvent.change(field('Retention'), { target: { value: 'vault' } })
    expect(screen.getByText(/Vault deletes the snapshots that the Retention Policy of the Job does not keep/)).toBeTruthy()
    await click('Save')
    await waitFor(() => expect(api.updateStorage).toHaveBeenCalled())
    expect(sent(api.updateStorage, 1)).toMatchObject({ retention_mode: 'vault', host: 'pbs.example.com' })
  })

  it('keeps the saved secret when the server stays the same', async () => {
    render(StorageForm, { props: { initial: saved, submitLabel: 'Save' } })
    expect(field('API token secret').value).toBe('')
    expect(screen.getByText('Saved. Leave blank to keep it.')).toBeTruthy()
    // The same fingerprint and host in another spelling.
    await type('Certificate fingerprint (optional)', 'abcd')
    await type('Host', 'PBS.example.com')
    await type('Namespace (optional)', 'unraid')
    await click('Save')
    await waitFor(() => expect(api.updateStorage).toHaveBeenCalled())
    expect(sent(api.updateStorage, 1)).toMatchObject({ namespace: 'unraid', token_secret: MARKER })
  })

  it.each([['Host', 'other.example.com'], ['Port', '8008'], ['Datastore', 'other'], ['Certificate fingerprint (optional)', 'ef:01']])(
    'asks for the secret again when the %s changes', async (name, value) => {
      render(StorageForm, { props: { initial: saved, submitLabel: 'Save' } })
      await type(name, value)
      expect(screen.getByText(/Enter the secret again/)).toBeTruthy()
      await click('Save')
      expect(screen.getByRole('alert').textContent).toBe('Enter the API token secret.')
      expect(field('API token secret').getAttribute('aria-invalid')).toBe('true')
      expect(api.updateStorage).not.toHaveBeenCalled()

      await type('API token secret', 'typed')
      expect(screen.queryByText(/Enter the secret again/)).toBeNull()
      await click('Save')
      await waitFor(() => expect(api.updateStorage).toHaveBeenCalled())
      expect(sent(api.updateStorage, 1).token_secret).toBe('typed')
    })

  it.each([[3, /^3 Restore Points were made with the token vault@pbs!unraid\./], [1, /^1 Restore Point was made/], [-1, /^Restore Points can exist/], [0, null]])(
    'warns about another token when the Destination has %i Restore Points', async (count, text) => {
      if (count < 0) api.getDependentJobs.mockRejectedValue(new Error('offline'))
      else api.getDependentJobs.mockResolvedValue({ restore_point_count: count })
      render(StorageForm, { props: { initial: saved, submitLabel: 'Save' } })
      await type('API token secret', 'typed')
      expect(api.getDependentJobs).not.toHaveBeenCalled()
      await type('API token ID', 'vault@pbs!other')
      await waitFor(() => expect(api.getDependentJobs).toHaveBeenCalledWith(7))
      if (!text) return expect(screen.queryByTestId('token-changed')).toBeNull()
      const notice = await screen.findByTestId('token-changed')
      expect(notice.textContent.trim()).toMatch(text)
      expect(notice.textContent).toContain('Change Owner')
      await type('API token ID', 'vault@pbs!unraid')
      expect(screen.queryByTestId('token-changed')).toBeNull()
    })

  it('is not offered when connecting to existing backups', () => {
    render(StorageForm, { props: { recovery: true } })
    expect(screen.queryByRole('button', { name: 'Proxmox Backup Server' })).toBeNull()
  })
})
