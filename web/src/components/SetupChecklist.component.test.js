// Setup Readiness Checklist card (#789).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/svelte'
import { fireEvent } from '@testing-library/dom'

const api = vi.hoisted(() => ({ updateSettings: vi.fn(async () => ({})) }))
vi.mock('../lib/api.js', () => ({ api }))

import SetupChecklist from './SetupChecklist.svelte'

const STEP_TEXT = {
  first_clean_backup: ['First clean Backup Run', '/jobs', 'Go to Jobs'],
  offsite_copy: ['Offsite copy configured', '/storage', 'Go to Storage'],
  alerts: ['Alerts configured', '/settings/notifications', 'Set up alerts'],
  recovery_key: ['Recovery key protected', '/settings/security', 'Protect the key'],
  dr_kit: ['Disaster Recovery Kit exported', '/recovery/dr-kit', 'Export the kit'],
}

function checklist(done = [], extra = {}) {
  const steps = Object.entries(STEP_TEXT).map(([id, [title, href, action]]) => ({
    id, title, href, action, description: `${title} description`, complete: done.includes(id),
  }))
  const completed = steps.filter((s) => s.complete).length
  return {
    steps, completed_steps: completed, total_steps: steps.length, all_complete: completed === steps.length,
    completed_at: null, dismissed: false, collapsed: false, ...extra,
  }
}

describe('SetupChecklist (#789)', () => {
  beforeEach(() => vi.clearAllMocks())

  it('shows progress and links only the steps still to do', () => {
    render(SetupChecklist, { checklist: checklist(['recovery_key', 'first_clean_backup']) })
    expect(screen.getByRole('heading', { name: 'Setup Readiness Checklist' })).toBeTruthy()
    expect(screen.getByText('2 of 5 complete')).toBeTruthy()
    const bar = screen.getByRole('progressbar', { name: 'Setup Readiness Checklist progress' })
    expect(bar.getAttribute('aria-valuenow')).toBe('2')
    expect(bar.getAttribute('aria-valuemax')).toBe('5')

    const items = screen.getAllByRole('listitem')
    expect(items).toHaveLength(5)
    // Status is text, never colour alone.
    expect(within(items[0]).getByText('Done')).toBeTruthy()
    expect(within(items[0]).queryByRole('link')).toBeNull()
    expect(within(items[1]).getByText('To do')).toBeTruthy()
    expect(within(items[1]).getByRole('link', { name: /Go to Storage/ }).getAttribute('href')).toBe('#/storage')
    expect(within(items[4]).getByRole('link', { name: /Export the kit/ }).getAttribute('href')).toBe('#/recovery/dr-kit')
  })

  it('renders any number of steps, so a sixth step needs no UI change', () => {
    const cl = checklist()
    cl.steps.push({ id: 'restore_drill', title: 'First Restore Drill verified', description: 'd', href: '/recovery', action: 'Run a drill', complete: false })
    cl.total_steps = 6
    render(SetupChecklist, { checklist: cl })
    expect(screen.getAllByRole('listitem')).toHaveLength(6)
    expect(screen.getByText('0 of 6 complete')).toBeTruthy()
  })

  it('collapses and expands its steps without hiding the card', async () => {
    render(SetupChecklist, { checklist: checklist() })
    const toggle = screen.getByRole('button', { name: /Collapse checklist/ })
    expect(toggle.getAttribute('aria-expanded')).toBe('true')
    await fireEvent.click(toggle)
    expect(screen.queryAllByRole('listitem')).toHaveLength(0)
    expect(screen.getByRole('button', { name: /Expand checklist/ }).getAttribute('aria-expanded')).toBe('false')
    expect(api.updateSettings).not.toHaveBeenCalled()
  })

  it('Hide checklist saves the dismissal and reports it', async () => {
    const onchange = vi.fn()
    render(SetupChecklist, { checklist: checklist(), onchange })
    await fireEvent.click(screen.getByRole('button', { name: 'Hide checklist' }))
    expect(api.updateSettings).toHaveBeenCalledWith({ setup_checklist_dismissed: 'true' })
    await vi.waitFor(() => expect(onchange).toHaveBeenCalled())
  })

  it('reports a failed save', async () => {
    api.updateSettings.mockRejectedValueOnce(new Error('nope'))
    render(SetupChecklist, { checklist: checklist() })
    await fireEvent.click(screen.getByRole('button', { name: 'Hide checklist' }))
    expect((await screen.findByRole('alert')).textContent).toContain('nope')
  })

  describe('on Disaster Recovery', () => {
    it('starts collapsed behind a View checklist button', async () => {
      render(SetupChecklist, { checklist: checklist(['dr_kit']), variant: 'recovery' })
      expect(screen.queryAllByRole('listitem')).toHaveLength(0)
      expect(screen.getByText('1 of 5 complete')).toBeTruthy()
      expect(screen.queryByRole('button', { name: 'Hide checklist' })).toBeNull()
      await fireEvent.click(screen.getByRole('button', { name: /View checklist/ }))
      expect(screen.getAllByRole('listitem')).toHaveLength(5)
    })

    it('opens straight away when asked to', () => {
      render(SetupChecklist, { checklist: checklist(), variant: 'recovery', open: true })
      expect(screen.getAllByRole('listitem')).toHaveLength(5)
    })

    it('offers to show a dismissed, unfinished checklist on the Dashboard again', async () => {
      const onchange = vi.fn()
      render(SetupChecklist, { checklist: checklist([], { dismissed: true, collapsed: true }), variant: 'recovery', onchange })
      await fireEvent.click(screen.getByRole('button', { name: 'Show on the Dashboard again' }))
      expect(api.updateSettings).toHaveBeenCalledWith({ setup_checklist_dismissed: 'false' })
      await vi.waitFor(() => expect(onchange).toHaveBeenCalled())
    })

    it('says when the checklist was completed and offers no Dashboard toggle', () => {
      const all = Object.keys(STEP_TEXT)
      render(SetupChecklist, { checklist: checklist(all, { completed_at: '2026-12-01T10:00:00Z', collapsed: true }), variant: 'recovery' })
      expect(screen.getByText(/All steps complete/)).toBeTruthy()
      expect(screen.queryByRole('button', { name: 'Show on the Dashboard again' })).toBeNull()
    })
  })
})
