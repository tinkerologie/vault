// The page loads the newest runs of each Job, so its counts must say when that
// is not every run (#1030).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte'

const ws = vi.hoisted(() => ({ listener: null }))
const api = vi.hoisted(() => ({
  listJobs: vi.fn(),
  listRestoreRequests: vi.fn(),
  getHistory: vi.fn(),
  getHistoryTrend: vi.fn(),
  getRunnerStatus: vi.fn(),
  listAnomalies: vi.fn(),
}))
vi.mock('../lib/api.js', () => ({ api, isReplicaMode: () => false }))
vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: (fn) => { ws.listener = fn; return () => {} } }))

import History from './History.svelte'

// Job 1 has 205 runs an hour apart, every one cancelled; Job 2 has two.
const HOUR = 3600000
const start = Date.UTC(2026, 10, 30, 12)
const busy = Array.from({ length: 205 }, (_, i) => ({ id: 1000 - i, job_id: 1, status: 'cancelled', started_at: new Date(start - i * HOUR).toISOString() }))
const quiet = [1, 2].map((id) => ({ id, job_id: 2, status: 'completed', started_at: new Date(start - (300 + id) * HOUR).toISOString() }))
const serve = async (limit) => [...busy.slice(0, limit), ...quiet]

beforeEach(() => {
  vi.resetAllMocks()
  Element.prototype.scrollIntoView = vi.fn()
  window.location.hash = '#/history'
  api.listJobs.mockResolvedValue([{ id: 1, name: 'Busy' }, { id: 2, name: 'Quiet' }])
  api.getHistory.mockImplementation(serve)
  api.getHistoryTrend.mockResolvedValue({ points: [] })
  api.getRunnerStatus.mockResolvedValue({ active: false, queue: [] })
  api.listAnomalies.mockResolvedValue({ anomalies: [] })
  api.listRestoreRequests.mockResolvedValue({ requests: [] })
})

const notice = () => document.querySelector('[data-run-limit]')

describe('History run limit (#1030)', () => {
  it('says which runs are shown and loads the rest on request', async () => {
    window.location.hash = '#/history?review=outstanding'
    render(History)
    expect(await screen.findByText('Runs loaded')).toBeTruthy()
    expect(notice()?.textContent).toMatch(/newest 200 runs of each Job\.\s+1 Job may have older runs\./)
    expect(screen.getByRole('button', { name: 'Select all needing review in the loaded runs (200)' })).toBeTruthy()
    expect(screen.getByText('200 runs loaded')).toBeTruthy()

    let finish
    api.getHistory.mockImplementationOnce((limit) => new Promise((resolve) => { finish = () => resolve(serve(limit)) }))
    await fireEvent.click(screen.getByRole('button', { name: 'Load up to 1,000 per Job' }))
    // Until they arrive the list still holds the newest 200.
    expect(screen.getByRole('button', { name: 'Loading…' }).disabled).toBe(true)
    expect(notice()?.textContent).toMatch(/newest 200 runs of each Job/)
    finish()
    expect(await screen.findByRole('button', { name: 'Select all needing review (205)' })).toBeTruthy()
    expect(api.getHistory).toHaveBeenLastCalledWith(1000)
    expect(notice()).toBeNull()
    expect(screen.getByText('Total runs')).toBeTruthy()
    expect(screen.getByText('205 runs total')).toBeTruthy()
  })

  it('keeps the list and the offer when the older runs cannot be loaded', async () => {
    render(History)
    await screen.findByText('Runs loaded')
    api.getHistory.mockRejectedValueOnce(new Error('boom'))
    await fireEvent.click(screen.getByRole('button', { name: 'Load up to 1,000 per Job' }))
    expect(await screen.findByText("Couldn't load older runs")).toBeTruthy()
    expect(screen.getByText('202 runs loaded')).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Load up to 1,000 per Job' })).toBeTruthy()
  })

  // Reaching it in the full list would draw every newer run (#1061).
  it('opens a linked run far down the list among the runs of its Job', async () => {
    window.location.hash = '#/history?run=2'
    render(History)
    await waitFor(() => expect(document.getElementById('run-2')).toBeTruthy())
    expect(document.querySelectorAll('[id^="run-"]').length).toBeLessThan(10)
    expect(window.location.hash).toContain('job=2')
  })

  it('makes no claim about a Job whose runs are all loaded', async () => {
    window.location.hash = '#/history?job=2'
    render(History)
    expect(await screen.findByText('2 runs total')).toBeTruthy()
    expect(notice()).toBeNull()
  })

  it('counts every run of a day in its header, not only the rows shown', async () => {
    api.getHistory.mockResolvedValue(Array.from({ length: 60 }, (_, i) => ({ id: 100 - i, job_id: 2, status: 'completed', started_at: new Date(start - i * 1000).toISOString() })))
    render(History)
    expect(await screen.findByRole('button', { name: /^Load More/ })).toBeTruthy()
    expect(screen.getByText('60 runs')).toBeTruthy()
  })

  it('explains why the Dashboard can count fewer runs needing review', async () => {
    window.location.hash = '#/history?status=cancelled&review=outstanding'
    render(History)
    expect(await screen.findByText(/The Dashboard counts only the last 10 runs of each Job/)).toBeTruthy()
  })

  it('reloads once a run is recorded, not when its checks start', async () => {
    render(History)
    await screen.findByText('Runs loaded')
    ws.listener({ type: 'job_run_started', job_id: 1 })
    expect(api.getHistory).toHaveBeenCalledTimes(1)
    ws.listener({ type: 'job_run_started', job_id: 1, run_id: 2000 })
    await waitFor(() => expect(api.getHistory).toHaveBeenCalledTimes(2))
  })
})
