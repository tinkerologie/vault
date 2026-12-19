// An unprotected Flash Drive is an item in "Before you need it" (#796, #918),
// not a separate info card, and the generic line doesn't count it twice.
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/svelte'
import Recovery from './Recovery.svelte'
import { api } from '../lib/api.js'

vi.mock('../lib/api.js', () => ({
  isReplicaMode: () => false,
  api: {
    getRecoveryPlan: vi.fn(),
    listContainers: vi.fn(),
    listVMs: vi.fn(async () => ({ items: [], available: true })),
    listFolders: vi.fn(async () => ({ items: [{ name: 'Flash Drive', type: 'folder', settings: { path: '/boot', preset: 'flash' } }], available: true })),
    getSettings: vi.fn(async () => ({})),
    getHealthSummary: vi.fn(),
    acknowledgeServerKey: vi.fn(),
    getRecoveryDrills: vi.fn(async () => ({ active: null, items: [], jobs: [], enabled: true })),
  },
}))

const TITLE = 'Your flash drive is not backed up'
const checklist = () => document.querySelector('[data-recovery-checklist]')

describe('Recovery — unprotected Flash Drive', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    vi.mocked(api.getRecoveryPlan).mockResolvedValue({ steps: [], warnings: [], server_info: { vault_version: 'test' } })
    vi.mocked(api.listContainers).mockResolvedValue({ items: [], available: true })
  })

  it('lists the Flash Drive in "Before you need it" with its link, not as an info card', async () => {
    vi.mocked(api.getHealthSummary).mockResolvedValue({ protected_keys: [], pending_keys: [] })
    render(Recovery)
    const title = await screen.findByText(TITLE)
    expect(document.querySelector('[data-flash-hint]')).toBeNull()
    expect(checklist().contains(title)).toBe(true)
    const box = within(checklist())
    expect(box.getByRole('link', { name: 'Add the Flash Drive to a backup job →' }).getAttribute('href')).toBe('#/jobs')
    expect(box.queryByText(/not in any backup job/)).toBeNull()
    expect(box.queryByRole('link', { name: 'Configure backup jobs →' })).toBeNull()
  })

  it('counts only the other unprotected items in the generic line', async () => {
    vi.mocked(api.listContainers).mockResolvedValue({ items: [{ name: 'plex' }, { name: 'sonarr' }], available: true })
    vi.mocked(api.getHealthSummary).mockResolvedValue({ protected_keys: [], pending_keys: [] })
    render(Recovery)
    await screen.findByText(TITLE)
    const box = within(checklist())
    expect(box.getByText('• 2 other items are not in any backup job')).toBeTruthy()
    expect(box.getByRole('link', { name: 'Configure backup jobs →' }).getAttribute('href')).toBe('#/jobs')
  })

  it('says "other item" for a single other unprotected item', async () => {
    vi.mocked(api.listContainers).mockResolvedValue({ items: [{ name: 'plex' }], available: true })
    vi.mocked(api.getHealthSummary).mockResolvedValue({ protected_keys: [], pending_keys: [] })
    render(Recovery)
    await screen.findByText(TITLE)
    expect(within(checklist()).getByText('• 1 other item is not in any backup job')).toBeTruthy()
  })

  it('keeps the plain count when the Flash Drive is protected', async () => {
    vi.mocked(api.listContainers).mockResolvedValue({ items: [{ name: 'plex' }], available: true })
    vi.mocked(api.getHealthSummary).mockResolvedValue({ protected_keys: ['folder:Flash Drive'], pending_keys: [] })
    render(Recovery)
    expect(await screen.findByText('• 1 item is not in any backup job')).toBeTruthy()
    expect(screen.queryByText(TITLE)).toBeNull()
  })

  it('hides the item once the Flash Drive is protected or pending', async () => {
    for (const summary of [
      { protected_keys: ['folder:Flash Drive'], pending_keys: [] },
      { protected_keys: [], pending_keys: ['folder:Flash Drive'] },
    ]) {
      vi.mocked(api.getHealthSummary).mockResolvedValue(summary)
      const { unmount } = render(Recovery)
      await screen.findByText('Recovery Readiness')
      expect(screen.queryByText(TITLE)).toBeNull()
      unmount()
    }
  })

  it('hides the item when protection is unknown', async () => {
    vi.mocked(api.getHealthSummary).mockRejectedValue(new Error('offline'))
    render(Recovery)
    await screen.findByText('Recovery Readiness')
    expect(screen.queryByText(TITLE)).toBeNull()
  })

  it('hides the item when Flash Drive tracking is off', async () => {
    vi.mocked(api.getSettings).mockResolvedValueOnce({ flash_backup_enabled: 'false' })
    vi.mocked(api.getHealthSummary).mockResolvedValue({ protected_keys: [], pending_keys: [] })
    render(Recovery)
    await screen.findByText('Recovery Readiness')
    expect(screen.queryByText(TITLE)).toBeNull()
  })
})
