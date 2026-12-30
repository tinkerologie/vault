import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'

vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: () => () => {} }))

vi.mock('../lib/api.js', () => ({
  api: {
    getRestorePoints: vi.fn(),
    deleteRestorePoint: vi.fn(),
    getRunnerStatus: vi.fn(),
    listStorage: vi.fn(),
    listJobDrills: vi.fn(async () => []),
  },
  isReplicaMode: () => false,
}))

import { api } from '../lib/api.js'
import RestoreWizard from './RestoreWizard.svelte'

const job = (id, name, item) => ({
  id,
  name,
  encryption: 'none',
  storage_dest_id: 10,
  items: [{ item_name: item, item_type: 'container', item_id: item, settings: '{}' }],
  historical_items: [],
})

const point = (id, jobId, item, created_at) => ({
  id,
  job_id: jobId,
  backup_type: 'full',
  created_at,
  size_bytes: 1024,
  metadata: JSON.stringify({ item_types: { [item]: 'container' }, item_sizes: { [item]: 1024 } }),
})

describe('RestoreWizard step 2 leaves Restore Point deletion to the Job (#936)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.listStorage.mockResolvedValue([{ id: 10, name: 'Array', type: 'local' }])
    api.getRunnerStatus.mockResolvedValue({})
    api.getRestorePoints.mockImplementation(async (jobId) => jobId === 1
      ? [point(11, 1, 'plex', '2026-12-14T02:00:00Z'), point(10, 1, 'plex', '2026-12-13T02:00:00Z')]
      : [point(21, 2, 'nginx', '2026-12-14T03:00:00Z')])
  })

  it('renders no Delete control on any Restore Point', async () => {
    render(RestoreWizard, { jobs: [job(1, 'Docker & Appdata', 'plex')], initialJobId: 1 })
    await fireEvent.click(await screen.findByRole('button', { name: /^Next/ }))
    expect(await screen.findAllByRole('button', { name: /^Restore point / })).toHaveLength(2)
    expect(screen.queryAllByRole('button', { name: /^(Delete|Deleting) restore point/i })).toHaveLength(0)
    expect(api.deleteRestorePoint).not.toHaveBeenCalled()
  })

  it("links to the Restore Points list of each Job being restored", async () => {
    render(RestoreWizard, { jobs: [job(1, 'Docker & Appdata', 'plex'), job(2, 'Web Apps', 'nginx')] })
    await fireEvent.click(await screen.findByRole('button', { name: /plex/i }))
    await fireEvent.click(await screen.findByRole('button', { name: /nginx/i }))
    await fireEvent.click(screen.getByRole('button', { name: /^Next/ }))
    await screen.findAllByRole('button', { name: /^Restore point / })
    expect(screen.getByRole('link', { name: 'Manage Restore Points for Docker & Appdata' }).getAttribute('href'))
      .toBe('#/jobs?restore-points=1')
    expect(screen.getByRole('link', { name: 'Manage Restore Points for Web Apps' }).getAttribute('href'))
      .toBe('#/jobs?restore-points=2')
  })

  it('recommends the newest backup that exists, and warns about one that was not found (#1128)', async () => {
    api.getRestorePoints.mockResolvedValue([
      { ...point(11, 1, 'plex', '2026-12-14T02:00:00Z'), unavailable_reason: 'The server shows no backup of this Job.' },
      point(10, 1, 'plex', '2026-12-13T02:00:00Z'),
    ])
    render(RestoreWizard, { jobs: [job(1, 'Docker & Appdata', 'plex')], initialJobId: 1 })
    await fireEvent.click(await screen.findByRole('button', { name: /^Next/ }))
    const [missing, stored] = await screen.findAllByRole('button', { name: /^Restore point / })
    expect(missing.textContent).toContain('Unavailable')
    expect(missing.textContent).not.toContain('Recommended')
    expect(stored.textContent).toContain('Recommended')
    await fireEvent.click(missing)
    expect(await screen.findByText(/This backup was not found the last time Vault looked/)).toBeTruthy()
  })
})
