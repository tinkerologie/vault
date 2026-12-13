// "Counts as offsite copy" override on the Storage form (#785).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'

const api = vi.hoisted(() => ({
  createStorage: vi.fn(async (p) => ({ id: 9, ...p })),
  updateStorage: vi.fn(async (id, p) => ({ id, ...p })),
}))
vi.mock('../lib/api.js', () => ({ api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }) }))

import StorageForm from './StorageForm.svelte'

const select = () => screen.getByRole('combobox', { name: 'Counts as offsite copy' })

describe('StorageForm offsite override', () => {
  beforeEach(() => vi.clearAllMocks())

  it('defaults to automatic, explained for the backend, and sends null', async () => {
    render(StorageForm, { props: { initial: null, validateLocalPath: () => '' } })
    expect(select().value).toBe('auto')
    expect(screen.getByRole('option', { name: /Automatic: no/ })).toBeTruthy()
    await fireEvent.input(screen.getByLabelText(/^Name/), { target: { value: 'usb' } })
    await fireEvent.input(screen.getByLabelText('Path'), { target: { value: '/mnt/disks/usb/vault' } })
    await fireEvent.submit(select().closest('form'))
    await vi.waitFor(() => expect(api.createStorage).toHaveBeenCalled())
    expect(api.createStorage.mock.calls[0][0].counts_as_offsite).toBeNull()
  })

  it('explains the remote default for network storage', () => {
    render(StorageForm, { props: { initial: { id: 2, name: 'nas', type: 'smb', config: '{"host":"nas","share":"b"}', counts_as_offsite: null } } })
    expect(screen.getByRole('option', { name: /Automatic: yes/ })).toBeTruthy()
  })

  it('loads a saved override and sends the change', async () => {
    render(StorageForm, { props: { initial: { id: 3, name: 'nas', type: 'smb', config: '{"host":"nas","share":"b"}', counts_as_offsite: false } } })
    expect(select().value).toBe('no')
    await fireEvent.change(select(), { target: { value: 'yes' } })
    await fireEvent.submit(select().closest('form'))
    await vi.waitFor(() => expect(api.updateStorage).toHaveBeenCalled())
    expect(api.updateStorage.mock.calls[0][1].counts_as_offsite).toBe(true)
  })
})
