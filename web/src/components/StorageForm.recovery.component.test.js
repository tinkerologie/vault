// Disaster Recovery Step 1 connects existing backups, so the form's recovery
// mode hides the write-time options and saves neutral defaults (#887).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'

const api = vi.hoisted(() => ({
  createStorage: vi.fn(async (p) => ({ id: 9, ...p })),
  updateStorage: vi.fn(async (id, p) => ({ id, ...p })),
  testStorageConfig: vi.fn(async () => ({ success: true })),
}))
vi.mock('../lib/api.js', () => ({ api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }) }))

import StorageForm from './StorageForm.svelte'

const WRITE_TIME = [
  () => screen.queryByRole('checkbox', { name: /Stage temporary backups beside this destination/ }),
  () => screen.queryByLabelText(/Disk write speed limit|Bandwidth limit/),
  () => screen.queryByRole('checkbox', { name: 'Enable deduplication' }),
  () => screen.queryByText(/Cannot be changed after creating the destination/),
  () => screen.queryByRole('combobox', { name: 'Counts as offsite copy' }),
]

describe('StorageForm recovery mode', () => {
  beforeEach(() => vi.clearAllMocks())

  it('shows every write-time option in the normal form', () => {
    render(StorageForm, { props: { initial: null } })
    for (const find of WRITE_TIME) expect(find()).not.toBeNull()
  })

  it('hides the write-time options for a local path', () => {
    render(StorageForm, { props: { initial: null, mode: 'recovery' } })
    for (const find of WRITE_TIME) expect(find()).toBeNull()
  })

  it('keeps the connection, credential and test controls', async () => {
    render(StorageForm, { props: { initial: null, mode: 'recovery', submitLabel: 'Connect' } })
    expect(screen.getByLabelText(/^Name/)).toBeTruthy()
    expect(screen.getByRole('group', { name: 'Storage type' })).toBeTruthy()
    expect(screen.getByRole('textbox', { name: 'Path' })).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: /SFTP/ }))
    for (const label of ['Host', 'Port', 'Username', 'Password', 'Remote Path', 'Host Key Fingerprint']) {
      expect(screen.getByLabelText(label, { exact: true })).toBeTruthy()
    }
    expect(screen.queryByLabelText(/Bandwidth limit/)).toBeNull()
    expect(screen.getByRole('button', { name: 'Test connection' })).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Connect' })).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Cancel' })).toBeTruthy()
  })

  it('saves neutral write-time values', async () => {
    render(StorageForm, { props: { initial: null, mode: 'recovery' } })
    await fireEvent.input(screen.getByLabelText(/^Name/), { target: { value: 'old nas' } })
    const path = screen.getByRole('textbox', { name: 'Path' })
    await fireEvent.input(path, { target: { value: '/mnt/remotes/old/vault' } })
    await fireEvent.submit(path.closest('form'))
    await vi.waitFor(() => expect(api.createStorage).toHaveBeenCalled())
    const payload = api.createStorage.mock.calls[0][0]
    expect(payload).toMatchObject({
      name: 'old nas',
      type: 'local',
      dedup_enabled: false,
      backup_database_enabled: false,
      stage_beside_destination: false,
      counts_as_offsite: null,
    })
    const cfg = JSON.parse(payload.config)
    expect(cfg.path).toBe('/mnt/remotes/old/vault')
    expect(cfg.bandwidth_limit_mbps).toBe(0)
  })

  it('does not change the write-time values of an existing destination', async () => {
    const initial = {
      id: 4, name: 'usb', type: 'local',
      config: JSON.stringify({ path: '/mnt/disks/usb/vault', bandwidth_limit_mbps: 80 }),
      dedup_enabled: true, stage_beside_destination: true, counts_as_offsite: true,
    }
    render(StorageForm, { props: { initial, mode: 'recovery' } })
    await fireEvent.submit(screen.getByRole('textbox', { name: 'Path' }).closest('form'))
    await vi.waitFor(() => expect(api.updateStorage).toHaveBeenCalled())
    const payload = api.updateStorage.mock.calls[0][1]
    expect(payload).toMatchObject({ dedup_enabled: true, stage_beside_destination: true, counts_as_offsite: true })
    expect(JSON.parse(payload.config).bandwidth_limit_mbps).toBe(80)
  })
})

// The empty-path warning waits for the user (#887, F15).
describe('StorageForm empty local path warning', () => {
  const EMPTY = 'Choose a directory for this destination.'

  it('is hidden before any input', () => {
    render(StorageForm, { props: { initial: null } })
    expect(screen.queryByText(EMPTY)).toBeNull()
    expect(screen.getByText(/Use a dedicated folder/)).toBeTruthy()
  })

  it('shows once the field is left empty', async () => {
    render(StorageForm, { props: { initial: null } })
    const path = screen.getByRole('textbox', { name: 'Path' })
    await fireEvent.focusIn(path)
    await fireEvent.focusOut(path)
    expect(screen.getByText(EMPTY)).toBeTruthy()
  })

  it('shows after typing and clearing the field', async () => {
    render(StorageForm, { props: { initial: null } })
    const path = screen.getByRole('textbox', { name: 'Path' })
    await fireEvent.input(path, { target: { value: '/' } })
    await fireEvent.input(path, { target: { value: '' } })
    expect(screen.getByText(EMPTY)).toBeTruthy()
  })

  it('shows on submit', async () => {
    render(StorageForm, { props: { initial: null } })
    await fireEvent.input(screen.getByLabelText(/^Name/), { target: { value: 'usb' } })
    await fireEvent.submit(screen.getByRole('textbox', { name: 'Path' }).closest('form'))
    expect(screen.getByText(EMPTY)).toBeTruthy()
    expect(api.createStorage).not.toHaveBeenCalled()
  })

  it('still flags an unsafe path straight away', async () => {
    render(StorageForm, { props: { initial: { id: 1, name: 'x', type: 'local', config: '{"path":"/etc"}' } } })
    expect(screen.getByTestId('local-path-hint').textContent).toMatch(/protected system location/)
  })
})
