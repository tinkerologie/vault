import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'

vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: () => () => {} }))

vi.mock('../lib/api.js', () => ({
  api: {
    getRestorePoints: vi.fn(),
    getRestorePointContents: vi.fn(),
    preflightRestore: vi.fn(),
    restoreWriteTargets: vi.fn(),
    getRunnerStatus: vi.fn(),
    getRun: vi.fn(),
    getRunLogs: vi.fn(),
    getJobHistory: vi.fn(),
    listStorage: vi.fn(async () => []),
    listJobDrills: vi.fn(async () => []),
  },
  isReplicaMode: () => false,
}))

import { api } from '../lib/api.js'
import RestoreWizard from './RestoreWizard.svelte'

// Clearing the restore location is off by default for every item type (#925).
// Clicking a file in the picker deselects it: every file starts selected.
const ITEMS = {
  container: { item_name: 'plex', item_type: 'container', item_id: 'plex', settings: '{}' },
  vm: { item_name: 'home-assistant', item_type: 'vm', item_id: 'home-assistant', settings: '{}' },
  folder: { item_name: 'Documents', item_type: 'folder', item_id: 3, settings: '{"path":"/mnt/user/documents"}' },
  flash: { item_name: 'Flash Drive', item_type: 'folder', item_id: 4, settings: '{"path":"/boot","preset":"flash"}' },
}

function jobFor(item) {
  return { id: 1, name: 'Test Job', encryption: 'none', items: [item], historical_items: [] }
}

function pointFor(item, extra = {}) {
  return {
    id: 7,
    job_id: 1,
    backup_type: 'full',
    created_at: '2026-12-13T02:00:00Z',
    size_bytes: 1024,
    metadata: JSON.stringify({
      item_types: { [item.item_name]: item.item_type },
      item_sizes: { [item.item_name]: 1024 },
      ...extra,
    }),
  }
}

const clearing = () => screen.getByRole('checkbox', { name: /Clear the restore location first/ })
const startButton = () => screen.getAllByRole('button', { name: /Start Restore/ })[0]

async function openStep3(item, props = {}, extra = {}) {
  api.getRestorePoints.mockResolvedValue([pointFor(item, extra)])
  render(RestoreWizard, { jobs: [jobFor(item)], initialJobId: 1, ...props })
  await fireEvent.click(await screen.findByRole('button', { name: /^Next/ }))
  const points = await screen.findAllByRole('button', { pressed: false })
  await fireEvent.click(points.find((b) => b.getAttribute('aria-describedby')?.includes('-rp-7')))
  await screen.findByText('Restore Summary')
}

async function runChecks() {
  await fireEvent.click(screen.getByRole('button', { name: /Run checks|Re-check/ }))
  await waitFor(() => expect(api.preflightRestore).toHaveBeenCalled())
  await waitFor(() => expect(startButton().disabled).toBe(false))
}

describe('RestoreWizard clearing the destination (#925)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.getRestorePointContents.mockResolvedValue({
      version: 1,
      archive: 'data.tar',
      files: [
        { path: 'a.txt', size: 10, mode: '0644', is_dir: false },
        { path: 'b.txt', size: 10, mode: '0644', is_dir: false },
      ],
    })
    api.preflightRestore.mockResolvedValue({ ok: true, checks: [] })
    api.restoreWriteTargets.mockResolvedValue({ items: [] })
    api.getRunnerStatus.mockResolvedValue({})
  })

  it.each([
    ['container', ITEMS.container, {}],
    ['VM', ITEMS.vm, {}],
    ['folder', ITEMS.folder, {}],
    ['Flash Drive', ITEMS.flash, { flash_items: { 'Flash Drive': { flash_scope: 'config', include_logs: false } } }],
  ])('is unticked by default for a %s restore and says what stays behind', async (_label, item, extra) => {
    await openStep3(item, {}, extra)
    expect(clearing().checked).toBe(false)
    expect(clearing().disabled).toBe(false)
    expect(clearing().closest('label').textContent).toMatch(/Anything not in the backup stays, such as files the app created after the backup/)
    expect(screen.queryByText(/will be deleted/)).toBeNull()
    expect(screen.getByTestId('restore-warning').textContent).toMatch(/Files that are not in the backup are kept/)
  })

  it('sends clean_destination false with one click when left unticked', async () => {
    const onrestore = vi.fn(async () => ({ ok: true }))
    await openStep3(ITEMS.folder, { onrestore })
    await runChecks()
    await fireEvent.click(startButton())
    await waitFor(() => expect(onrestore).toHaveBeenCalledTimes(1))
    expect(screen.queryByRole('dialog')).toBeNull()
    const [jobId, payload] = onrestore.mock.calls[0]
    expect(jobId).toBe(1)
    expect(payload).toMatchObject({ restore_point_id: 7, items: ['Documents'], clean_destination: false })
  })

  it('ticked, asks for typed RESTORE and sends clean_destination true', async () => {
    const onrestore = vi.fn(async () => ({ ok: true }))
    await openStep3(ITEMS.folder, { onrestore })
    await fireEvent.click(clearing())
    expect(clearing().checked).toBe(true)
    expect(screen.getAllByText(/will be deleted/).length).toBeGreaterThan(0)
    await runChecks()
    await fireEvent.click(startButton())
    const dialog = await screen.findByRole('dialog', { name: 'Restore and Delete Extra Files' })
    expect(dialog.textContent).toContain('/mnt/user/documents (Folder), Test Job')
    expect(onrestore).not.toHaveBeenCalled()
    await fireEvent.input(within(dialog).getByRole('textbox'), { target: { value: 'RESTORE' } })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Start Restore' }))
    await waitFor(() => expect(onrestore).toHaveBeenCalledTimes(1))
    expect(onrestore.mock.calls[0][1]).toMatchObject({ clean_destination: true })
  })

  it('a partial restore keeps clearing disabled and off, even after ticking it', async () => {
    const onrestore = vi.fn(async () => ({ ok: true }))
    await openStep3(ITEMS.folder, { onrestore })
    await fireEvent.click(clearing())
    await fireEvent.click([...document.querySelectorAll('summary')].find((el) => el.textContent.includes('/mnt/user/documents')))
    await fireEvent.click(await screen.findByRole('treeitem', { name: /a\.txt/ }))
    await screen.findByText('1 of 2 files selected')
    expect(clearing().disabled).toBe(true)
    expect(clearing().closest('label').textContent).toMatch(/Not available for a partial restore/)
    expect(screen.queryByText(/will be deleted/)).toBeNull()
    await runChecks()
    await fireEvent.click(startButton())
    await waitFor(() => expect(onrestore).toHaveBeenCalledTimes(1))
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(onrestore.mock.calls[0][1]).toMatchObject({ clean_destination: false, file_paths: { Documents: ['b.txt'] } })
  })
})
