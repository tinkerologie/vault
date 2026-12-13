// Disaster Recovery: Setup Readiness Checklist (#789).
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'

const nav = vi.hoisted(() => ({ subpath: '' }))
vi.mock('../lib/router.svelte.js', () => ({ getSubpath: () => nav.subpath, navigate: vi.fn(), onBeforeLeave: () => () => {} }))

let replica = false
vi.mock('../lib/api.js', () => ({
  isReplicaMode: () => replica,
  api: {
    getRecoveryPlan: vi.fn(async () => ({ server_info: { vault_version: 'test' }, steps: [], warnings: [] })),
    listContainers: vi.fn(async () => ({ items: [], available: true })),
    listVMs: vi.fn(async () => ({ items: [], available: true })),
    listFolders: vi.fn(async () => ({ items: [], available: true })),
    getSettings: vi.fn(async () => ({})),
    getHealthSummary: vi.fn(),
    updateSettings: vi.fn(async () => ({})),
    acknowledgeServerKey: vi.fn(),
    exportRecoveryKit: vi.fn(async () => ({ blob: new Blob(['PK']), filename: 'kit.zip' })),
  },
}))

import Recovery from './Recovery.svelte'
import { api } from '../lib/api.js'

const IDS = ['first_clean_backup', 'offsite_copy', 'alerts', 'recovery_key', 'dr_kit']

function summary(done, extra = {}) {
  const steps = IDS.map((id) => ({ id, title: `Title ${id}`, description: 'd', href: '/jobs', action: `Fix ${id}`, complete: done.includes(id) }))
  return {
    server_key_at_risk: !done.includes('recovery_key'),
    setup_checklist: {
      steps, completed_steps: done.length, total_steps: steps.length, all_complete: done.length === steps.length,
      completed_at: null, dismissed: false, collapsed: false, ...extra,
    },
  }
}

const stepState = (id) => document.querySelector(`[data-step="${id}"]`)?.getAttribute('data-complete')

beforeEach(() => {
  replica = false
  nav.subpath = ''
  vi.clearAllMocks()
  api.getSettings.mockResolvedValue({})
  URL.createObjectURL = vi.fn(() => 'blob:kit')
  URL.revokeObjectURL = vi.fn()
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
  Element.prototype.scrollIntoView = vi.fn()
})
afterEach(() => vi.restoreAllMocks())

describe('Disaster Recovery Setup Readiness Checklist (#789)', () => {
  it('can be viewed anytime, even after the Dashboard collapsed it', async () => {
    api.getHealthSummary.mockResolvedValue(summary(IDS, { completed_at: '2026-12-01T10:00:00Z', collapsed: true }))
    render(Recovery)
    const section = (await screen.findByRole('heading', { name: 'Setup Readiness Checklist' })).closest('section')
    await fireEvent.click(within(section).getByRole('button', { name: /View checklist/ }))
    expect(within(section).getAllByRole('listitem')).toHaveLength(5)
  })

  it('exporting the kit with vault.key completes the recovery key and kit steps together', async () => {
    api.getHealthSummary.mockResolvedValue(summary(['first_clean_backup']))
    nav.subpath = 'setup-checklist'
    render(Recovery)
    await screen.findByRole('heading', { name: 'Setup Readiness Checklist' })
    expect(stepState('recovery_key')).toBe('false')
    expect(stepState('dr_kit')).toBe('false')

    api.getHealthSummary.mockResolvedValue(summary(['first_clean_backup', 'recovery_key', 'dr_kit']))
    api.getSettings.mockResolvedValue({ dr_kit_exported_at: new Date().toISOString() })
    await fireEvent.click(screen.getByRole('button', { name: 'Export Disaster Recovery Kit' }))
    const dialog = await screen.findByRole('dialog', { name: 'Export Disaster Recovery Kit' })
    await fireEvent.click(within(dialog).getByRole('checkbox', { name: 'Include vault.key' }))
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Export kit' }))

    await waitFor(() => expect(stepState('dr_kit')).toBe('true'))
    expect(stepState('recovery_key')).toBe('true')
    expect(screen.getByText('3 of 5 complete')).toBeTruthy()
  })

  it('opens and scrolls to the checklist from its link', async () => {
    api.getHealthSummary.mockResolvedValue(summary([]))
    nav.subpath = 'setup-checklist'
    render(Recovery)
    await screen.findByRole('heading', { name: 'Setup Readiness Checklist' })
    expect(document.querySelectorAll('[data-step]')).toHaveLength(5)
    await waitFor(() => expect(Element.prototype.scrollIntoView).toHaveBeenCalled())
    expect(Element.prototype.scrollIntoView.mock.contexts[0].id).toBe('setup-checklist')
  })

  it('scrolls to the Disaster Recovery Kit from the kit step', async () => {
    api.getHealthSummary.mockResolvedValue(summary([]))
    nav.subpath = 'dr-kit'
    render(Recovery)
    await waitFor(() => expect(Element.prototype.scrollIntoView).toHaveBeenCalled())
    expect(Element.prototype.scrollIntoView.mock.contexts[0].id).toBe('dr-kit')
    expect(document.querySelectorAll('[data-step]')).toHaveLength(0)
  })

  it('scrolls to the Restore Drills card from step 6 (#795)', async () => {
    api.getHealthSummary.mockResolvedValue(summary([]))
    nav.subpath = 'drills'
    render(Recovery)
    await waitFor(() => expect(Element.prototype.scrollIntoView).toHaveBeenCalled())
    expect(Element.prototype.scrollIntoView.mock.contexts[0].id).toBe('drills')
  })

  it('ignores an unknown sub-route', async () => {
    api.getHealthSummary.mockResolvedValue(summary([]))
    nav.subpath = 'elsewhere'
    render(Recovery)
    await screen.findByRole('heading', { name: 'Setup Readiness Checklist' })
    expect(Element.prototype.scrollIntoView).not.toHaveBeenCalled()
  })

  it('shows a hidden, unfinished checklist on the Dashboard again', async () => {
    api.getHealthSummary
      .mockResolvedValueOnce(summary([], { dismissed: true, collapsed: true }))
      .mockResolvedValue(summary([]))
    render(Recovery)
    await fireEvent.click(await screen.findByRole('button', { name: 'Show on the Dashboard again' }))
    expect(api.updateSettings).toHaveBeenCalledWith({ setup_checklist_dismissed: 'false' })
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Show on the Dashboard again' })).toBeNull())
  })

  it('is not shown on a read-only replica', async () => {
    replica = true
    api.getHealthSummary.mockResolvedValue(summary([]))
    render(Recovery)
    await screen.findByText('Recovery Readiness')
    expect(screen.queryByRole('heading', { name: 'Setup Readiness Checklist' })).toBeNull()
  })
})
