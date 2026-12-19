import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, fireEvent, waitFor, within } from '@testing-library/svelte'

const hash = vi.hoisted(() => ({ value: '/jobs' }))

vi.mock('../lib/router.svelte.js', () => ({
  getRawHash: () => hash.value,
  navigate: vi.fn(),
}))
vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: () => () => {} }))
vi.mock('../lib/anomalies.svelte.js', () => ({
  onBaselineUpdated: () => () => {},
  getAnomalyCounts: () => ({ critical: 0, warning: 0, info: 0 }),
  formatAnomalyTooltip: () => '',
}))
vi.mock('../lib/settings.svelte.js', () => ({ getAnomalyEnabled: () => false }))
vi.mock('../lib/api.js', () => ({
  api: {
    listJobs: vi.fn(),
    listStorage: vi.fn(),
    getNextRuns: vi.fn(),
    getRunnerStatus: vi.fn(),
    getRestorePoints: vi.fn(),
    deleteRestorePoint: vi.fn(),
  },
}))

import { api } from '../lib/api.js'
import Jobs from './Jobs.svelte'

const job = {
  id: 101,
  name: 'Nightly Docker',
  enabled: true,
  schedule: '0 3 * * *',
  backup_type_chain: 'full',
  storage_dest_id: 10,
  job_kind: 'standard',
  items: [{ id: 1, item_type: 'container', item_name: 'plex', item_id: 'cid-plex', settings: '{}' }],
}

const point = (id, created_at, backup_type = 'full') => ({
  id, job_id: 101, backup_type, created_at, size_bytes: 2048, chain_depth: 1,
  metadata: JSON.stringify({ item_sizes: { plex: 2048 } }),
})

// Points in a Job's list are plain content (nothing is chosen), so count them by their Delete actions.
const listedPoints = () => screen.queryAllByRole('button', { name: /^Delete restore point/ })

async function openList() {
  render(Jobs)
  const toggle = await screen.findByRole('button', { name: 'Restore Points: Nightly Docker' })
  expect(toggle.getAttribute('aria-expanded')).toBe('false')
  await fireEvent.click(toggle)
  expect(toggle.getAttribute('aria-expanded')).toBe('true')
  await waitFor(() => expect(listedPoints()).toHaveLength(2))
}

async function confirmDeleteOfNewest() {
  const [del] = screen.getAllByRole('button', { name: /^Delete restore point/ })
  await fireEvent.click(del)
  const dialog = await screen.findByRole('dialog', { name: 'Delete Restore Point' })
  return dialog
}

beforeEach(() => {
  vi.clearAllMocks()
  localStorage.clear()
  hash.value = '/jobs'
  Element.prototype.scrollIntoView = vi.fn()
  api.listJobs.mockResolvedValue([job])
  api.listStorage.mockResolvedValue([{ id: 10, name: 'Vault Array', type: 'local' }])
  api.getNextRuns.mockResolvedValue({})
  api.getRunnerStatus.mockResolvedValue({ active: false, queue: [] })
  api.getRestorePoints.mockResolvedValue([point(7002, '2026-12-14T02:00:00Z'), point(7001, '2026-12-13T02:00:00Z')])
})

describe("A Job's Restore Points list (#936)", () => {
  it('deletes a single Restore Point only after the typed confirmation, then updates the list', async () => {
    api.deleteRestorePoint.mockResolvedValue({ message: 'deleted' })
    await openList()
    expect(api.getRestorePoints).toHaveBeenCalledWith(101)

    const dialog = await confirmDeleteOfNewest()
    expect(dialog.textContent).toContain('Nightly Docker')
    expect(dialog.textContent).toContain('(full)')
    const confirm = within(dialog).getByRole('button', { name: 'Delete Restore Point' })
    expect(confirm.disabled).toBe(true)
    await fireEvent.click(confirm)
    expect(api.deleteRestorePoint).not.toHaveBeenCalled()

    await fireEvent.input(within(dialog).getByRole('textbox'), { target: { value: 'DELETE' } })
    await fireEvent.click(confirm)

    await waitFor(() => expect(api.deleteRestorePoint).toHaveBeenCalledTimes(1))
    expect(api.deleteRestorePoint).toHaveBeenCalledWith(101, 7002)
    await waitFor(() => expect(listedPoints()).toHaveLength(1))
    expect(screen.queryByRole('dialog', { name: 'Delete Restore Point' })).toBeNull()
  })

  it('cancelling sends nothing and keeps the point', async () => {
    await openList()
    const dialog = await confirmDeleteOfNewest()
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }))
    await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Delete Restore Point' })).toBeNull())
    expect(api.deleteRestorePoint).not.toHaveBeenCalled()
    expect(listedPoints()).toHaveLength(2)
  })

  it('a failed delete names the point and the error and keeps it in the list', async () => {
    api.deleteRestorePoint.mockRejectedValue(new Error('storage offline'))
    await openList()
    const dialog = await confirmDeleteOfNewest()
    await fireEvent.input(within(dialog).getByRole('textbox'), { target: { value: 'DELETE' } })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Delete Restore Point' }))
    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toMatch(/Could not delete the Restore Point from .*Nightly Docker.*storage offline/)
    expect(listedPoints()).toHaveLength(2)
    await fireEvent.click(within(alert).getByRole('button', { name: 'Dismiss error' }))
    expect(screen.queryByRole('alert')).toBeNull()
  })

  it('says so when the Job has no Restore Points, and when they cannot be loaded', async () => {
    api.getRestorePoints.mockResolvedValueOnce([])
    render(Jobs)
    const toggle = await screen.findByRole('button', { name: 'Restore Points: Nightly Docker' })
    await fireEvent.click(toggle)
    expect(await screen.findByText('This Job has no Restore Points yet.')).toBeTruthy()

    await fireEvent.click(toggle)
    api.getRestorePoints.mockRejectedValueOnce(new Error('database locked'))
    await fireEvent.click(toggle)
    expect((await screen.findByRole('alert')).textContent).toMatch(/Could not load the Restore Points.*database locked/)
  })

  it('opens the list from a #/jobs?restore-points= link', async () => {
    hash.value = '/jobs?restore-points=101'
    render(Jobs)
    await waitFor(() => expect(listedPoints()).toHaveLength(2))
    expect(screen.getByRole('button', { name: 'Restore Points: Nightly Docker' }).getAttribute('aria-expanded')).toBe('true')
    expect(Element.prototype.scrollIntoView).toHaveBeenCalled()
  })

  it('warns when a Restore Points link names a Job that no longer exists', async () => {
    hash.value = '/jobs?restore-points=999'
    render(Jobs)
    expect(await screen.findByText('That job no longer exists')).toBeTruthy()
    expect(api.getRestorePoints).not.toHaveBeenCalled()
  })
})
