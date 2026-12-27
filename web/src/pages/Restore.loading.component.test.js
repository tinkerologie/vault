// The Restore page says when the jobs did not load, shows a restore that was
// already running, and its Copy buttons say when they cannot copy (#1041).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte'

const ws = vi.hoisted(() => ({ handlers: new Set() }))
const api = vi.hoisted(() => ({
  listJobsForRestore: vi.fn(),
  getRunnerStatus: vi.fn(async () => ({ active: false })),
  listMounts: vi.fn(async () => []),
  listRestoreRequests: vi.fn(async () => ({ requests: [] })),
}))
vi.mock('../lib/api.js', async (importOriginal) => ({
  ...(await importOriginal()),
  api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }),
}))
vi.mock('../lib/ws.svelte.js', () => ({
  onWsMessage: (fn) => { ws.handlers.add(fn); return () => ws.handlers.delete(fn) },
}))
vi.mock('../lib/clipboard.js', () => ({ copyText: vi.fn(async () => true) }))

import { copyText } from '../lib/clipboard.js'
import Restore from './Restore.svelte'

const JOB = { id: 3, name: 'Nightly', items: [{ item_type: 'folder', item_name: 'docs' }], historical_items: [] }

describe('Restore page', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    ws.handlers.clear()
    api.getRunnerStatus.mockResolvedValue({ active: false })
    api.listMounts.mockResolvedValue([])
    copyText.mockResolvedValue(true)
  })

  it('does not call a failed load "No backup jobs", and Retry loads them', async () => {
    api.listJobsForRestore.mockRejectedValueOnce(new Error('boom')).mockResolvedValue([])
    render(Restore)
    expect(await screen.findByText('Could not load the jobs')).toBeTruthy()
    expect(screen.queryByText('No backup jobs')).toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    expect(await screen.findByText('No backup jobs')).toBeTruthy()
    expect(screen.queryByText('Could not load the jobs')).toBeNull()
  })

  it('keeps the wizard when a later reload fails, and says the list can be old', async () => {
    api.listJobsForRestore.mockResolvedValueOnce([JOB]).mockRejectedValue(new Error('boom'))
    render(Restore)
    await screen.findByRole('heading', { name: /Step 1 of 3/ })
    for (const fn of ws.handlers) fn({ type: 'import_completed' })
    expect(await screen.findByText(/This list can be out of date/)).toBeTruthy()
    expect(screen.getByRole('heading', { name: /Step 1 of 3/ })).toBeTruthy()
  })

  it('shows a restore that was already running when the page opened', async () => {
    api.listJobsForRestore.mockResolvedValue([JOB])
    api.getRunnerStatus.mockResolvedValue({ active: true, run_type: 'restore', job_id: 3, run_id: 8, job_name: 'Nightly', items_total: 2, items_done: 1, started_at: new Date().toISOString() })
    render(Restore)
    await screen.findByRole('heading', { name: /Step 1 of 3/ })
    expect(await screen.findByText('Restore in progress')).toBeTruthy()
    expect(screen.getByText('1/2 items')).toBeTruthy()
  })

  it('copies a mount path, or says to copy it by hand', async () => {
    api.listJobsForRestore.mockResolvedValue([])
    api.listMounts.mockResolvedValue([{ id: 4, status: 'active', job_id: 3, job_name: 'Nightly', restore_point_id: 9, mount_path: '/mnt/addons/vault-fuse/mount-4' }])
    render(Restore)
    const copy = await screen.findByRole('button', { name: 'Copy' })
    copyText.mockResolvedValueOnce(false)
    await fireEvent.click(copy)
    expect((await screen.findByRole('alert')).textContent).toBe('Select the path and copy it.')
    await fireEvent.click(copy)
    await waitFor(() => expect(screen.queryByRole('alert')).toBeNull())
    expect(copyText).toHaveBeenLastCalledWith('/mnt/addons/vault-fuse/mount-4')
    expect(await screen.findByText('Copied')).toBeTruthy()
  })

  it('says what an active mount does not show, as a warning', async () => {
    const mount = { status: 'active', job_id: 3, job_name: 'Nightly', restore_point_id: 9 }
    api.listJobsForRestore.mockResolvedValue([])
    api.listMounts.mockResolvedValue([
      { ...mount, id: 4, mount_path: '/mnt/a', error: 'They are not shown: "vm".' },
      { ...mount, id: 5, mount_path: '/mnt/b' },
    ])
    render(Restore)
    const notes = await screen.findAllByTestId('mount-warning')
    expect(notes.map((n) => n.textContent.trim())).toEqual(['They are not shown: "vm".'])
    expect(notes[0].className).toContain('text-warning')
    expect(screen.getAllByText('active')).toHaveLength(2)
  })
})
