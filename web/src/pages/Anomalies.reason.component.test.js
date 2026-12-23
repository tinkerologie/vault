// Each Anomaly says why it is Critical or Warning, uses plain labels instead
// of detector and metric codes, and explains Dismiss and Mark expected where
// the buttons are (#921).
import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, within } from '@testing-library/svelte'

const api = vi.hoisted(() => ({ listAnomalies: vi.fn() }))
const clipboard = vi.hoisted(() => ({ copyText: vi.fn(async () => true) }))
vi.mock('../lib/api.js', () => ({ api, isReplicaMode: () => false }))
vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: () => () => {} }))
vi.mock('../lib/clipboard.js', () => clipboard)

import Anomalies from './Anomalies.svelte'

const row = (id, detector, metric, details, over = {}) => ({
  id, severity: 'warning', state: 'open', summary: `anomaly ${id}`, detector, metric,
  observed: 265, expected: 199, deviation: 4.42, details,
  scope_kind: 'job', scope_id: 1, first_seen_at: '2026-01-01T00:00:00Z', last_seen_at: '2026-01-01T00:00:00Z',
  ...over,
})

const KNOWN = [
  ['size_drift', 'total_bytes', 'Backup size', 'Size'],
  ['size_drift', 'total_bytes_low', 'Backup size', 'Size'],
  ['duration_drift', 'duration_seconds', 'Backup duration', 'Duration'],
  ['db_dump_size_drop', 'db_dump_bytes', 'Database Dump size', 'Database Dump size'],
  ['capacity_trajectory', 'free_bytes_eta_days', 'Destination free space', 'Days until full'],
  ['capacity_trajectory', 'free_bytes_low', 'Destination free space', 'Free space'],
  ['reliability', 'failure_streak', 'Backup reliability', 'Failed runs in a row'],
  ['reliability', 'verify_outcome', 'Backup reliability', 'Verification result'],
  ['restore_drill_failed', 'restore_drill', 'Restore Drill', 'Failed Database Dumps'],
]

async function renderRows(rows) {
  api.listAnomalies.mockResolvedValueOnce({ anomalies: rows, next_cursor: '' })
  const view = render(Anomalies)
  await screen.findByLabelText(`Select anomaly ${rows[0].id}`)
  return view
}

describe('Anomalies reason line', () => {
  it('names the rule and threshold under the summary', async () => {
    const details = JSON.stringify({ rule: 'mad_z', z_score: 7.42, growth_factor: 1.11, window_size: 20, k: 3.5, sensitivity: 'balanced' })
    await renderRows([row(1, 'duration_drift', 'duration_seconds', details, { severity: 'critical' })])
    expect(screen.getByText('Critical: 7.42× the usual variation for this job (Critical starts at 7×).')).toBeTruthy()
  })
})

describe('Anomalies plain labels', () => {
  it('shows no detector or metric code as visible text', async () => {
    const rows = KNOWN.map(([det, metric], i) => row(i + 1, det, metric, '{}'))
    const { container } = await renderRows(rows)

    for (const [i, [det, metric, detLabel, metricLabelText]] of KNOWN.entries()) {
      const heading = screen.getAllByRole('heading', { level: 2 })[i]
      expect(within(heading).getByText(detLabel)).toBeTruthy()
      await fireEvent.click(within(heading).getByRole('button'))
      const panel = container.querySelector(`#anomaly-detail-${i + 1}`)
      expect(within(panel).getByText(metricLabelText)).toBeTruthy()
      // Codes are snake_case; "reliability" is also a word of its label.
      for (const code of [det, metric].filter((c) => c.includes('_'))) {
        expect(container.textContent).not.toContain(code)
      }
    }
  })
})

describe('Anomalies detail panel', () => {
  it('lists labelled fields instead of raw JSON and copies the unchanged details', async () => {
    const details = '{"z_score":4.42,"growth_factor":1.33,"window_size":20,"rule":"mad_z","k":3.5,"sensitivity":"balanced"}'
    const { container } = await renderRows([row(1, 'duration_drift', 'duration_seconds', details)])
    await fireEvent.click(screen.getByRole('button', { name: /^anomaly 1 / }))

    const panel = container.querySelector('#anomaly-detail-1')
    expect(panel.querySelector('pre')).toBeNull()
    const terms = [...panel.querySelectorAll('dt')].map((el) => el.textContent.trim())
    expect(terms).toEqual(['Measured', 'Observed', 'Usual (median of the last 20 runs)', 'Change', 'Variation score', 'Runs compared'])
    expect(within(panel).getByText('+33%')).toBeTruthy()
    expect(within(panel).getByText('4.42 (Warning above 3.5, Critical at 7)')).toBeTruthy()

    await fireEvent.click(within(panel).getByRole('button', { name: 'Copy raw JSON' }))
    expect(clipboard.copyText).toHaveBeenCalledWith(details)
    expect(await screen.findByText('Raw details copied')).toBeTruthy()
  })

  it.each([
    ['resolved', 'Job deleted', 'Resolved because'],
    ['acknowledged', 'Known growth', 'Ack reason'],
  ])('labels why a %s anomaly was closed (#989)', async (state, reason, label) => {
    const { container } = await renderRows([row(1, 'size_drift', 'total_bytes', '', { state, ack_reason: reason })])
    await fireEvent.click(screen.getByRole('button', { name: /^anomaly 1 / }))
    const term = within(container.querySelector('#anomaly-detail-1')).getByText(label)
    expect(term.nextElementSibling.textContent).toBe(reason)
  })

  it('says when copying failed and leaves the button out without details', async () => {
    clipboard.copyText.mockResolvedValueOnce(false)
    const { container } = await renderRows([
      row(1, 'size_drift', 'total_bytes', '{"z_score":1}'),
      row(2, 'reliability', 'failure_streak', '', { expected: null }),
    ])
    await fireEvent.click(screen.getByRole('button', { name: /^anomaly 1 / }))
    await fireEvent.click(within(container.querySelector('#anomaly-detail-1')).getByRole('button', { name: 'Copy raw JSON' }))
    expect(await screen.findByText("Couldn't copy the raw details")).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: /^anomaly 2 / }))
    expect(within(container.querySelector('#anomaly-detail-2')).queryByRole('button', { name: 'Copy raw JSON' })).toBeNull()
  })
})

describe('Anomalies actions legend', () => {
  it('explains Dismiss and Mark expected without selecting a row', async () => {
    await renderRows([row(1, 'size_drift', 'total_bytes', '{}')])
    const legend = screen.getByTestId('anomaly-actions-legend')
    expect(legend.textContent.replace(/\s+/g, ' ').trim())
      .toBe('Dismiss clears this alert once. Mark expected teaches Vault this level is normal, so similar runs aren\'t flagged.')
  })

  it('titles each row button with what it does and keeps the #608 names', async () => {
    await renderRows([row(1, 'size_drift', 'total_bytes', '{}')])
    const dismiss = screen.getByRole('button', { name: 'Dismiss: anomaly 1 (Job #1)' })
    const expected = screen.getByRole('button', { name: 'Expected: anomaly 1 (Job #1)' })
    expect(dismiss.getAttribute('title')).toBe('Dismiss: clear this alert once')
    expect(expected.getAttribute('title')).toBe("Mark expected: don't flag runs like this again")
  })
})
