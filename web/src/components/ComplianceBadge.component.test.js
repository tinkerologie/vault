// 3-2-1 header (#529): the goal and dismiss buttons are siblings of the expand
// toggle, so activating them can't also toggle, and nothing nests inside a control.
import { describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import { fireEvent } from '@testing-library/dom'
import { tick } from 'svelte'
import ComplianceBadge from './ComplianceBadge.svelte'

const props = () => ({
  storage: [{ id: 1, type: 'local' }],
  jobs: [{ id: 1, enabled: true, storage_dest_id: 1 }],
  ondismiss: vi.fn(),
  onGoalChange: vi.fn(),
})

const toggle = () => screen.getByRole('button', { name: /3-2-1 Backup Rule/, expanded: false })

describe('ComplianceBadge header', () => {
  it('toggles the details from a native button with aria-expanded', async () => {
    render(ComplianceBadge, props())
    const button = toggle()
    expect(button.tagName).toBe('BUTTON')
    await fireEvent.click(button)
    await tick()
    expect(button.getAttribute('aria-expanded')).toBe('true')
    expect(screen.getByText(/^Goal:/)).toBeTruthy()
  })

  it('keeps the title in a heading', () => {
    render(ComplianceBadge, props())
    expect(screen.getByRole('heading', { name: /3-2-1 Backup Rule/ })).toBeTruthy()
  })

  it('nests no control inside the toggle', () => {
    render(ComplianceBadge, props())
    expect(toggle().querySelector('button, a, input, select, [role="button"]')).toBeNull()
  })

  it('choosing a goal changes the goal without toggling', async () => {
    const p = props()
    render(ComplianceBadge, p)
    const button = toggle()
    await fireEvent.click(screen.getByRole('button', { name: 'Full 3-2-1', hidden: true }))
    expect(p.onGoalChange).toHaveBeenCalledWith('full')
    expect(button.getAttribute('aria-expanded')).toBe('false')
  })

  it('dismissing does not toggle', async () => {
    const p = props()
    render(ComplianceBadge, p)
    const button = toggle()
    await fireEvent.click(screen.getByRole('button', { name: 'Hide 3-2-1 Backup Rule' }))
    expect(p.ondismiss).toHaveBeenCalledOnce()
    expect(button.getAttribute('aria-expanded')).toBe('false')
  })

  it('omits goal and dismiss controls without their callbacks', () => {
    render(ComplianceBadge, { storage: [], jobs: [] })
    expect(screen.queryByRole('group', { name: 'Backup goal', hidden: true })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Hide 3-2-1 Backup Rule' })).toBeNull()
  })
})

// 3-2-1 as a calm progress card (#885, #527): with no chosen goal it measures the
// full rule, and it never reads "Met" while protection is unknown, zero, failing
// or on unhealthy storage.
describe('ComplianceBadge progress states', () => {
  const FULL = {
    storage: [{ id: 1, type: 'local' }, { id: 2, type: 's3', offsite: true }, { id: 3, type: 'sftp', offsite: true }],
    jobs: [1, 2, 3].map((id) => ({ id, enabled: true, storage_dest_id: id })),
  }
  const expand = async () => {
    const button = screen.getByRole('button', { name: /^3-2-1 Backup Rule/ })
    await fireEvent.click(button)
    await tick()
    return button
  }

  it('measures a local-only setup against the full rule', async () => {
    render(ComplianceBadge, { ...props(), protectedCount: 3 })
    const button = await expand()
    expect(button.textContent).toContain('0/3 · no offsite copy')
    expect(button.textContent).not.toContain('Met')
    expect(screen.getByText(/^Goal:/).textContent).toContain('Full 3-2-1')
    expect(screen.getByText('To reach this goal:')).toBeTruthy()
    for (const b of screen.getAllByRole('button', { name: 'Full 3-2-1' })) expect(b.getAttribute('aria-pressed')).toBe('true')
  })

  it('shows partial progress toward the full rule', async () => {
    const dests = [1, 2, 3, 4].map((id) => ({ id, type: 'local' }))
    render(ComplianceBadge, { ...props(), storage: dests, jobs: dests.map((d) => ({ id: d.id, enabled: true, storage_dest_id: d.id })), protectedCount: 7 })
    expect((await expand()).textContent).toContain('1/3 · no offsite copy')
  })

  it('reads Unknown, not Met, when protection is unknown', async () => {
    render(ComplianceBadge, { ...props(), ...FULL, protectedCount: null })
    const button = await expand()
    expect(button.textContent).toContain('Unknown')
    expect(button.textContent).not.toContain('Met')
    expect(screen.getByText(/can't confirm this goal/)).toBeTruthy()
    expect(screen.queryByText(/goal is met\./)).toBeNull()
  })

  it('reads "Configured — no backups yet" when nothing is protected', async () => {
    render(ComplianceBadge, { ...props(), ...FULL, protectedCount: 0 })
    const button = await expand()
    expect(button.textContent).toContain('Configured — no backups yet')
    expect(button.textContent).not.toContain('Met')
    expect(screen.getByText('Configured, but no items are backed up yet. This goal is met once a backup completes.')).toBeTruthy()
  })

  it('is not Met while recent backup runs fail', async () => {
    render(ComplianceBadge, { ...props(), ...FULL, protectedCount: 7, failingRuns: 2 })
    const button = await expand()
    expect(button.textContent).toContain('Configured — backups failing')
    expect(screen.getByText(/2 recent backup runs failed/)).toBeTruthy()
    expect(screen.queryByText(/goal is met\./)).toBeNull()
  })

  it('is not Met while a destination is unhealthy', async () => {
    render(ComplianceBadge, { ...props(), ...FULL, protectedCount: 7, unhealthyDestinations: 1 })
    const button = await expand()
    expect(button.textContent).toContain('Configured — storage unhealthy')
    expect(screen.getByText(/1 storage destination is unhealthy/)).toBeTruthy()
  })

  it('reads Met with the full rule met and healthy data, in neutral tones', async () => {
    const { container } = render(ComplianceBadge, { ...props(), ...FULL, protectedCount: 7, failingRuns: 0, unhealthyDestinations: 0 })
    const button = await expand()
    expect(button.textContent).toContain('Met')
    expect(screen.getByText(/Full 3-2-1 goal is met\./)).toBeTruthy()
    // A calm card under the status banner: no competing green or red verdict.
    expect(container.innerHTML).not.toMatch(/\b(?:bg|text|border)-(?:success|danger|warning)\b/)
  })

  it('honours an explicitly chosen goal', async () => {
    render(ComplianceBadge, { ...props(), goalSetting: 'local', protectedCount: 3 })
    const button = await expand()
    expect(button.textContent).toContain('Met')
    expect(screen.getByText(/Local only goal is met\./)).toBeTruthy()
    expect(screen.getByText(/^Goal:/).textContent).not.toContain('default')
    for (const b of screen.getAllByRole('button', { name: 'Local only' })) expect(b.getAttribute('aria-pressed')).toBe('true')
  })

  it('saves the default full goal when it is chosen explicitly', async () => {
    const p = { ...props(), protectedCount: 3 }
    render(ComplianceBadge, p)
    await fireEvent.click(screen.getByRole('button', { name: 'Full 3-2-1', hidden: true }))
    expect(p.onGoalChange).toHaveBeenCalledWith('full')
  })

  it('does not save a goal that is already chosen', async () => {
    const p = { ...props(), goalSetting: 'local', protectedCount: 3 }
    render(ComplianceBadge, p)
    await fireEvent.click(screen.getByRole('button', { name: 'Local only', hidden: true }))
    expect(p.onGoalChange).not.toHaveBeenCalled()
  })
})
