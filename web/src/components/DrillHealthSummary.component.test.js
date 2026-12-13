// Dashboard: compact Restore Drill counts from the health summary (#795).
import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import DrillHealthSummary from './DrillHealthSummary.svelte'

const recent = new Date(Date.now() - 2 * 3600_000).toISOString()

describe('DrillHealthSummary', () => {
  it('renders nothing before any drill', () => {
    const { container } = render(DrillHealthSummary, { summary: { drills_passing: 0, drills_failing: 0, last_drill_at: null } })
    expect(container.textContent.trim()).toBe('')
    render(DrillHealthSummary, { summary: null })
  })

  it('reports failing drills in words with a link to the drills card', () => {
    render(DrillHealthSummary, { summary: { drills_passing: 3, drills_failing: 1, last_drill_at: recent } })
    const region = screen.getByRole('region', { name: 'Restore Drills' })
    expect(region.textContent).toMatch(/1 Database Dump failing its latest Restore Drill/)
    expect(region.textContent).toMatch(/3 passing/)
    expect(region.textContent).toMatch(/Last drill 2h ago/)
    expect(screen.getByRole('link', { name: 'View Restore Drills' }).getAttribute('href')).toBe('#/recovery/drills')
  })

  it('reports passing drills quietly', () => {
    render(DrillHealthSummary, { summary: { drills_passing: 2, drills_failing: 0, last_drill_at: recent } })
    const region = screen.getByRole('region', { name: 'Restore Drills' })
    expect(region.textContent).toMatch(/2 Database Dumps proven restorable/)
    expect(region.textContent).not.toMatch(/failing/)
  })
})
