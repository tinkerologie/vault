// "Check health only when a backup starts" on the Storage form (#961).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'

const api = vi.hoisted(() => ({
  createStorage: vi.fn(async (p) => ({ id: 9, ...p })),
  updateStorage: vi.fn(async (id, p) => ({ id, ...p })),
}))
vi.mock('../lib/api.js', () => ({ api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }) }))

import StorageForm from './StorageForm.svelte'

const toggle = () => screen.getByRole('checkbox', { name: /Check health only when a backup starts/ })

describe('StorageForm on-demand health check', () => {
  beforeEach(() => vi.clearAllMocks())

  it('is off for a new destination, explains itself, and sends false', async () => {
    render(StorageForm, { props: { initial: null, validateLocalPath: () => '' } })
    expect(toggle().checked).toBe(false)
    expect(toggle().getAttribute('aria-describedby')).toBeTruthy()
    const help = document.getElementById(toggle().getAttribute('aria-describedby'))
    expect(help.textContent).toMatch(/powered off between backups/)
    expect(help.textContent).toMatch(/each backup checks it when it starts/i)
    await fireEvent.input(screen.getByLabelText(/^Name/), { target: { value: 'usb' } })
    await fireEvent.input(screen.getByLabelText('Path'), { target: { value: '/mnt/disks/usb/vault' } })
    await fireEvent.submit(toggle().closest('form'))
    await vi.waitFor(() => expect(api.createStorage).toHaveBeenCalled())
    expect(api.createStorage.mock.calls[0][0].health_check_on_demand).toBe(false)
  })

  it('loads the saved setting and sends the change', async () => {
    render(StorageForm, { props: { initial: { id: 3, name: 'nas', type: 'smb', config: '{"host":"nas","share":"b"}', health_check_on_demand: false } } })
    expect(toggle().checked).toBe(false)
    await fireEvent.click(toggle())
    await fireEvent.submit(toggle().closest('form'))
    await vi.waitFor(() => expect(api.updateStorage).toHaveBeenCalled())
    expect(api.updateStorage.mock.calls[0][1].health_check_on_demand).toBe(true)
  })

  it('is hidden while connecting storage for recovery', () => {
    render(StorageForm, { props: { initial: null, recovery: true, validateLocalPath: () => '' } })
    expect(screen.queryByRole('checkbox', { name: /Check health only when a backup starts/ })).toBeNull()
  })
})
