import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'

const api = vi.hoisted(() => ({
  listStorage: vi.fn(),
  getDependentJobs: vi.fn(),
  deleteStorage: vi.fn(),
  getCapacityTrajectory: vi.fn(async () => ({ samples: [] })),
  dedupStats: vi.fn(async () => null),
}))

vi.mock('../lib/api.js', () => ({
  api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }),
  isReplicaMode: () => false,
}))

vi.mock('../lib/ws.svelte.js', () => ({
  onWsMessage: () => () => {},
}))

import Storage from './Storage.svelte'

const destOffsite = {
  id: 20,
  name: 'Offsite S3',
  type: 's3',
  config: JSON.stringify({ bucket: 'vault-offsite', region: 'us-east-1' }),
  dedup_enabled: true,
  backup_database_enabled: false,
  counts_as_offsite: null,
  offsite: true,
  created_at: '2026-10-01T00:00:00Z',
}

describe('Storage delete dialog — Primary vs Secondary Destination (#803)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.listStorage.mockResolvedValue([destOffsite])
  })

  it('shows Secondary-only detach confirmation (no Primary disable warning), deletes without force, and surfaces detached_notice', async () => {
    api.getDependentJobs.mockResolvedValue({
      jobs: [],
      job_count: 0,
      primary_jobs: [],
      primary_job_count: 0,
      secondary_jobs: [{ id: 1, name: 'Nightly Docker' }, { id: 2, name: 'Media Folders' }],
      secondary_job_count: 2,
    })
    api.deleteStorage.mockResolvedValue({
      deleted: true,
      detached_jobs: 2,
      detached_notice: 'secondary destination was detached from affected jobs without disabling them',
    })

    render(Storage)
    await screen.findByRole('heading', { name: 'Offsite S3' })
    expect(await screen.findByText('2 jobs (secondary)')).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: 'Delete storage: Offsite S3' }))

    const dialog = await screen.findByRole('dialog')
    expect(dialog.querySelector('[data-primary-delete-warning]')).toBeNull()
    const secWarn = dialog.querySelector('[data-secondary-detach-warning]')
    expect(secWarn).not.toBeNull()
    expect(secWarn.textContent).toContain('2 jobs use this storage as a Secondary Destination')
    expect(secWarn.textContent).toContain('stay enabled')
    expect(secWarn.textContent).toContain('Restore Points will be preserved')
    expect(secWarn.textContent).toContain('Nightly Docker, Media Folders')

    await fireEvent.click(within(dialog).getByRole('button', { name: 'Delete Storage' }))
    await waitFor(() => {
      expect(api.deleteStorage).toHaveBeenCalledWith(20, { deleteFiles: false, force: false })
    })
    expect(await screen.findByText(/secondary destination was detached from affected jobs without disabling them/i)).toBeTruthy()
  })

  it('keeps Primary disable guard (force: true) and also mentions Secondary detach when both apply', async () => {
    api.getDependentJobs.mockResolvedValue({
      jobs: [{ id: 1, name: 'Primary Job' }],
      job_count: 1,
      primary_jobs: [{ id: 1, name: 'Primary Job' }],
      primary_job_count: 1,
      secondary_jobs: [{ id: 2, name: 'Secondary Job' }],
      secondary_job_count: 1,
    })
    api.deleteStorage.mockResolvedValue({
      deleted: true,
      disabled_jobs: 1,
      disabled_notice: 'dependent jobs were disabled',
      detached_jobs: 1,
      detached_notice: 'secondary destination was detached',
    })

    render(Storage)
    await screen.findByRole('heading', { name: 'Offsite S3' })

    await fireEvent.click(screen.getByRole('button', { name: 'Delete storage: Offsite S3' }))
    const dialog = await screen.findByRole('dialog')

    const primaryWarn = dialog.querySelector('[data-primary-delete-warning]')
    expect(primaryWarn).not.toBeNull()
    expect(primaryWarn.textContent).toContain('1 job uses this storage as Primary')
    expect(primaryWarn.textContent).toContain('Primary Job')

    const secWarn = dialog.querySelector('[data-secondary-detach-warning]')
    expect(secWarn).not.toBeNull()
    expect(secWarn.textContent).toContain('1 job uses this storage as a Secondary Destination')
    expect(secWarn.textContent).toContain('Secondary Job')

    await fireEvent.click(within(dialog).getByRole('button', { name: 'Delete Storage' }))
    await waitFor(() => {
      expect(api.deleteStorage).toHaveBeenCalledWith(20, { deleteFiles: false, force: true })
    })
  })

  it('updates Secondary detach copy when Delete Vault backup files is selected', async () => {
    api.getDependentJobs.mockResolvedValue({
      jobs: [],
      job_count: 0,
      primary_jobs: [],
      primary_job_count: 0,
      secondary_jobs: [{ id: 1, name: 'Nightly Docker' }],
      secondary_job_count: 1,
    })

    render(Storage)
    await screen.findByRole('heading', { name: 'Offsite S3' })
    await fireEvent.click(screen.getByRole('button', { name: 'Delete storage: Offsite S3' }))

    const dialog = await screen.findByRole('dialog')
    const secWarn = dialog.querySelector('[data-secondary-detach-warning]')
    expect(secWarn.textContent).toContain('existing Restore Points will be preserved')

    const radios = within(dialog).getAllByRole('radio')
    await fireEvent.click(radios[1])

    await waitFor(() => {
      expect(secWarn.textContent).not.toContain('existing Restore Points will be preserved')
      expect(secWarn.textContent).toContain('Vault backup files stored on this destination will be deleted')
      expect(secWarn.textContent).toContain('Restore Points on other destinations remain untouched')
    })
  })
  it('warns about Restore Points still stored on the destination and deletes with force (#857)', async () => {
    api.getDependentJobs.mockResolvedValue({
      jobs: [],
      job_count: 0,
      primary_jobs: [],
      primary_job_count: 0,
      secondary_jobs: [],
      secondary_job_count: 0,
      restore_point_count: 3,
    })
    api.deleteStorage.mockResolvedValue({ deleted: true, orphaned_restore_points: 3 })

    render(Storage)
    await screen.findByRole('heading', { name: 'Offsite S3' })
    await fireEvent.click(screen.getByRole('button', { name: 'Delete storage: Offsite S3' }))

    const dialog = await screen.findByRole('dialog')
    const rpWarn = dialog.querySelector('[data-restore-points-warning]')
    expect(rpWarn).not.toBeNull()
    expect(rpWarn.textContent).toContain('3 Restore Points are stored on this destination')
    expect(rpWarn.textContent).toContain('can no longer restore')

    await fireEvent.click(within(dialog).getByRole('button', { name: 'Delete Storage' }))
    await waitFor(() => {
      expect(api.deleteStorage).toHaveBeenCalledWith(20, { deleteFiles: false, force: true })
    })
  })

  it('shows no Restore Point warning when none are stored there', async () => {
    api.getDependentJobs.mockResolvedValue({ jobs: [], job_count: 0, restore_point_count: 0 })
    render(Storage)
    await screen.findByRole('heading', { name: 'Offsite S3' })
    await fireEvent.click(screen.getByRole('button', { name: 'Delete storage: Offsite S3' }))
    const dialog = await screen.findByRole('dialog')
    expect(dialog.querySelector('[data-restore-points-warning]')).toBeNull()
  })
})

describe('Storage page — a Destination that supports less (#1123)', () => {
  it('hides or disables what the daemon would refuse', async () => {
    const supports = { file_storage: false, import: false, database_backup: false, delete_all_files: false }
    api.listStorage.mockResolvedValue([{ ...destOffsite, name: 'Bare', dedup_enabled: false, supports }])
    api.getDependentJobs.mockResolvedValue({})
    render(Storage)
    await screen.findByRole('heading', { name: 'Bare' })
    expect(screen.queryByRole('button', { name: 'Browse destination files: Bare' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Import backups: Bare' })).toBeNull()
    expect(screen.queryByText('Include in DB backup')).toBeNull()

    await fireEvent.click(screen.getByRole('button', { name: 'Delete storage: Bare' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByRole('radio', { name: /Delete Vault backup files/ }).disabled).toBe(true)
    expect(dialog.textContent).toContain('does not support deleting its backup files')
  })
})
