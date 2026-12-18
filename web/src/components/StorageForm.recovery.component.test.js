// Disaster Recovery Step 1 connects existing backups, so the form's recovery
// mode hides the write-time options and saves neutral defaults (#887).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'

const api = vi.hoisted(() => ({
  createStorage: vi.fn(async (p) => ({ id: 9, ...p })),
  updateStorage: vi.fn(async (id, p) => ({ id, ...p })),
  testStorageConfig: vi.fn(async () => ({ success: true })),
  detectStorageDedup: vi.fn(async () => ({ dedup_repository: false })),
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
    render(StorageForm, { props: { initial: null, recovery: true } })
    for (const find of WRITE_TIME) expect(find()).toBeNull()
  })

  it('keeps the connection, credential and test controls', async () => {
    render(StorageForm, { props: { initial: null, recovery: true, submitLabel: 'Connect' } })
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
    render(StorageForm, { props: { initial: null, recovery: true } })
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
    api.detectStorageDedup.mockResolvedValueOnce({ dedup_repository: true })
    render(StorageForm, { props: { initial, recovery: true } })
    await fireEvent.submit(screen.getByRole('textbox', { name: 'Path' }).closest('form'))
    await vi.waitFor(() => expect(api.updateStorage).toHaveBeenCalled())
    const payload = api.updateStorage.mock.calls[0][1]
    expect(payload).toMatchObject({ dedup_enabled: true, stage_beside_destination: true, counts_as_offsite: true })
    expect(JSON.parse(payload.config).bandwidth_limit_mbps).toBe(80)
  })
})

// Step 1 detects deduplicated storage before it saves, so the connection is
// right even if the wizard is abandoned (#900).
describe('StorageForm recovery mode dedup detection', () => {
  beforeEach(() => vi.clearAllMocks())

  async function connect(props = {}) {
    const onsaved = vi.fn()
    render(StorageForm, { props: { initial: null, recovery: true, submitLabel: 'Connect', onsaved, ...props } })
    if (!props.initial) {
      await fireEvent.input(screen.getByLabelText(/^Name/), { target: { value: 'old nas' } })
      await fireEvent.input(screen.getByRole('textbox', { name: 'Path' }), { target: { value: '/mnt/remotes/old/vault' } })
    }
    await fireEvent.click(screen.getByRole('button', { name: 'Connect' }))
    return onsaved
  }

  it('saves dedup_enabled: true on deduplicated storage', async () => {
    api.detectStorageDedup.mockResolvedValueOnce({ dedup_repository: true })
    const onsaved = await connect()
    await vi.waitFor(() => expect(api.createStorage).toHaveBeenCalled())
    expect(api.detectStorageDedup).toHaveBeenCalledTimes(1)
    const probe = api.detectStorageDedup.mock.calls[0][0]
    expect(probe).toMatchObject({ type: 'local' })
    expect(JSON.parse(probe.config).path).toBe('/mnt/remotes/old/vault')
    expect(api.createStorage.mock.calls[0][0].dedup_enabled).toBe(true)
    expect(screen.getByTestId('storage-test-result').textContent).toContain('Deduplicated backups found on this storage.')
    expect(onsaved).toHaveBeenCalledWith(expect.objectContaining({ id: 9 }), { dedupNotice: 'Deduplicated backups found on this storage.' })
  })

  it('saves dedup_enabled: false on classic storage', async () => {
    api.detectStorageDedup.mockResolvedValueOnce({ dedup_repository: false })
    const onsaved = await connect()
    await vi.waitFor(() => expect(api.createStorage).toHaveBeenCalled())
    expect(api.createStorage.mock.calls[0][0].dedup_enabled).toBe(false)
    expect(onsaved.mock.calls[0][1]).toEqual({ dedupNotice: 'No deduplicated backups found on this storage.' })
    expect(screen.getByTestId('storage-test-result').textContent).toContain('No deduplicated backups found on this storage.')
  })

  it('blocks the save when the check fails, and retries', async () => {
    api.detectStorageDedup.mockRejectedValueOnce(new Error('open _vault: permission denied'))
    await connect()
    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toContain("Couldn't check this storage for deduplicated backups: open _vault: permission denied")
    expect(api.createStorage).not.toHaveBeenCalled()

    api.detectStorageDedup.mockResolvedValueOnce({ dedup_repository: true })
    await fireEvent.click(screen.getByRole('button', { name: 'Try again' }))
    await vi.waitFor(() => expect(api.createStorage).toHaveBeenCalled())
    expect(api.detectStorageDedup).toHaveBeenCalledTimes(2)
    expect(api.createStorage.mock.calls[0][0].dedup_enabled).toBe(true)
    expect(screen.queryByRole('alert')).toBeNull()
  })

  it('saves the type the operator chooses after a failed check', async () => {
    api.detectStorageDedup.mockRejectedValueOnce(new Error('timeout'))
    const onsaved = await connect()
    await screen.findByRole('alert')
    await fireEvent.click(screen.getByRole('radio', { name: 'Deduplicated backups' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Connect' }))
    await vi.waitFor(() => expect(api.createStorage).toHaveBeenCalled())
    expect(api.detectStorageDedup).toHaveBeenCalledTimes(1)
    expect(api.createStorage.mock.calls[0][0].dedup_enabled).toBe(true)
    // A chosen type was not found by a check, so there is no line to show.
    expect(onsaved.mock.calls[0][1]).toEqual({ dedupNotice: '' })
  })

  it('will not save a changed connection whose storage type no longer matches', async () => {
    api.detectStorageDedup.mockResolvedValueOnce({ dedup_repository: true })
    const initial = { id: 4, name: 'nas', type: 'local', config: JSON.stringify({ path: '/mnt/remotes/nas' }), dedup_enabled: false }
    await connect({ initial })
    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toContain('This storage holds deduplicated backups, but this connection was saved for classic backups.')
    expect(api.detectStorageDedup.mock.calls[0][0].id).toBe(4)
    expect(api.updateStorage).not.toHaveBeenCalled()
  })

  it('saves the type it checked even if the type changes during the check', async () => {
    let answer
    api.detectStorageDedup.mockImplementationOnce(() => new Promise((resolve) => { answer = resolve }))
    await connect()
    await vi.waitFor(() => expect(api.detectStorageDedup).toHaveBeenCalled())
    const sftp = screen.getByRole('button', { name: /SFTP/ })
    expect(sftp.disabled).toBe(true)
    await fireEvent.click(sftp)
    answer({ dedup_repository: false })
    await vi.waitFor(() => expect(api.createStorage).toHaveBeenCalled())
    const payload = api.createStorage.mock.calls[0][0]
    expect(payload.type).toBe('local')
    expect(JSON.parse(payload.config).path).toBe('/mnt/remotes/old/vault')
  })

  it('stays busy until the caller has finished with the saved connection', async () => {
    let finish
    const onsaved = vi.fn(() => new Promise((resolve) => { finish = resolve }))
    await connect({ onsaved })
    await vi.waitFor(() => expect(onsaved).toHaveBeenCalled())
    const busy = screen.getByRole('button', { name: 'Saving...' })
    expect(busy.disabled).toBe(true)
    await fireEvent.click(busy)
    expect(api.createStorage).toHaveBeenCalledTimes(1)
    finish()
    await vi.waitFor(() => expect(screen.getByRole('button', { name: 'Connect' }).disabled).toBe(false))
  })

  it('is not part of the normal Add Storage form', async () => {
    render(StorageForm, { props: { initial: null } })
    await fireEvent.input(screen.getByLabelText(/^Name/), { target: { value: 'usb' } })
    await fireEvent.input(screen.getByRole('textbox', { name: 'Path' }), { target: { value: '/mnt/disks/usb/vault' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Add Storage' }))
    await vi.waitFor(() => expect(api.createStorage).toHaveBeenCalled())
    expect(api.detectStorageDedup).not.toHaveBeenCalled()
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
