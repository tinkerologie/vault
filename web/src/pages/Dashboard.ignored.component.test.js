// Dashboard Protection panel: inline Ignore, collapsed Ignored (N), 100% reach, and neutral 0% state (#834).
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte'

const replicaState = vi.hoisted(() => ({ value: false }))

const api = vi.hoisted(() => ({
  health: vi.fn(async () => ({ status: 'ok', version: '2026.12.01' })),
  listJobs: vi.fn(async () => [{ id: 1, name: 'Nightly', enabled: true, storage_dest_id: 1 }]),
  listStorage: vi.fn(async () => [{ id: 1, name: 'Local', last_health_check_status: 'ok', breaker_state: 'closed' }]),
  listContainers: vi.fn(async () => ({ available: true, items: [{ name: 'plex' }, { name: 'gluetun' }] })),
  listVMs: vi.fn(async () => ({ available: true, items: [] })),
  listFolders: vi.fn(async () => ({ available: true, items: [] })),
  getNextRuns: vi.fn(async () => ({})),
  getHealthSummary: vi.fn(),
  addIgnoredItem: vi.fn(async (item_type, item_name) => ({ item_type, item_name, created_at: '2026-12-16T00:00:00Z' })),
  removeIgnoredItem: vi.fn(async () => ({ deleted: true })),
  listReplicationSources: vi.fn(async () => []),
  getSettings: vi.fn(async () => ({})),
  getRecentRuns: vi.fn(async () => [{ id: 10, job_id: 1, status: 'completed', run_type: 'backup', started_at: '2026-12-01T02:00:00Z', size_bytes: 100 }]),
  getRunnerStatus: vi.fn(async () => ({ active: false, queue: [] })),
  listRetentionPreview: vi.fn(async () => ({ jobs: [] })),
  listActivity: vi.fn(async () => []),
  getHistoryTrend: vi.fn(async () => []),
}))

vi.mock('../lib/api.js', () => ({
  api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }),
  isReplicaMode: () => replicaState.value,
}))

vi.mock('../lib/ws.svelte.js', () => ({
  onWsMessage: () => () => {},
}))

vi.mock('../lib/router.svelte.js', () => ({
  navigate: vi.fn(),
}))

import Dashboard from './Dashboard.svelte'

const baseSummary = (overrides = {}) => ({
  health_score: 100,
  protected_items: 1,
  total_items: 1,
  protected_keys: ['container:plex'],
  out_of_date_keys: [],
  pending_keys: [],
  ignored_keys: [],
  recent_success: 1,
  recent_failed: 0,
  recent_partial: 0,
  recent_skipped: 0,
  recent_cancelled: 0,
  last_success_at: '2026-12-01T02:00:00Z',
  ...overrides,
})

describe('Dashboard Ignored Items (#834)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.getHealthSummary.mockReset()
    localStorage.clear()
    replicaState.value = false
    api.listContainers.mockResolvedValue({ available: true, items: [{ name: 'plex' }, { name: 'gluetun' }] })
    api.listVMs.mockResolvedValue({ available: true, items: [] })
    api.listFolders.mockResolvedValue({ available: true, items: [] })
    globalThis.ResizeObserver = class {
      observe() {}
      unobserve() {}
      disconnect() {}
    }
    if (!Element.prototype.animate) {
      Element.prototype.animate = () => ({ cancel() {}, finish() {}, onfinish: null })
    }
  })

  afterEach(() => {
    delete globalThis.ResizeObserver
  })

  it('ignores an unprotected container inline, reaches 100%, and allows un-ignoring from the collapsed Ignored section', async () => {
    api.getHealthSummary
      .mockResolvedValueOnce(baseSummary({ ignored_keys: [] }))
      .mockResolvedValueOnce(baseSummary({ ignored_keys: ['container:gluetun'] }))
      .mockResolvedValueOnce(baseSummary({ ignored_keys: [] }))

    render(Dashboard)

    // Unprotected container has an inline Ignore button; protected container does not.
    const ignoreBtn = await screen.findByRole('button', { name: 'Ignore gluetun' })
    expect(screen.queryByRole('button', { name: 'Ignore plex' })).toBeNull()

    await fireEvent.click(ignoreBtn)
    await waitFor(() => expect(api.addIgnoredItem).toHaveBeenCalledWith('container', 'gluetun'))

    // Now 1/1 protected · 100%, and Protection panel collapses by default.
    expect(await screen.findByText(/1\/1 protected · 100%/)).toBeTruthy()
    const showItemsBtn = screen.getByRole('button', { name: /Show items/ })
    expect(showItemsBtn.getAttribute('aria-expanded')).toBe('false')

    // Expand Protection panel -> Ignored (1) starts collapsed.
    await fireEvent.click(showItemsBtn)
    const ignoredToggle = await screen.findByRole('button', { name: /Ignored \(1\)/ })
    expect(ignoredToggle.getAttribute('aria-expanded')).toBe('false')
    expect(screen.queryByRole('button', { name: 'Un-ignore gluetun' })).toBeNull()

    // Expand Ignored (1) -> click Un-ignore.
    await fireEvent.click(ignoredToggle)
    const unignoreBtn = await screen.findByRole('button', { name: 'Un-ignore gluetun' })
    await fireEvent.click(unignoreBtn)

    await waitFor(() => expect(api.removeIgnoredItem).toHaveBeenCalledWith('container', 'gluetun'))
    expect(await screen.findByRole('button', { name: 'Ignore gluetun' })).toBeTruthy()
  })

  it('does not offer Ignore on pending, out-of-date, or flash items', async () => {
    api.listContainers.mockResolvedValue({ available: true, items: [{ name: 'plex' }, { name: 'grafana' }] })
    api.listVMs.mockResolvedValue({ available: true, items: [{ name: 'win11' }] })
    api.listFolders.mockResolvedValue({ available: true, items: [{ name: 'Flash Drive', settings: { preset: 'flash' } }] })
    api.getHealthSummary.mockResolvedValue(baseSummary({
      protected_keys: ['container:plex', 'container:grafana'],
      out_of_date_keys: ['container:grafana'],
      pending_keys: ['vm:win11'],
      ignored_keys: [],
    }))

    render(Dashboard)

    await screen.findByText('Needs protection')
    expect(screen.queryByRole('button', { name: 'Ignore plex' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Ignore grafana' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Ignore win11' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Ignore Flash Drive' })).toBeNull()
  })

  it('shows neutral 0% "No tracked workloads" state when all discovered workloads are ignored', async () => {
    api.listContainers.mockResolvedValue({ available: true, items: [{ name: 'gluetun' }] })
    api.getHealthSummary.mockResolvedValue(baseSummary({
      protected_items: 0,
      total_items: 0,
      protected_keys: [],
      ignored_keys: ['container:gluetun'],
    }))

    render(Dashboard)

    expect(await screen.findByText(/No tracked workloads · 0%/)).toBeTruthy()
    expect(screen.queryByText(/All items protected/)).toBeNull()
    // Panel collapses by default in the neutral state and still exposes Ignored (1).
    const showItemsBtn = screen.getByRole('button', { name: /Show items/ })
    expect(showItemsBtn.getAttribute('aria-expanded')).toBe('false')
    await fireEvent.click(showItemsBtn)
    expect(await screen.findByRole('button', { name: /Ignored \(1\)/ })).toBeTruthy()
  })

  it('hides Ignore and Un-ignore controls in replica mode', async () => {
    replicaState.value = true
    api.listContainers.mockResolvedValue({ available: true, items: [{ name: 'gluetun' }, { name: 'sabnzbd' }] })
    api.getHealthSummary.mockResolvedValue(baseSummary({
      protected_items: 0,
      total_items: 0,
      protected_keys: [],
      ignored_keys: ['container:gluetun'],
    }))

    render(Dashboard)

    await screen.findByText('Needs protection')
    expect(screen.queryByRole('button', { name: 'Ignore sabnzbd' })).toBeNull()
    const ignoredToggle = await screen.findByRole('button', { name: /Ignored \(1\)/ })
    await fireEvent.click(ignoredToggle)
    expect(screen.queryByRole('button', { name: 'Un-ignore gluetun' })).toBeNull()
  })

  describe('Ignored Items not on this server (#929)', () => {
    it('names the Ignored Item that discovery no longer lists and links to Settings', async () => {
      api.getHealthSummary.mockResolvedValue(baseSummary({ ignored_keys: ['container:gluetun', 'container:old-removed-container'] }))

      render(Dashboard)

      expect(await screen.findByText('1 ignored on this server · 1 more not found')).toBeTruthy()
      await fireEvent.click(screen.getByRole('button', { name: /Show items/ }))
      expect(await screen.findByRole('button', { name: /Ignored \(1\)/ })).toBeTruthy()
      const section = document.querySelector('[data-ignored-section]')
      expect(section.textContent).toContain('1 more Ignored Item is not found on this server.')
      const link = screen.getByRole('link', { name: /Settings → Ignored Items/ })
      expect(link.getAttribute('href')).toBe('#/settings/general')
    })

    it('still points to Settings when every Ignored Item is gone', async () => {
      api.getHealthSummary.mockResolvedValue(baseSummary({ ignored_keys: ['container:old-a', 'vm:old-vm'] }))

      render(Dashboard)

      expect(await screen.findByText('2 ignored, not found on this server')).toBeTruthy()
      const section = await waitFor(() => {
        const el = document.querySelector('[data-ignored-section]')
        if (!el) throw new Error('no ignored section')
        return el
      })
      expect(section.textContent).toContain('2 more Ignored Items are not found on this server.')
      expect(screen.queryByRole('button', { name: /Ignored \(/ })).toBeNull()
    })

    it('keeps the plain count when discovery failed', async () => {
      api.listContainers.mockResolvedValue({ available: false, items: [] })
      api.getHealthSummary.mockResolvedValue(baseSummary({ ignored_keys: ['container:old-removed-container'] }))

      render(Dashboard)

      await screen.findByText(/1\/1 protected/)
      expect(screen.queryByText(/not found/)).toBeNull()
    })
  })
})
