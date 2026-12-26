// Replication's edit modal now holds a masked API key: the server never sends
// the real one, and it resolves a blank or masked key on save.
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'

const api = vi.hoisted(() => ({
  listReplicationSources: vi.fn(),
  listStorage: vi.fn(async () => []),
  listReplicatedJobs: vi.fn(async () => []),
  updateReplicationSource: vi.fn(async () => ({})),
  createReplicationSource: vi.fn(async () => ({})),
  testReplicationSource: vi.fn(async () => ({ status: 'ok' })),
  testReplicationURL: vi.fn(async () => ({ status: 'ok' })),
}))
vi.mock('../lib/api.js', () => ({ api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }), isReplicaMode: () => false }))
const ws = vi.hoisted(() => ({ handlers: new Set() }))
vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: (fn) => { ws.handlers.add(fn); return () => ws.handlers.delete(fn) } }))

import Replication from './Replication.svelte'
import { getRoute, navigate } from '../lib/router.svelte.js'

const source = (over = {}) => ({
  id: 7, name: 'peer', type: 'remote_vault', url: 'http://peer.lan:24085',
  config: '{"api_key":"••••••••"}', storage_dest_id: 1, schedule: '0 3 * * *', enabled: true,
  ...over,
})

async function openEdit(src) {
  api.listReplicationSources.mockResolvedValue([src])
  render(Replication)
  await fireEvent.click(await screen.findByRole('button', { name: /edit/i }))
}

describe('Replication edit form with a masked key', () => {
  beforeEach(() => vi.clearAllMocks())

  it('shows a blank key field, not the mask', async () => {
    await openEdit(source())
    expect(screen.getByLabelText(/API Key/i).value).toBe('')
  })

  it('tests the stored key through the source endpoint while the URL is unchanged', async () => {
    await openEdit(source())
    await fireEvent.click(screen.getByRole('button', { name: /test connection/i }))
    await vi.waitFor(() => expect(api.testReplicationSource).toHaveBeenCalledWith(7))
    expect(api.testReplicationURL).not.toHaveBeenCalled()
  })

  it('asks for the key before testing a changed URL', async () => {
    await openEdit(source())
    await fireEvent.input(screen.getByLabelText(/Remote Vault URL/i), { target: { value: 'http://other.lan:24085' } })
    await fireEvent.click(screen.getByRole('button', { name: /test connection/i }))
    await screen.findByText(/Enter an API key/i)
    expect(api.testReplicationSource).not.toHaveBeenCalled()
    expect(api.testReplicationURL).not.toHaveBeenCalled()
  })

  it('tests a typed key against the typed URL', async () => {
    await openEdit(source())
    await fireEvent.input(screen.getByLabelText(/API Key/i), { target: { value: 'new-key' } })
    await fireEvent.click(screen.getByRole('button', { name: /test connection/i }))
    await vi.waitFor(() => expect(api.testReplicationURL).toHaveBeenCalledWith('http://peer.lan:24085', 'new-key'))
  })

  it('warns about plain HTTP and locked keys', async () => {
    await openEdit(source({ credentials_locked: true }))
    expect(screen.getByText(/Plain HTTP/)).toBeTruthy()
    expect(screen.getByText(/can't open the stored key/)).toBeTruthy()
  })
})

describe('Replication storage destination and jobs (#1040)', () => {
  const DESTS = [
    { id: 1, name: 'Imported', read_only: true, migration_source: 'appdata.backup' },
    { id: 2, name: 'Array' },
    { id: 3, name: 'NAS' },
  ]
  beforeEach(() => {
    vi.clearAllMocks()
    api.listStorage.mockResolvedValue(DESTS)
    api.listReplicatedJobs.mockResolvedValue([])
  })

  it('says where synced backups are stored', async () => {
    api.listReplicationSources.mockResolvedValue([source({ storage_dest_id: 3 }), source({ id: 8, name: 'new', storage_dest_id: 0 })])
    render(Replication)
    expect(await screen.findByText('NAS')).toBeTruthy()
    expect(screen.getByText('Chosen at the first sync')).toBeTruthy()
  })

  it('offers the writable Destinations and saves the choice', async () => {
    api.listReplicationSources.mockResolvedValue([])
    render(Replication)
    await fireEvent.click(await screen.findByRole('button', { name: 'Add Target' }))
    const select = await screen.findByLabelText('Storage Destination')
    await vi.waitFor(() => expect(select.value).toBe('2'))
    expect([...select.options].map((o) => o.textContent)).toEqual(['Array', 'NAS'])
    await fireEvent.change(select, { target: { value: '3' } })
    await fireEvent.submit(select.closest('form'))
    await vi.waitFor(() => expect(api.createReplicationSource).toHaveBeenCalledWith(expect.objectContaining({ storage_dest_id: 3 })))
  })

  it('says that the files stay when a target is deleted', async () => {
    api.listReplicationSources.mockResolvedValue([source()])
    render(Replication)
    await fireEvent.click(await screen.findByRole('button', { name: 'Delete: peer' }))
    expect(await screen.findByText(/The backup files stay on the Storage Destination/)).toBeTruthy()
  })

  it('refreshes an open Jobs view when a sync ends, and says when it cannot load', async () => {
    api.listReplicationSources.mockResolvedValue([source()])
    api.listReplicatedJobs.mockRejectedValueOnce(new Error('boom'))
    render(Replication)
    await fireEvent.click(await screen.findByRole('button', { name: 'Jobs: peer' }))
    expect(await screen.findByText("Couldn't load the replicated jobs")).toBeTruthy()
    expect(screen.queryByText(/No jobs replicated yet/)).toBeNull()
    api.listReplicatedJobs.mockResolvedValue([{ name: '[peer] nightly', backup_type: 'folder' }])
    for (const fn of ws.handlers) fn({ type: 'replication_sync_completed', source_id: 7 })
    expect(await screen.findByText('[peer] nightly')).toBeTruthy()
  })
})

describe('Leaving the Replication form (#1062)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.listStorage.mockResolvedValue([{ id: 2, name: 'Array' }])
  })
  const cancel = () => fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))

  it('asks before it drops an edit, and keeps it on request', async () => {
    await openEdit(source())
    await fireEvent.input(screen.getByLabelText('Name'), { target: { value: 'renamed' } })
    await cancel()
    expect(await screen.findByText('Discard changes?')).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: 'Keep editing' }))
    expect(screen.getByLabelText('Name').value).toBe('renamed')
    await cancel()
    await fireEvent.click(await screen.findByRole('button', { name: 'Discard' }))
    await vi.waitFor(() => expect(screen.queryByLabelText('Name')).toBeNull())
    expect(api.updateReplicationSource).not.toHaveBeenCalled()
  })

  it('asks before another page opens', async () => {
    await navigate('/replication')
    await openEdit(source())
    await fireEvent.input(screen.getByLabelText('Name'), { target: { value: 'renamed' } })
    const staying = navigate('/jobs')
    await screen.findByText('Discard changes?')
    await fireEvent.click(screen.getByRole('button', { name: 'Keep editing' }))
    await staying
    expect(getRoute()).toBe('/replication')
    expect(screen.getByLabelText('Name').value).toBe('renamed')
    const leaving = navigate('/jobs')
    await fireEvent.click(await screen.findByRole('button', { name: 'Discard' }))
    await leaving
    expect(getRoute()).toBe('/jobs')
  })

  it('closes an untouched form without asking', async () => {
    await openEdit(source())
    await cancel()
    await vi.waitFor(() => expect(screen.queryByLabelText('Name')).toBeNull())
    expect(screen.queryByText('Discard changes?')).toBeNull()
  })

  it('does not count the Destination it chose itself as an edit', async () => {
    let answer
    api.listStorage.mockReturnValue(new Promise((resolve) => { answer = resolve }))
    api.listReplicationSources.mockResolvedValue([])
    render(Replication)
    await fireEvent.click(await screen.findByRole('button', { name: 'Add Target' }))
    answer([{ id: 2, name: 'Array' }])
    await vi.waitFor(() => expect(screen.getByLabelText('Storage Destination').value).toBe('2'))
    await cancel()
    await vi.waitFor(() => expect(screen.queryByLabelText('Name')).toBeNull())
    expect(screen.queryByText('Discard changes?')).toBeNull()
  })
})
