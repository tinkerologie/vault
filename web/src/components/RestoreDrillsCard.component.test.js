import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'

const ws = vi.hoisted(() => ({ handler: null }))
vi.mock('../lib/ws.svelte.js', () => ({
  onWsMessage: (cb) => {
    ws.handler = cb
    return () => { ws.handler = null }
  },
}))
vi.mock('../lib/api.js', () => ({
  api: {
    getRecoveryDrills: vi.fn(),
    startJobDrill: vi.fn(),
    cancelJobDrill: vi.fn(),
  },
}))

import { api } from '../lib/api.js'
import RestoreDrillsCard from './RestoreDrillsCard.svelte'

const passed = {
  drill_run_id: 4, restore_point_id: 9, restore_point_created_at: '2026-12-12T02:00:00Z', drilled_at: '2026-12-13T09:00:00Z',
  status: 'passed', db_engine: 'sqlite', probe_detail: '1 of 1 SQLite databases passed: library.db (integrity_check, 12.0 MiB)', error_summary: '',
}
const failed = {
  ...passed, drill_run_id: 5, restore_point_id: 10, drilled_at: '2026-12-13T11:00:00Z', status: 'failed',
  probe_detail: '0 of 1 SQLite databases passed', error_summary: 'app.db: integrity_check failed: row 3 missing from index',
}
const CARD = {
  active: null,
  items: [
    { job_id: 1, job_name: 'Apps', item_name: 'plex', dump_kind: 'sqlite', latest: passed, last_passed: passed },
    { job_id: 1, job_name: 'Apps', item_name: 'sonarr', dump_kind: 'sqlite', latest: failed, last_passed: passed },
    { job_id: 2, job_name: 'Media', item_name: 'jellyfin', dump_kind: 'sqlite', latest: null, last_passed: null },
  ],
}

beforeEach(() => {
  vi.clearAllMocks()
  vi.useFakeTimers({ toFake: ['Date'] })
  vi.setSystemTime(new Date('2026-12-13T12:00:00Z'))
  api.getRecoveryDrills.mockResolvedValue(CARD)
})
afterEach(() => vi.useRealTimers())

function row(name) {
  return screen.getByText(name).closest('li')
}

describe('RestoreDrillsCard', () => {
  it('shows each item status in words with the proof of restorability', async () => {
    render(RestoreDrillsCard)
    const plex = await waitFor(() => row('plex'))
    expect(within(plex).getByText('Passed')).toBeTruthy()
    expect(within(plex).getByText(/^Proven restorable as of .+ \(drilled 3h ago\)$/)).toBeTruthy()

    const sonarr = row('sonarr')
    expect(within(sonarr).getByText('Failed')).toBeTruthy()
    // The latest drill failed: the older pass is shown after it, as older.
    const older = within(sonarr).getByText(/^Last proven restorable as of .+ an older drill: the latest drill did not pass$/)
    expect(within(sonarr).getByText('Failed').compareDocumentPosition(older) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    expect(within(sonarr).queryByText(/^Proven restorable as of/)).toBeNull()

    const jelly = row('jellyfin')
    expect(within(jelly).getByText('Not drilled yet')).toBeTruthy()
    expect(within(jelly).queryByRole('button', { name: /details/ })).toBeNull()
  })

  it('expands per-item probe and error details', async () => {
    render(RestoreDrillsCard)
    const sonarr = await waitFor(() => row('sonarr'))
    const toggle = within(sonarr).getByRole('button', { name: 'Show details' })
    expect(toggle.getAttribute('aria-expanded')).toBe('false')
    await fireEvent.click(toggle)
    expect(toggle.getAttribute('aria-expanded')).toBe('true')
    expect(document.getElementById(toggle.getAttribute('aria-controls'))).toBeTruthy()
    expect(within(sonarr).getByText(/row 3 missing from index/)).toBeTruthy()
    await fireEvent.click(within(sonarr).getByRole('button', { name: 'Hide details' }))
    expect(within(sonarr).queryByText(/row 3 missing/)).toBeNull()
  })

  it('runs a drill now, then reloads when the drill finishes', async () => {
    api.startJobDrill.mockResolvedValue({ id: 7, job_id: 2, status: 'running' })
    render(RestoreDrillsCard)
    const btn = await waitFor(() => screen.getByRole('button', { name: 'Run Drill Now for jellyfin in Media' }))
    await fireEvent.click(btn)
    expect(api.startJobDrill).toHaveBeenCalledWith(2)
    await waitFor(() => expect(screen.getByText('Restore Drill started for Media.')).toBeTruthy())
    expect(screen.getByText('Restore Drill running')).toBeTruthy()
    for (const b of screen.getAllByRole('button', { name: /^Run Drill Now/ })) expect(b.disabled).toBe(true)

    api.getRecoveryDrills.mockResolvedValue({ ...CARD, active: null })
    ws.handler({ type: 'restore_drill_completed', drill_run_id: 7 })
    await waitFor(() => expect(screen.queryByText('Restore Drill running')).toBeNull())
    expect(api.getRecoveryDrills).toHaveBeenCalledTimes(2)
    ws.handler({ type: 'job_run_started' })
    expect(api.getRecoveryDrills).toHaveBeenCalledTimes(2)
  })

  it('explains a busy server and other start failures', async () => {
    render(RestoreDrillsCard)
    const btn = await waitFor(() => screen.getByRole('button', { name: 'Run Drill Now for plex in Apps' }))
    api.startJobDrill.mockRejectedValueOnce(Object.assign(new Error('busy'), { status: 409 }))
    await fireEvent.click(btn)
    await waitFor(() => expect(screen.getByRole('alert').textContent).toMatch(/Another Restore Drill is running/))
    api.startJobDrill.mockRejectedValueOnce(new Error('No Database Dumps'))
    await fireEvent.click(btn)
    await waitFor(() => expect(screen.getByRole('alert').textContent).toBe('Could not start the Restore Drill for Apps: No Database Dumps'))
  })

  it('cancels the running drill', async () => {
    api.getRecoveryDrills.mockResolvedValue({ ...CARD, active: { id: 7, job_id: 1 } })
    render(RestoreDrillsCard)
    const btn = await waitFor(() => screen.getByRole('button', { name: 'Cancel drill' }))
    await fireEvent.click(btn)
    expect(api.cancelJobDrill).toHaveBeenCalledWith(1, 7)
    api.cancelJobDrill.mockRejectedValueOnce(new Error('gone'))
    await fireEvent.click(btn)
    await waitFor(() => expect(screen.getByRole('alert').textContent).toBe('Could not cancel the Restore Drill: gone'))
  })

  it('offers no actions on a read-only replica', async () => {
    api.getRecoveryDrills.mockResolvedValue({ ...CARD, active: { id: 7, job_id: 1 } })
    render(RestoreDrillsCard, { readOnly: true })
    await waitFor(() => row('plex'))
    expect(screen.queryByRole('button', { name: /Run Drill Now|Cancel drill/ })).toBeNull()
  })

  it('explains an empty list and a failed load with a retry', async () => {
    api.getRecoveryDrills.mockResolvedValueOnce({ active: null, items: [] })
    const { unmount } = render(RestoreDrillsCard)
    await waitFor(() => expect(screen.getByText(/No Backup Item has a Database Dump yet/)).toBeTruthy())
    unmount()

    api.getRecoveryDrills.mockRejectedValueOnce(new Error('offline'))
    render(RestoreDrillsCard)
    await waitFor(() => expect(screen.getByText("Couldn't load Restore Drills")).toBeTruthy())
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    await waitFor(() => expect(row('plex')).toBeTruthy())
  })
})
