// What the destination form refuses or warns about before a save (#1051).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'

const api = vi.hoisted(() => ({
  createStorage: vi.fn(async (d) => ({ id: 9, ...d })),
  updateStorage: vi.fn(async (id, d) => ({ id, ...d })),
  pathExists: vi.fn(async () => ({ exists: true, is_dir: true })),
  getDependentJobs: vi.fn(async () => ({ restore_point_count: 3 })),
}))
vi.mock('../lib/api.js', () => ({ api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }) }))

import StorageForm from './StorageForm.svelte'

const local = { id: 5, name: 'Disk', type: 'local', config: '{"path":"/mnt/disks/a"}' }

describe('StorageForm checks (#1051)', () => {
  beforeEach(() => vi.clearAllMocks())

  it.each([
    ['SFTP', 'Enter the host and the username.', 'cfg_host'],
    ['SMB / CIFS', 'Enter the host and the share.', 'cfg_smbhost'],
  ])('does not save %s without its server', async (type, message, first) => {
    render(StorageForm)
    await fireEvent.click(screen.getByRole('button', { name: type }))
    await fireEvent.input(screen.getByLabelText('Name'), { target: { value: 'NAS' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Add Storage' }))
    expect((await screen.findByRole('alert')).textContent).toBe(message)
    expect(document.activeElement.id).toBe(first)
    expect(document.activeElement.getAttribute('aria-invalid')).toBe('true')
    expect(api.createStorage).not.toHaveBeenCalled()
  })

  it('keeps the type of a saved destination', () => {
    render(StorageForm, { props: { initial: local } })
    expect(screen.getByRole('button', { name: 'SFTP' }).disabled).toBe(true)
    expect(screen.getByRole('button', { name: 'Local Path' }).disabled).toBe(false)
  })

  it('warns that Restore Points stay at the old location', async () => {
    render(StorageForm, { props: { initial: local } })
    expect(screen.queryByText(/old location/)).toBeNull()
    await fireEvent.input(screen.getByLabelText('Path', { selector: 'input' }), { target: { value: '/mnt/disks/b' } })
    expect(await screen.findByText(/3 Restore Points are stored at the old location/)).toBeTruthy()
  })

  it('reports a local folder that does not exist after saving', async () => {
    api.pathExists.mockResolvedValueOnce({ exists: false })
    const onsaved = vi.fn()
    render(StorageForm, { props: { initial: local, submitLabel: 'Save Changes', onsaved } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save Changes' }))
    await vi.waitFor(() => expect(onsaved).toHaveBeenCalled())
    expect(api.updateStorage).toHaveBeenCalled()
    expect(onsaved.mock.calls[0][1].missingFolder).toBe('/mnt/disks/a')
  })
})
