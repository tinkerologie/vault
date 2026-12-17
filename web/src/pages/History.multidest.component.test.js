import { beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/svelte'

const api = vi.hoisted(() => ({
  listJobs: vi.fn(),
  listRestoreRequests: vi.fn(async () => ({ requests: [] })),
  getHistory: vi.fn(),
  getHistoryTrend: vi.fn(),
  getRunnerStatus: vi.fn(),
  listAnomalies: vi.fn(),
  acknowledgeRuns: vi.fn(),
  purgeHistory: vi.fn(),
  getRun: vi.fn(),
}))
vi.mock('../lib/api.js', () => ({ api, isReplicaMode: () => false }))
vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: () => () => {} }))

import History from './History.svelte'

const TREND = {
  period: '30d',
  bucket: 'day',
  points: [{ start: '2026-12-10T00:00:00Z', total_bytes: 1024 ** 3, categories: { containers: 1024 ** 3 } }],
}

describe('History page — Multi-Destination per-Destination run status (#803)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    window.location.hash = '#/history'
    api.listJobs.mockResolvedValue([{ id: 1, name: 'Nightly Docker' }, { id: 2, name: 'Single Dest Job' }])
    api.getHistoryTrend.mockResolvedValue(TREND)
    api.getRunnerStatus.mockResolvedValue({ active: false, queue: [] })
    api.listAnomalies.mockResolvedValue({ anomalies: [] })
    api.listRestoreRequests.mockResolvedValue({ requests: [] })
  })

  it('auto-expands a partial multi-Destination run and renders per-Destination roles, statuses, sizes, and errors', async () => {
    const partialMultiRun = {
      id: 41,
      job_id: 1,
      status: 'partial',
      started_at: '2026-12-10T02:00:00Z',
      completed_at: '2026-12-10T02:04:00Z',
      size_bytes: 2 * 1024 * 1024,
      items_done: 2,
      items_total: 2,
      log: '',
      destinations: [
        {
          id: 1,
          job_run_id: 41,
          storage_dest_id: 10,
          storage_dest_name: 'Local Pool',
          role: 'primary',
          status: 'completed',
          restore_point_id: 501,
          size_bytes: 2 * 1024 * 1024,
          error: '',
        },
        {
          id: 2,
          job_run_id: 41,
          storage_dest_id: 20,
          storage_dest_name: 'Offsite S3',
          role: 'secondary',
          status: 'failed',
          restore_point_id: 0,
          size_bytes: 0,
          error: 's3 upload timeout: connection reset by peer',
        },
      ],
    }

    api.getHistory.mockResolvedValue([partialMultiRun])

    render(History)
    await screen.findByText('2 destinations')

    const destBlock = document.querySelector('[data-run-destinations="full"]')
    expect(destBlock).not.toBeNull()

    const primaryRow = destBlock.querySelector('[data-run-dest-id="10"]')
    expect(within(primaryRow).getByText('Local Pool')).toBeTruthy()
    expect(within(primaryRow).getByText('Primary')).toBeTruthy()
    expect(within(primaryRow).getByText('Completed')).toBeTruthy()
    expect(within(primaryRow).getByText('2 MB')).toBeTruthy()

    const secondaryRow = destBlock.querySelector('[data-run-dest-id="20"]')
    expect(within(secondaryRow).getByText('Offsite S3')).toBeTruthy()
    expect(within(secondaryRow).getByText('Secondary')).toBeTruthy()
    expect(within(secondaryRow).getByText('Failed')).toBeTruthy()
    expect(within(secondaryRow).getByText('s3 upload timeout: connection reset by peer')).toBeTruthy()
  })

  it('omits multi-Destination breakdown for single-Destination runs', async () => {
    const singleDestRun = {
      id: 42,
      job_id: 2,
      status: 'completed',
      started_at: '2026-12-10T03:00:00Z',
      completed_at: '2026-12-10T03:01:00Z',
      size_bytes: 1024 * 1024,
      items_done: 1,
      items_total: 1,
      log: '[{"name":"plex","status":"ok"}]',
      destinations: [
        {
          id: 3,
          job_run_id: 42,
          storage_dest_id: 10,
          storage_dest_name: 'Local Pool',
          role: 'primary',
          status: 'completed',
          size_bytes: 1024 * 1024,
        },
      ],
    }

    api.getHistory.mockResolvedValue([singleDestRun])

    render(History)
    await waitFor(() => {
      expect(document.getElementById('run-42')).not.toBeNull()
    })
    expect(screen.queryByText(/destinations/i)).toBeNull()
    expect(document.querySelector('[data-run-destinations="full"]')).toBeNull()
  })
})
