import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import Recovery from './Recovery.svelte'
import { api } from '../lib/api.js'

let replica = false
vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: () => () => {} }))
vi.mock('../lib/api.js', () => ({
  isReplicaMode: () => replica,
  api: {
    getRecoveryPlan: vi.fn(async () => ({ server_info: { vault_version: 'test' }, steps: [], warnings: [] })),
    listContainers: vi.fn(async () => ({ items: [], available: true })),
    listVMs: vi.fn(async () => ({ items: [], available: true })),
    listFolders: vi.fn(async () => ({ items: [], available: true })),
    getSettings: vi.fn(async () => ({})),
    getHealthSummary: vi.fn(async () => ({})),
    getRecoveryDrills: vi.fn(async () => ({ active: null, items: [], jobs: [], enabled: true })),
    updateSettings: vi.fn(),
  },
}))

beforeEach(() => {
  replica = false
  vi.clearAllMocks()
})

describe('Disaster Recovery page sections (#855)', () => {
  it('lists its sections and holds the Drill settings', async () => {
    render(Recovery)
    const nav = await screen.findByRole('navigation', { name: 'On this page' })
    expect(within(nav).getByRole('link', { name: 'Overview' }).getAttribute('href')).toBe('#/recovery/overview')
    expect(within(nav).getByRole('link', { name: 'Restore Drills' }).getAttribute('href')).toBe('#/recovery/drills')
    expect(within(nav).getByRole('link', { name: 'Drill settings' }).getAttribute('href')).toBe('#/recovery/drill-settings')
    const settings = await waitFor(() => {
      const el = document.getElementById('drill-settings')
      expect(el).toBeTruthy()
      return el
    })
    expect(within(settings).getByRole('switch', { name: 'Restore Drills' })).toBeTruthy()
    expect(within(settings).getByLabelText('Memory per container (MiB)')).toBeTruthy()
  })

  it('turning Restore Drills off reloads the drills and the checklist', async () => {
    api.updateSettings.mockResolvedValue({ restore_drills_enabled: 'false' })
    render(Recovery)
    const toggle = await screen.findByRole('switch', { name: 'Restore Drills' })
    await waitFor(() => expect(api.getRecoveryDrills).toHaveBeenCalledTimes(1))
    const summaries = api.getHealthSummary.mock.calls.length
    api.getRecoveryDrills.mockResolvedValue({ active: null, items: [], jobs: [], enabled: false })
    await fireEvent.click(toggle)
    await waitFor(() => expect(api.getRecoveryDrills).toHaveBeenCalledTimes(2))
    expect(api.getHealthSummary.mock.calls.length).toBeGreaterThan(summaries)
    await waitFor(() => expect(screen.getByRole('switch', { name: 'Restore Drills' }).getAttribute('aria-checked')).toBe('false'))
  })
})
