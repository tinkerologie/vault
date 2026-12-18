// Anomalies rows show the severity as a word, not a "⚠ 1" count pill, and an
// open anomaly's state pill is neutral rather than red on every row (#884).
import { describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'

const api = vi.hoisted(() => ({ listAnomalies: vi.fn() }))
vi.mock('../lib/api.js', () => ({ api, isReplicaMode: () => false }))
vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: () => () => {} }))

import Anomalies from './Anomalies.svelte'

const row = (id, severity) => ({
  id, severity, state: 'open', summary: `anomaly ${id}`, detector: 'test',
  scope_kind: 'job', scope_id: 1, first_seen_at: '2026-01-01T00:00:00Z', last_seen_at: '2026-01-01T00:00:00Z',
})

describe('Anomalies severity column', () => {
  it('labels each row Critical, Warning or Info instead of a count', async () => {
    api.listAnomalies.mockResolvedValueOnce({
      anomalies: [row(3, 'critical'), row(2, 'warning'), row(1, 'info')], next_cursor: '',
    })
    const { container } = render(Anomalies)
    await screen.findByLabelText('Select anomaly 3')

    // Each row renders the badge twice: in the Severity column (sm and up) and
    // in the phone meta line. CSS shows one; both must carry the word.
    const rows = [3, 2, 1].map((id) => screen.getByLabelText(`Select anomaly ${id}`).closest('div'))
    const labels = rows.map((r) => [...r.querySelectorAll('[data-severity]')].map((b) => b.textContent.trim()))
    expect(labels).toEqual([['Critical', 'Critical'], ['Warning', 'Warning'], ['Info', 'Info']])
    // The count pill named itself "1 critical anomaly"; it must be gone from rows.
    expect(container.querySelector('[aria-label$="anomaly"]')).toBeNull()
  })

  it('draws the Open state pill in a neutral tone', async () => {
    api.listAnomalies.mockResolvedValueOnce({ anomalies: [row(1, 'critical')], next_cursor: '' })
    render(Anomalies)
    await screen.findByLabelText('Select anomaly 1')
    for (const pill of screen.getAllByText('Open', { selector: 'span' })) {
      expect(pill.className).not.toMatch(/danger/)
      expect(pill.className).toMatch(/bg-surface-4/)
    }
  })
})
