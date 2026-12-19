// Disaster Recovery: Ignored Items excluded from unprotected warnings and shown in collapsed section (#834).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte'

const replicaState = vi.hoisted(() => ({ value: false }))

const api = vi.hoisted(() => ({
  getRecoveryPlan: vi.fn(async () => ({ steps: [], warnings: [], server_info: { vault_version: 'test' } })),
  listContainers: vi.fn(async () => ({ available: true, items: [{ name: 'plex' }, { name: 'gluetun' }] })),
  listVMs: vi.fn(async () => ({ available: true, items: [] })),
  listFolders: vi.fn(async () => ({ available: true, items: [] })),
  getSettings: vi.fn(async () => ({})),
  getHealthSummary: vi.fn(),
  removeIgnoredItem: vi.fn(async () => ({ deleted: true })),
}))

vi.mock('../lib/api.js', () => ({
  api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }),
  isReplicaMode: () => replicaState.value,
}))

import Recovery from './Recovery.svelte'

describe('Recovery Ignored Items (#834)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    replicaState.value = false
    api.listContainers.mockResolvedValue({ available: true, items: [{ name: 'plex' }, { name: 'gluetun' }] })
    api.listVMs.mockResolvedValue({ available: true, items: [] })
  })

  it('excludes ignored items from unprotected warnings and renders them in a collapsed Ignored (N) section with Un-ignore', async () => {
    api.getHealthSummary
      .mockResolvedValueOnce({
        total_items: 1,
        protected_items: 1,
        protected_keys: ['container:plex'],
        pending_keys: [],
        out_of_date_keys: [],
        ignored_keys: ['container:gluetun'],
      })
      .mockResolvedValueOnce({
        total_items: 1,
        protected_items: 1,
        protected_keys: ['container:plex'],
        pending_keys: [],
        out_of_date_keys: [],
        ignored_keys: [],
      })

    render(Recovery)

    // 100% readiness, no unprotected warning, no Unprotected Items section.
    expect(await screen.findByText('100%')).toBeTruthy()
    expect(screen.getByText('All items are protected and up to date.')).toBeTruthy()
    expect(screen.queryByText('Unprotected Items')).toBeNull()
    expect(screen.queryByRole('heading', { name: 'Before you need it' })).toBeNull()

    // Collapsed Ignored (1) section is present and starts collapsed.
    const toggle = screen.getByRole('button', { name: /Ignored \(1\)/ })
    expect(toggle.getAttribute('aria-expanded')).toBe('false')
    expect(screen.queryByText('gluetun')).toBeNull()

    // Expanding reveals gluetun and Un-ignore action.
    await fireEvent.click(toggle)
    expect(await screen.findByText('gluetun')).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: 'Un-ignore gluetun' }))

    await waitFor(() => expect(api.removeIgnoredItem).toHaveBeenCalledWith('container', 'gluetun'))
    expect(await screen.findByText('Unprotected Items')).toBeTruthy()
  })

  it('shows neutral 0% "No tracked workloads" when every discovered item is ignored', async () => {
    api.listContainers.mockResolvedValue({ available: true, items: [{ name: 'gluetun' }] })
    api.getHealthSummary.mockResolvedValue({
      total_items: 0,
      protected_items: 0,
      protected_keys: [],
      pending_keys: [],
      out_of_date_keys: [],
      ignored_keys: ['container:gluetun'],
    })

    render(Recovery)

    expect(await screen.findByText('0%')).toBeTruthy()
    expect(screen.getByText(/No tracked workloads/)).toBeTruthy()
    expect(screen.queryByText('100%')).toBeNull()
  })

  it('hides Un-ignore controls on a read-only replica', async () => {
    replicaState.value = true
    api.getHealthSummary.mockResolvedValue({
      total_items: 1,
      protected_items: 1,
      protected_keys: ['container:plex'],
      pending_keys: [],
      out_of_date_keys: [],
      ignored_keys: ['container:gluetun'],
    })

    render(Recovery)

    const toggle = await screen.findByRole('button', { name: /Ignored \(1\)/ })
    await fireEvent.click(toggle)
    expect(await screen.findByText('gluetun')).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Un-ignore gluetun' })).toBeNull()
  })

  describe('Ignored Items not on this server (#929)', () => {
    const summaryWith = (ignored_keys) => ({
      total_items: 1,
      protected_items: 1,
      protected_keys: ['container:plex'],
      pending_keys: [],
      out_of_date_keys: [],
      ignored_keys,
    })

    it('counts the discovered Ignored Item and names the one not found, with a link to Settings', async () => {
      api.getHealthSummary.mockResolvedValue(summaryWith(['container:gluetun', 'container:old-removed-container']))

      render(Recovery)

      expect(await screen.findByRole('button', { name: /Ignored \(1\)/ })).toBeTruthy()
      const section = document.querySelector('[data-ignored-section]')
      expect(section.textContent).toContain('1 more Ignored Item is not found on this server.')
      const link = screen.getByRole('link', { name: /Settings → Ignored Items/ })
      expect(link.getAttribute('href')).toBe('#/settings/general')
    })

    it('shows the note without an empty toggle when every Ignored Item is gone', async () => {
      api.getHealthSummary.mockResolvedValue(summaryWith(['container:old-a', 'container:old-b']))

      render(Recovery)

      expect(await screen.findByText('2 more Ignored Items are not found on this server.', { exact: false })).toBeTruthy()
      expect(screen.queryByRole('button', { name: /Ignored/ })).toBeNull()
      expect(screen.getByRole('heading', { name: 'Ignored' })).toBeTruthy()
    })
  })
})
