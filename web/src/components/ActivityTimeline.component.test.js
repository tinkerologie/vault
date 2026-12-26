// Recent Activity rows (#920): the job name gets the first line, the time goes
// to the meta line.
import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import ActivityTimeline from './ActivityTimeline.svelte'
import { formatClockTime, formatDate } from '../lib/utils.js'

const HOUR = 3_600_000
const startedAt = new Date(Date.now() - HOUR)
const RUN = {
  id: 1, jobName: 'Daily Containers', status: 'completed',
  started_at: startedAt.toISOString(),
  completed_at: new Date(startedAt.getTime() + 600_000).toISOString(),
  size_bytes: 2048,
}

describe('ActivityTimeline', () => {
  it('keeps only the name and status on the first line', () => {
    render(ActivityTimeline, { runs: [RUN] })
    const name = screen.getByText('Daily Containers')
    const firstLine = name.closest('[data-run-head]')
    expect(firstLine.textContent.replace(/\s+/g, ' ').trim()).toBe('Daily Containers Completed')
  })

  it('shows the time in the meta line, with the full date in its title', () => {
    render(ActivityTimeline, { runs: [RUN] })
    const meta = document.querySelector('[data-run-meta]')
    const time = meta.querySelector('time')
    expect(time.textContent).toBe(formatClockTime(startedAt.getHours(), startedAt.getMinutes()))
    expect(time.getAttribute('title')).toBe(formatDate(RUN.started_at))
    expect(time.getAttribute('datetime')).toBe(RUN.started_at)
    expect(meta.textContent).toContain('10m')
  })

  it('leaves the day to the group header', () => {
    render(ActivityTimeline, { runs: [RUN] })
    const time = document.querySelector('[data-run-meta] time')
    expect(time.textContent).not.toMatch(String(startedAt.getFullYear()))
  })

  it('shows a dash for a run with an unreadable start time', () => {
    render(ActivityTimeline, { runs: [{ ...RUN, started_at: 'not a date' }] })
    expect(document.querySelector('[data-run-meta] time').textContent).toBe('–')
  })

  it('names a few items of a large run, failed ones first, and links to the rest (#1031)', () => {
    const items = Array.from({ length: 150 }, (_, i) => ({ name: `app-${i}`, status: i === 140 ? 'failed' : 'ok' }))
    render(ActivityTimeline, { runs: [{ ...RUN, log: JSON.stringify(items) }] })
    expect(screen.getAllByText(/^app-\d+$/).map((el) => el.textContent?.trim())).toEqual(['app-140', 'app-0', 'app-1', 'app-2', 'app-3', 'app-4'])
    expect(screen.getByRole('link', { name: '+144 more' }).getAttribute('href')).toBe('#/history?run=1')
  })

  it('counts the failed items it leaves out', () => {
    render(ActivityTimeline, { runs: [{ ...RUN, log: JSON.stringify(Array.from({ length: 9 }, (_, i) => ({ name: `app-${i}`, status: 'failed' }))) }] })
    expect(screen.getByRole('link', { name: '+3 more, 3 failed' })).toBeTruthy()
  })

  it('shows the empty state without runs', () => {
    render(ActivityTimeline, { runs: [] })
    expect(screen.getByText('No recent activity')).toBeTruthy()
  })
})
