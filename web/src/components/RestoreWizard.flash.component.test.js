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
    downloadFlashZip: vi.fn(),
    downloadFlashFile: vi.fn(),
  },
  isReplicaMode: () => false,
}))

import { api } from '../lib/api.js'
import RestoreWizard from './RestoreWizard.svelte'

const flashJob = {
  id: 1,
  name: 'Flash Job',
  encryption: 'none',
  items: [{ item_name: 'Flash Drive', item_type: 'folder', item_id: 3, settings: '{"path":"/boot","preset":"flash"}' }],
  historical_items: [],
}

const point = {
  id: 5,
  job_id: 1,
  backup_type: 'full',
  created_at: '2026-12-13T09:05:00Z',
  size_bytes: 1024,
  metadata: JSON.stringify({
    item_types: { 'Flash Drive': 'folder' },
    item_sizes: { 'Flash Drive': 1024 },
    flash_items: { 'Flash Drive': { flash_scope: 'config', include_logs: false } },
  }),
}

describe('RestoreWizard with a Flash Drive Backup', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.getRestorePoints.mockResolvedValue([point])
    api.getRestorePointContents.mockResolvedValue({ version: 1, archive: 'data.tar', files: [{ path: 'disk.cfg', size: 20, mode: '0644', is_dir: false }, { path: 'ident.cfg', size: 10, mode: '0644', is_dir: false }] })
    api.preflightRestore.mockResolvedValue({ ok: true, checks: [] })
    api.restoreWriteTargets.mockResolvedValue({ items: [] })
    api.getRunnerStatus.mockResolvedValue({})
  })

  async function openOptions(props = {}) {
    render(RestoreWizard, { jobs: [flashJob], initialJobId: 1, ...props })
    await fireEvent.click(await screen.findByRole('button', { name: /^Next/ }))
    const points = await screen.findAllByRole('button', { pressed: false })
    await fireEvent.click(points.find((b) => b.getAttribute('aria-describedby')?.includes('-rp-5')))
    await screen.findByText('This is a Flash Drive Backup')
  }

  it('offers the safe paths and the checklist, and never the original location', async () => {
    await openOptions()
    expect(screen.getByRole('button', { name: 'Download Config ZIP' })).toBeTruthy()
    expect(screen.getByRole('heading', { name: 'Guided Flash Restore Checklist' })).toBeTruthy()
    const original = screen.getByRole('radio', { name: 'Restore to original location' })
    expect(original.disabled).toBe(true)
    expect(screen.getByText(/cannot be restored to its original location, the running boot drive/)).toBeTruthy()
  })

  it('downloads the ZIP with the safeguard and honours the switch', async () => {
    URL.createObjectURL = vi.fn(() => 'blob:x')
    URL.revokeObjectURL = vi.fn()
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
    api.downloadFlashZip.mockResolvedValue({ blob: new Blob(['z']), filename: 'tower-flash-config.zip' })
    await openOptions()
    await fireEvent.click(screen.getByRole('switch', { name: 'Set startArray to no in config/disk.cfg' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Download Config ZIP' }))
    await waitFor(() => expect(api.downloadFlashZip).toHaveBeenCalledWith(5, { item: 'Flash Drive', disable_autostart: false }))
    vi.restoreAllMocks()
  })

  it('extracts to a custom path only, sending the startArray choice', async () => {
    const onrestore = vi.fn(async () => ({ ok: true }))
    await openOptions({ onrestore })
    const start = () => screen.getAllByRole('button', { name: /Start Restore/ })[0]
    // No destination yet: the restore cannot start.
    await waitFor(() => expect(start().disabled).toBe(true))
    await fireEvent.click(screen.getByRole('radio', { name: 'Custom destination' }))
    const input = screen.getByRole('textbox', { name: 'Custom restore destination' })
    await fireEvent.input(input, { target: { value: '/mnt/user/flash-restore' } })
    await fireEvent.click(screen.getByRole('button', { name: /Run checks|Re-check/ }))
    await waitFor(() => expect(api.preflightRestore).toHaveBeenCalledWith(1, 5, expect.objectContaining({ destination: '/mnt/user/flash-restore' })))
    await waitFor(() => expect(start().disabled).toBe(false))
    await fireEvent.click(start())
    // Clearing is on by default, so the restore asks for typed confirmation.
    const dialog = await screen.findByRole('dialog', { name: 'Restore and Delete Extra Files' })
    await fireEvent.input(within(dialog).getByRole('textbox'), { target: { value: 'RESTORE' } })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Start Restore' }))
    await waitFor(() => expect(onrestore).toHaveBeenCalled())
    const [jobId, payload] = onrestore.mock.calls[0]
    expect(jobId).toBe(1)
    expect(payload).toMatchObject({ restore_point_id: 5, destination: '/mnt/user/flash-restore', disable_autostart: true })
  })
})
