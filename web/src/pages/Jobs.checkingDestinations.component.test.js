// A Backup Run that is checking its Destinations before it is recorded
// (#961) shows on its Job row with a Cancel button, so the operator can
// stop it during the up to ~50 s of run-start checks.
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, waitFor } from '@testing-library/svelte'

vi.mock('../lib/router.svelte.js', () => ({ getRawHash: () => '#/jobs', navigate: vi.fn() }))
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
    getNextRuns: vi.fn(async () => ({})),
    getRunnerStatus: vi.fn(),
    cancelJob: vi.fn(async () => ({})),
    listScripts: vi.fn(async () => []),
    getGlobalSettings: vi.fn(async () => ({})),
  },
}))

import { api } from '../lib/api.js'
import { clearActiveRun } from '../lib/progress.svelte.js'
import Jobs from './Jobs.svelte'

const job = {
  id: 101, name: 'Nightly NAS', enabled: true, schedule: '30 3 * * *', backup_type_chain: 'full',
  storage_dest_id: 10, job_kind: 'standard', created_at: '2026-04-01T00:00:00Z', items: [],
}

beforeEach(() => {
  vi.clearAllMocks()
  localStorage.clear()
  api.listJobs.mockResolvedValue([job])
  api.listStorage.mockResolvedValue([{ id: 10, name: 'RTC NAS', type: 'smb' }])
  api.getRunnerStatus.mockResolvedValue({
    active: true, job_id: 101, job_name: 'Nightly NAS', run_type: 'backup',
    phase: 'checking_destinations', started_at: '2026-12-21T03:30:00Z', queue: [],
  })
})

afterEach(() => clearActiveRun())

describe('Jobs page — run checking its Destinations (#961)', () => {
  it('shows the run as checking destinations, with Cancel', async () => {
    render(Jobs)

    const cancel = await screen.findByRole('button', { name: 'Cancel backup: Nightly NAS' })
    expect(screen.getByText('Checking destinations')).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Run Now: Nightly NAS' })).toBeNull()

    await fireEvent.click(cancel)
    await waitFor(() => expect(api.cancelJob).toHaveBeenCalledWith(101))
  })
})
