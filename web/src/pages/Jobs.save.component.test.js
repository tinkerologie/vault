import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, fireEvent, waitFor, within } from '@testing-library/svelte'

const ws = vi.hoisted(() => ({ handler: null }))

vi.mock('../lib/router.svelte.js', () => ({ getRawHash: () => '#/jobs', navigate: vi.fn() }))
vi.mock('../lib/ws.svelte.js', () => ({
  onWsMessage: (fn) => {
    ws.handler = fn
    return () => {}
  },
}))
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
    getNextRuns: vi.fn(async () => ({})),
    getRunnerStatus: vi.fn(async () => ({ active: false, queue: [] })),
    getJob: vi.fn(),
    updateJob: vi.fn(),
    patchJob: vi.fn(),
    listContainers: vi.fn(async () => ({ items: [], available: true })),
    listVMs: vi.fn(async () => ({ items: [], available: true })),
    listFolders: vi.fn(async () => ({ items: [], available: true })),
    listPlugins: vi.fn(async () => ({ items: [], available: true })),
    listZFSDatasets: vi.fn(async () => ({ items: [], available: true })),
    listNotificationChannels: vi.fn(async () => []),
    getJobDeadMansSwitch: vi.fn(async () => null),
    previewSchedule: vi.fn(async () => ({ runs: [] })),
    pathExists: vi.fn(async () => ({ exists: true, is_dir: true })),
    getAppdataPath: vi.fn(async () => ({ path: '/mnt/user/appdata', default: '/mnt/user/appdata', snapshot_filesystem: '' })),
    getFlashPreset: vi.fn(async () => ({ logs_pattern: 'logs', safety_exclusions: [] })),
  },
  isReplicaMode: () => false,
}))

import { api } from '../lib/api.js'
import Jobs from './Jobs.svelte'

const job = {
  id: 1, name: 'Docs', job_kind: 'standard', enabled: true, schedule: '0 2 * * *', storage_dest_id: 10,
  secondary_destinations: [], compression: 'zstd', encryption: 'none', backup_type_chain: 'full',
  retention_count: 7, retention_days: 0, updated_at: '2026-12-01T00:00:00Z',
  items: [{ item_type: 'folder', item_name: 'docs', item_id: '/mnt/user/docs', settings: '{"path":"/mnt/user/docs"}' }],
}

// This tab may hold an older copy of a Job than the daemon (#1046).
describe('Jobs page with an older copy of a Job (#1046)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    localStorage.clear()
    api.listStorage.mockResolvedValue([{ id: 10, name: 'Local', type: 'local' }])
    api.listJobs.mockResolvedValue([job])
    api.getJob.mockResolvedValue({ job, items: job.items })
    api.patchJob.mockResolvedValue({ id: 1 })
  })

  it('sends only the switch when a Job is disabled', async () => {
    render(Jobs)
    await fireEvent.click(await screen.findByRole('switch', { name: /Docs/ }))
    await waitFor(() => expect(api.patchJob).toHaveBeenCalledWith(1, { enabled: false }))
    expect(api.updateJob).not.toHaveBeenCalled()
  })

  it('reloads the list when a Job changes elsewhere', async () => {
    render(Jobs)
    await screen.findByRole('switch', { name: /Docs/ })
    const before = api.listJobs.mock.calls.length
    ws.handler({ type: 'config_changed', entity: 'job' })
    ws.handler({ type: 'config_changed', entity: 'job' })
    await waitFor(() => expect(api.listJobs).toHaveBeenCalledTimes(before + 1))
  })

  it('asks before the editor replaces settings saved after it was opened', async () => {
    api.updateJob.mockRejectedValueOnce(Object.assign(new Error('this job was changed after you opened it, so nothing was saved'), { status: 409 }))
    api.updateJob.mockResolvedValueOnce({ id: 1 })
    render(Jobs)
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Docs' }))
    await screen.findByLabelText('Storage Destination')
    await fireEvent.click(screen.getByRole('button', { name: /^Save Changes$/i }))
    await fireEvent.click(await screen.findByRole('button', { name: 'Save anyway' }))
    await waitFor(() => expect(api.updateJob).toHaveBeenCalledTimes(2))
    expect(api.updateJob.mock.calls[0][1].if_updated_at).toBe(job.updated_at)
    expect(api.updateJob.mock.calls[1][1]).not.toHaveProperty('if_updated_at')
  })
})

describe('Job editor with settings that cannot be saved (#1048)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    localStorage.clear()
    api.listStorage.mockResolvedValue([{ id: 10, name: 'Local', type: 'local' }])
    api.listJobs.mockResolvedValue([job])
    api.getJob.mockResolvedValue({ job, items: job.items })
    api.updateJob.mockResolvedValue({ id: 1 })
  })

  async function openEditor() {
    render(Jobs)
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit job: Docs' }))
    await screen.findByLabelText('Storage Destination')
  }
  const save = () => fireEvent.click(screen.getByRole('button', { name: /^Save Changes$/i }))

  it('refuses a number the daemon would misread and names it', async () => {
    await openEditor()
    await fireEvent.input(screen.getByLabelText('Keep Last'), { target: { value: '-1' } })
    await save()
    expect((await screen.findAllByText(/Keep Last must be a whole number/)).length).toBeGreaterThan(0)
    expect(screen.getByLabelText('Keep Last').getAttribute('aria-invalid')).toBe('true')
    expect(api.updateJob).not.toHaveBeenCalled()
  })

  it('refuses an emptied custom schedule', async () => {
    await openEditor()
    await fireEvent.click(screen.getAllByRole('button', { name: 'Custom' })[0])
    await fireEvent.input(screen.getByLabelText('Cron expression'), { target: { value: '' } })
    await save()
    expect(await screen.findByText(/^Schedule: Enter a cron expression/)).toBeTruthy()
    expect(api.updateJob).not.toHaveBeenCalled()
  })

  it('warns about a script that cannot run', async () => {
    api.updateJob.mockResolvedValue({ id: 1, advisories: [{ code: 'script_unusable', severity: 'warning', message: 'The Pre-Backup Script cannot run: script not found.' }] })
    await openEditor()
    await save()
    expect(await screen.findByText(/Job saved\. The Pre-Backup Script cannot run/)).toBeTruthy()
  })
})

describe('Jobs list actions (#1052)', () => {
  const three = ['A', 'B', 'C'].map((name, i) => ({ ...job, id: i + 1, name }))

  beforeEach(() => {
    vi.clearAllMocks()
    localStorage.clear()
    api.listStorage.mockResolvedValue([{ id: 10, name: 'Local', type: 'local' }])
    api.listJobs.mockResolvedValue(three)
  })

  it('shows a failed load with Retry instead of an empty list', async () => {
    api.listJobs.mockRejectedValueOnce(new Error('db down'))
    render(Jobs)
    expect(await screen.findByText('The jobs could not be loaded')).toBeTruthy()
    expect(screen.queryByText('No backup jobs')).toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    expect(await screen.findByRole('button', { name: 'Edit job: A' })).toBeTruthy()
  })

  it('names the jobs to delete, and reloads after a delete that partly fails', async () => {
    api.deleteJob = vi.fn(async (id) => { if (id === 2) throw new Error('busy') })
    render(Jobs)
    await screen.findByRole('button', { name: 'Edit job: A' })
    await fireEvent.click(screen.getByRole('checkbox', { name: /Select all/ }))
    await fireEvent.click(within(screen.getByRole('region', { name: 'Bulk actions' })).getByRole('button', { name: /Delete/ }))
    const dialog = within(await screen.findByRole('dialog', { name: 'Delete 3 Jobs' }))
    expect(dialog.getAllByRole('listitem').map((li) => li.textContent)).toEqual(['A', 'B', 'C'])
    api.listJobs.mockResolvedValue([three[1]])
    await fireEvent.click(dialog.getByRole('button', { name: 'Delete 3 Jobs' }))
    expect(await screen.findByText('2 of 3 jobs deleted. Failed: B (busy)')).toBeTruthy()
    await vi.waitFor(() => expect(screen.queryByRole('button', { name: 'Edit job: A' })).toBeNull())
    expect(screen.getByRole('button', { name: 'Edit job: B' })).toBeTruthy()
  })
})
