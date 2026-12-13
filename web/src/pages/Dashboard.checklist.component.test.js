// Dashboard Setup Readiness Checklist (#789).
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import { fireEvent } from '@testing-library/dom'

const state = vi.hoisted(() => ({
  wsHandler: null,
}))

const api = vi.hoisted(() => ({
  health: vi.fn(async () => ({ status: 'ok', version: '2026.12.01' })),
  listJobs: vi.fn(async () => [{ id: 1, name: 'Nightly', enabled: true, storage_dest_id: 1 }]),
  listContainers: vi.fn(async () => ({ available: true, items: [] })),
  listVMs: vi.fn(async () => ({ available: true, items: [] })),
  listFolders: vi.fn(async () => ({ available: true, items: [] })),
  getNextRuns: vi.fn(async () => ({})),
  getHealthSummary: vi.fn(async () => ({
    health_score: 100,
    protected_items: 1,
    total_items: 1,
    protected_keys: ['folder:/mnt/user/data'],
    pending_keys: [],
    recent_success: 1,
    recent_failed: 0,
    recent_partial: 0,
    recent_skipped: 0,
    recent_cancelled: 0,
    last_success_at: '2026-12-01T02:00:00Z',
  })),
  listReplicationSources: vi.fn(async () => []),
  getSettings: vi.fn(async () => ({})),
  updateSettings: vi.fn(async () => ({})),
  listStorage: vi.fn(async () => [{ id: 1, name: 'Local', type: 'local', offsite: false }]),
  getJobHistory: vi.fn(async () => [{ id: 10, job_id: 1, status: 'completed', run_type: 'backup', started_at: '2026-12-01T02:00:00Z', size_bytes: 100 }]),
  getRunnerStatus: vi.fn(async () => ({ active: false, queue: [] })),
  listRetentionPreview: vi.fn(async () => ({ jobs: [] })),
  listActivity: vi.fn(async () => []),
  getHistoryTrend: vi.fn(async () => []),
}))

vi.mock('../lib/api.js', () => ({
  api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }),
  isReplicaMode: () => false,
}))

vi.mock('../lib/ws.svelte.js', () => ({
  onWsMessage: (cb) => {
    state.wsHandler = cb
    return () => { state.wsHandler = null }
  },
}))

vi.mock('../lib/router.svelte.js', () => ({
  navigate: vi.fn(),
}))

import Dashboard from './Dashboard.svelte'

const IDS = ['first_clean_backup', 'offsite_copy', 'alerts', 'recovery_key', 'dr_kit']

function withChecklist(done, extra = {}) {
  const steps = IDS.map((id) => ({ id, title: `Step ${id}`, description: 'd', href: '/jobs', action: `Fix ${id}`, complete: done.includes(id) }))
  return {
    health_score: 100, protected_items: 1, total_items: 1,
    protected_keys: ['folder:/mnt/user/data'], pending_keys: [],
    recent_success: 1, recent_failed: 0, recent_partial: 0, recent_skipped: 0, recent_cancelled: 0,
    last_success_at: '2026-12-01T02:00:00Z',
    setup_checklist: {
      steps, completed_steps: done.length, total_steps: steps.length, all_complete: done.length === steps.length,
      completed_at: null, dismissed: false, collapsed: false, ...extra,
    },
  }
}

// Customize appears only once the Dashboard has loaded jobs and storage.
const loaded = () => screen.findAllByRole('button', { name: /Customize/ })
const heading = () => screen.queryByRole('heading', { name: 'Setup Readiness Checklist' })

describe('Dashboard Setup Readiness Checklist (#789)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    globalThis.ResizeObserver = class {
      observe() {}
      unobserve() {}
      disconnect() {}
    }
  })

  afterEach(() => {
    delete globalThis.ResizeObserver
  })

  it('shows an unfinished checklist with each step as it completes', async () => {
    api.getHealthSummary.mockResolvedValue(withChecklist(['first_clean_backup', 'recovery_key']))
    render(Dashboard)
    expect(await screen.findByRole('heading', { name: 'Setup Readiness Checklist' })).toBeTruthy()
    expect(screen.getByText('2 of 5 complete')).toBeTruthy()
    expect(screen.getByRole('link', { name: /Fix offsite_copy/ })).toBeTruthy()
    expect(screen.queryByRole('link', { name: /Fix first_clean_backup/ })).toBeNull()
  })

  it('auto-collapses once every step is complete', async () => {
    api.getHealthSummary.mockResolvedValue(withChecklist(IDS, { completed_at: '2026-12-01T10:00:00Z', collapsed: true }))
    render(Dashboard)
    await loaded()
    expect(heading()).toBeNull()
  })

  it('stays collapsed after a later regression', async () => {
    api.getHealthSummary.mockResolvedValue(withChecklist(['first_clean_backup'], { completed_at: '2026-12-01T10:00:00Z', collapsed: true }))
    render(Dashboard)
    await loaded()
    expect(heading()).toBeNull()
  })

  it('Hide checklist dismisses it and removes the card', async () => {
    api.getHealthSummary
      .mockResolvedValueOnce(withChecklist([]))
      .mockResolvedValue(withChecklist([], { dismissed: true, collapsed: true }))
    render(Dashboard)
    await screen.findByRole('heading', { name: 'Setup Readiness Checklist' })
    await fireEvent.click(screen.getByRole('button', { name: 'Hide checklist' }))
    expect(api.updateSettings).toHaveBeenCalledWith({ setup_checklist_dismissed: 'true' })
    await vi.waitFor(() => expect(heading()).toBeNull())
  })

  it('reopens a completed checklist for step 6 and shows the drill counts (#795)', async () => {
    const summary = withChecklist(IDS, { completed_at: '2026-12-01T10:00:00Z', collapsed: false })
    summary.setup_checklist.steps.push({ id: 'first_restore_drill', title: 'First Restore Drill verified', description: 'd', href: '/recovery/drills', action: 'Run a Restore Drill', complete: false })
    summary.setup_checklist.total_steps = 6
    summary.setup_checklist.all_complete = false
    Object.assign(summary, { drills_passing: 1, drills_failing: 1, last_drill_at: '2026-12-01T05:00:00Z' })
    api.getHealthSummary.mockResolvedValue(summary)
    render(Dashboard)
    expect(await screen.findByRole('heading', { name: 'Setup Readiness Checklist' })).toBeTruthy()
    expect(screen.getByText('5 of 6 complete')).toBeTruthy()
    expect(screen.getByRole('link', { name: /Run a Restore Drill/ }).getAttribute('href')).toBe('#/recovery/drills')
    expect(screen.getByRole('region', { name: 'Restore Drills' }).textContent).toMatch(/1 Database Dump failing its latest Restore Drill/)
  })

  it('shows no drill counts on an installation without drills (#795)', async () => {
    api.getHealthSummary.mockResolvedValue({ ...withChecklist(IDS, { collapsed: true }), drills_passing: 0, drills_failing: 0, last_drill_at: null })
    render(Dashboard)
    await loaded()
    expect(screen.queryByRole('region', { name: 'Restore Drills' })).toBeNull()
  })

  it('stays hidden when the summary has no checklist', async () => {
    api.getHealthSummary.mockResolvedValue({ ...withChecklist([]), setup_checklist: undefined })
    render(Dashboard)
    await loaded()
    expect(heading()).toBeNull()
  })
})
