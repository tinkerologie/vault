// The Anomalies page pages on anomaly id (#587). A live update can show an
// older row before "Load more" reaches it; the next page must not add it twice.
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte'

const api = vi.hoisted(() => ({ listAnomalies: vi.fn(), ackAnomaly: vi.fn() }))
const ws = vi.hoisted(() => ({ listener: null }))
vi.mock('../lib/api.js', () => ({ api, isReplicaMode: () => false }))
vi.mock('../lib/ws.svelte.js', () => ({
  onWsMessage: (fn) => { ws.listener = fn; return () => {} },
}))

import Anomalies from './Anomalies.svelte'

const row = (id) => ({
  id, severity: 'warning', state: 'open', summary: `anomaly ${id}`, detector: 'test',
  scope_kind: 'job', scope_id: 1, first_seen_at: '2026-01-01T00:00:00Z', last_seen_at: '2026-01-01T00:00:00Z',
})

describe('Anomalies load more', () => {
  it('does not repeat a row a live update already added', async () => {
    api.listAnomalies
      .mockResolvedValueOnce({ anomalies: [row(3)], next_cursor: 'v2:3' })
      .mockResolvedValueOnce({ anomalies: [row(2), row(1)], next_cursor: '' })
    render(Anomalies)
    await screen.findByLabelText('Select anomaly 3')

    ws.listener({ type: 'anomaly.updated', data: row(1) })
    await fireEvent.click(await screen.findByRole('button', { name: 'Load more' }))
    await screen.findByLabelText('Select anomaly 2')

    // The first page uses the same id order as the pages after it.
    expect(api.listAnomalies).toHaveBeenNthCalledWith(1, expect.objectContaining({ order: 'id', cursor: undefined }))
    expect(api.listAnomalies).toHaveBeenLastCalledWith(expect.objectContaining({ order: 'id', cursor: 'v2:3' }))
    expect(screen.getAllByLabelText('Select anomaly 1')).toHaveLength(1)
  })
})

describe('Anomalies filters (#1028)', () => {
  beforeEach(() => {
    api.listAnomalies.mockReset()
    window.location.hash = '#/anomalies'
  })

  async function open(query, rows) {
    window.location.hash = `#/anomalies${query}`
    api.listAnomalies.mockResolvedValue({ anomalies: rows, next_cursor: '' })
    render(Anomalies)
    await screen.findByLabelText(`Select anomaly ${rows[0].id}`)
  }

  it('asks the server for every state when State is All', async () => {
    await open('?state=all', [row(1)])
    expect(api.listAnomalies).toHaveBeenCalledWith(expect.objectContaining({ state: 'all' }))
  })

  it('keeps a dismissed row under State All, with its new state', async () => {
    await open('?state=all', [row(1), row(2)])
    api.ackAnomaly.mockResolvedValue({ ...row(1), state: 'acknowledged' })
    await fireEvent.click(screen.getAllByRole('button', { name: /^Dismiss/ })[0])
    await waitFor(() => expect(screen.getAllByText('Acknowledged').length).toBeGreaterThan(1)) // the filter option and the badge
    expect(screen.getByText(/^anomaly 1/)).toBeTruthy()
  })

  it('shows a live anomaly only when it matches every filter', async () => {
    await open('?severity=critical&scope=job&since=-7d', [{ ...row(1), severity: 'critical' }])
    const now = new Date().toISOString()
    const live = (id, over) => ws.listener({ type: 'anomaly.raised', data: { ...row(id), severity: 'critical', last_seen_at: now, ...over } })
    live(2, { severity: 'warning' })
    live(3, { scope_kind: 'destination' })
    live(4, { last_seen_at: '2026-01-01T00:00:00Z' })
    live(5, {})
    expect(await screen.findByLabelText('Select anomaly 5')).toBeTruthy()
    for (const id of [2, 3, 4]) expect(screen.queryByLabelText(`Select anomaly ${id}`)).toBeNull()
  })

  it('drops a row that was dismissed elsewhere', async () => {
    await open('', [row(1), row(2)])
    ws.listener({ type: 'anomaly.updated', data: { ...row(1), state: 'acknowledged' } })
    await waitFor(() => expect(screen.queryByLabelText('Select anomaly 1')).toBeNull())
    expect(screen.getByLabelText('Select anomaly 2')).toBeTruthy()
  })
})
