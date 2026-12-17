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
    listStorage: vi.fn(),
    listJobDrills: vi.fn(async () => []),
  },
  isReplicaMode: () => false,
}))

import { api } from '../lib/api.js'
import RestoreWizard from './RestoreWizard.svelte'

const digestRef = 'docker.io/library/nginx@sha256:' + 'a'.repeat(64)

const containerJob = {
  id: 1,
  name: 'Classic Docker',
  encryption: 'none',
  storage_dest_id: 10,
  items: [{ item_name: 'nginx', item_type: 'container', item_id: 'nginx', settings: '{}' }],
  historical_items: [],
}

const digestPoint = {
  id: 41,
  job_id: 1,
  backup_type: 'full',
  created_at: '2026-12-14T02:00:00Z',
  size_bytes: 8_388_608,
  metadata: JSON.stringify({
    item_types: { nginx: 'container' },
    item_sizes: { nginx: 8_388_608 },
    item_image_formats: { nginx: 'digest' },
    item_image_digests: { nginx: digestRef },
  }),
}

const archivePoint = {
  id: 40,
  job_id: 1,
  backup_type: 'full',
  created_at: '2026-12-13T02:00:00Z',
  size_bytes: 82_000_000,
  metadata: JSON.stringify({
    item_types: { nginx: 'container' },
    item_sizes: { nginx: 82_000_000 },
    item_image_formats: { nginx: 'archive' },
  }),
}

describe('RestoreWizard with Digest-Only Container Backups (#665 / #878)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.listStorage.mockResolvedValue([{ id: 10, name: 'Classic WebDAV', type: 'webdav', dedup_enabled: false }])
    api.getRestorePoints.mockResolvedValue([digestPoint, archivePoint])
    api.getRestorePointContents.mockResolvedValue({ version: 1, archive: 'vol.tar', files: [] })
    api.preflightRestore.mockResolvedValue({ ok: true, checks: [] })
    api.restoreWriteTargets.mockResolvedValue({ items: [] })
    api.getRunnerStatus.mockResolvedValue({})
  })

  async function openStep3ForPoint(pointId, props = {}) {
    render(RestoreWizard, { jobs: [containerJob], initialJobId: 1, ...props })
    await fireEvent.click(await screen.findByRole('button', { name: /^Next/ }))
    const points = await screen.findAllByRole('button', { pressed: false })
    const btn = points.find((b) => b.getAttribute('aria-describedby')?.includes(`-rp-${pointId}`))
    expect(btn).toBeTruthy()
    await fireEvent.click(btn)
    await screen.findByText('Restore Summary')
  }

  it('shows the Digest-only badge, recorded digest, updated unpinned-image copy, and sends allow_unpinned_image only when approved', async () => {
    const onrestore = vi.fn(async () => ({ ok: true }))
    await openStep3ForPoint(41, { onrestore })

    const infoPanel = screen.getByTestId('wizard-digest-only-info')
    expect(infoPanel.textContent).toMatch(/Digest-only container backup/i)
    expect(within(infoPanel).getByText(digestRef)).toBeTruthy()
    expect(document.querySelectorAll('[data-digest-only-badge]').length).toBeGreaterThanOrEqual(1)

    const unpinnedCheckbox = screen.getByRole('checkbox', { name: /Use the image's current tag/i })
    expect(unpinnedCheckbox.checked).toBe(false)
    expect(unpinnedCheckbox.closest('label')?.textContent).toMatch(/deduplicated or digest-only backup/i)

    // Enable explicit unpinned-image approval, run preflight, and submit restore.
    await fireEvent.click(unpinnedCheckbox)
    expect(unpinnedCheckbox.checked).toBe(true)

    await fireEvent.click(screen.getByRole('button', { name: /Run checks/i }))
    await waitFor(() => expect(api.preflightRestore).toHaveBeenCalledWith(1, 41, expect.anything()))

    const startBtn = screen.getAllByRole('button', { name: /Start Restore/ })[0]
    await waitFor(() => expect(startBtn.disabled).toBe(false))
    await fireEvent.click(startBtn)

    const dialog = await screen.findByRole('dialog', { name: 'Restore and Delete Extra Files' })
    await fireEvent.input(within(dialog).getByRole('textbox'), { target: { value: 'RESTORE' } })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Start Restore' }))

    await waitFor(() => expect(onrestore).toHaveBeenCalledTimes(1))
    const [jobId, payload] = onrestore.mock.calls[0]
    expect(jobId).toBe(1)
    expect(payload).toMatchObject({
      restore_point_id: 41,
      items: ['nginx'],
      allow_unpinned_image: true,
    })
  })

  it('omits allow_unpinned_image when the approval checkbox is left unchecked', async () => {
    const onrestore = vi.fn(async () => ({ ok: true }))
    await openStep3ForPoint(41, { onrestore })

    await fireEvent.click(screen.getByRole('button', { name: /Run checks/i }))
    await waitFor(() => expect(api.preflightRestore).toHaveBeenCalledWith(1, 41, expect.anything()))

    const startBtn = screen.getAllByRole('button', { name: /Start Restore/ })[0]
    await waitFor(() => expect(startBtn.disabled).toBe(false))
    await fireEvent.click(startBtn)

    const dialog = await screen.findByRole('dialog', { name: 'Restore and Delete Extra Files' })
    await fireEvent.input(within(dialog).getByRole('textbox'), { target: { value: 'RESTORE' } })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Start Restore' }))

    await waitFor(() => expect(onrestore).toHaveBeenCalledTimes(1))
    const [, payload] = onrestore.mock.calls[0]
    expect(payload.restore_point_id).toBe(41)
    expect('allow_unpinned_image' in payload).toBe(false)
  })

  it('omits the Digest-only badge and digest notice panel on legacy archive container points', async () => {
    await openStep3ForPoint(40)
    expect(screen.queryByTestId('wizard-digest-only-info')).toBeNull()
    expect(document.querySelectorAll('[data-digest-only-badge]')).toHaveLength(0)
    expect(screen.queryByText(digestRef)).toBeNull()
  })
})
