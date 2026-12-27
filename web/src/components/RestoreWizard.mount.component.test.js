import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'

vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: () => () => {} }))

vi.mock('../lib/api.js', () => ({
  api: {
    getRestorePoints: vi.fn(),
    getRestorePointContents: vi.fn(),
    preflightRestore: vi.fn(),
    restoreWriteTargets: vi.fn(async () => ({ items: [] })),
    mountRestorePoint: vi.fn(),
    getRunnerStatus: vi.fn(async () => ({})),
    getJobHistory: vi.fn(),
    listStorage: vi.fn(async () => []),
    listJobDrills: vi.fn(async () => []),
  },
  isReplicaMode: () => false,
}))

import { api } from '../lib/api.js'
import RestoreWizard from './RestoreWizard.svelte'

const DOCS = { item_name: 'docs', item_type: 'folder', item_id: 3, settings: '{"path":"/mnt/user/docs"}' }
const POINT = {
  id: 7, job_id: 1, backup_type: 'full', created_at: '2026-12-13T02:00:00Z', size_bytes: 1024,
  metadata: JSON.stringify({ item_types: { docs: 'folder' }, item_sizes: { docs: 1024 }, item_manifests: { docs: 'ab'.repeat(32) } }),
}

async function mount() {
  render(RestoreWizard, { jobs: [{ id: 1, name: 'Test Job', encryption: 'none', items: [DOCS], historical_items: [] }], initialJobId: 1 })
  await fireEvent.click(await screen.findByRole('button', { name: /^Next/ }))
  const points = await screen.findAllByRole('button', { pressed: false })
  await fireEvent.click(points.find((b) => b.getAttribute('aria-describedby')?.includes('-rp-7')))
  await fireEvent.click(await screen.findByRole('button', { name: 'Mount as Filesystem' }))
}

// The daemon says in the session's error what an active mount does not show (#1071).
describe('RestoreWizard mount', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.getRestorePoints.mockResolvedValue([POINT])
  })

  it('warns about the items that the mount does not show', async () => {
    api.mountRestorePoint.mockResolvedValue({ id: 2, status: 'active', mount_path: '/mnt/m/2', error: 'They are not shown: "vm".' })
    await mount()
    expect(await screen.findByText('Backup mounted read-only')).toBeTruthy()
    const note = screen.getByTestId('mount-warning')
    expect(note.textContent.trim()).toBe('They are not shown: "vm".')
    expect(note.className).toContain('text-warning')
  })

  it('has no warning for a complete mount', async () => {
    api.mountRestorePoint.mockResolvedValue({ id: 2, status: 'active', mount_path: '/mnt/m/2' })
    await mount()
    expect(await screen.findByText('Backup mounted read-only')).toBeTruthy()
    expect(screen.queryByTestId('mount-warning')).toBeNull()
  })
})
