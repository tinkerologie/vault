// Settings: persisted Ignored Items management, including stale entries not on host (#834).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import Settings from './Settings.svelte'
import { navigate } from '../lib/router.svelte.js'
import { api, isReplicaMode } from '../lib/api.js'

vi.mock('../lib/api.js', () => ({
  isReplicaMode: vi.fn(() => false),
  api: {
    health: vi.fn(async () => ({ version: 'test' })),
    getSettings: vi.fn(async () => ({ replication_enabled: 'false', retry_max_default: '2' })),
    updateSettings: vi.fn(async (patch) => ({ ...patch })),
    getEncryptionStatus: vi.fn(async () => null),
    getStagingInfo: vi.fn(async () => null),
    getDatabaseInfo: vi.fn(async () => null),
    getAPIKeyStatus: vi.fn(async () => null),
    getChangelog: vi.fn(async () => []),
    getLatestRelease: vi.fn(async () => null),
    getAppdataPath: vi.fn(async () => null),
    getRuntime: vi.fn(async () => null),
    listAssistantKeys: vi.fn(async () => []),
    listIgnoredItems: vi.fn(async () => []),
    listContainers: vi.fn(async () => ({ available: true, items: [] })),
    listVMs: vi.fn(async () => ({ available: true, items: [] })),
    removeIgnoredItem: vi.fn(async () => ({ deleted: true })),
  },
}))

async function openGeneral() {
  await navigate('/settings/general')
  render(Settings)
  return screen.findByRole('heading', { name: /Ignored Items/ })
}

describe('Settings Ignored Items (#834)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    vi.mocked(isReplicaMode).mockReturnValue(false)
    vi.mocked(api.listIgnoredItems).mockResolvedValue([])
    vi.mocked(api.listContainers).mockResolvedValue({ available: true, items: [] })
    vi.mocked(api.listVMs).mockResolvedValue({ available: true, items: [] })
  })

  it('labels an Ignored Item that is not on this server "Not found on this server" (#929)', async () => {
    vi.mocked(api.listIgnoredItems).mockResolvedValueOnce([
      { item_type: 'container', item_name: 'gluetun', created_at: '2026-12-01T10:00:00Z' },
      { item_type: 'container', item_name: 'old-removed-container', created_at: '2026-12-01T10:00:00Z' },
    ])
    vi.mocked(api.listContainers).mockResolvedValue({ available: true, items: [{ name: 'gluetun' }, { name: 'plex' }] })

    expect((await openGeneral()).textContent).toContain('(2)')
    const stale = (await screen.findByText('old-removed-container')).closest('li')
    await waitFor(() => expect(stale.textContent).toContain('Not found on this server'))
    const present = screen.getByText('gluetun').closest('li')
    expect(present.textContent).not.toContain('Not found')
    expect(screen.getAllByText('Not found on this server')).toHaveLength(1)
  })

  it('does not label items not found while discovery is unavailable (#929)', async () => {
    vi.mocked(api.listIgnoredItems).mockResolvedValueOnce([
      { item_type: 'container', item_name: 'old-removed-container', created_at: '2026-12-01T10:00:00Z' },
      { item_type: 'vm', item_name: 'scratch-vm', created_at: '2026-12-01T10:00:00Z' },
    ])
    vi.mocked(api.listContainers).mockResolvedValue({ available: false, items: [] })
    vi.mocked(api.listVMs).mockRejectedValue(new Error('libvirt down'))

    await openGeneral()
    expect(await screen.findByText('old-removed-container')).toBeTruthy()
    await waitFor(() => expect(api.listVMs).toHaveBeenCalled())
    await new Promise((r) => setTimeout(r, 0))
    expect(screen.queryByText('Not found on this server')).toBeNull()
  })

  it('does not label items of a type whose tracking is off, like the Dashboard (#929)', async () => {
    vi.mocked(api.getSettings).mockResolvedValueOnce({ replication_enabled: 'false', retry_max_default: '2', container_backup_enabled: 'false' })
    vi.mocked(api.listIgnoredItems).mockResolvedValueOnce([
      { item_type: 'container', item_name: 'old-removed-container', created_at: '2026-12-01T10:00:00Z' },
      { item_type: 'vm', item_name: 'scratch-vm', created_at: '2026-12-01T10:00:00Z' },
    ])

    await openGeneral()
    const vm = (await screen.findByText('scratch-vm')).closest('li')
    await waitFor(() => expect(vm.textContent).toContain('Not found on this server'))
    expect(screen.getByText('old-removed-container').closest('li').textContent).not.toContain('Not found')

    // Turning container tracking on checks the container too.
    await fireEvent.click(screen.getByRole('switch', { name: 'Toggle container backup tracking' }))
    await waitFor(() => expect(screen.getByText('old-removed-container').closest('li').textContent).toContain('Not found on this server'))
  })

  it('displays persisted ignored items (including absent containers/VMs) and removes them on Un-ignore', async () => {
    vi.mocked(api.listIgnoredItems).mockResolvedValueOnce([
      { item_type: 'container', item_name: 'old-removed-container', created_at: '2026-12-01T10:00:00Z' },
      { item_type: 'vm', item_name: 'scratch-vm', created_at: '2026-12-02T11:00:00Z' },
    ])

    await openGeneral()

    expect(await screen.findByText('old-removed-container')).toBeTruthy()
    expect(screen.getByText('scratch-vm')).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: 'Un-ignore old-removed-container' }))
    await waitFor(() => expect(api.removeIgnoredItem).toHaveBeenCalledWith('container', 'old-removed-container'))
    await waitFor(() => expect(screen.queryByText('old-removed-container')).toBeNull())
    expect(screen.getByText('scratch-vm')).toBeTruthy()
  })

  it('shows empty state when no items are ignored', async () => {
    await openGeneral()
    expect(await screen.findByText(/No ignored items\./)).toBeTruthy()
  })

  it('shows an error and retries when loading ignored items fails', async () => {
    vi.mocked(api.listIgnoredItems)
      .mockRejectedValueOnce(new Error('network down'))
      .mockResolvedValueOnce([{ item_type: 'container', item_name: 'gluetun', created_at: '2026-12-01T10:00:00Z' }])

    await openGeneral()
    expect(await screen.findByText('network down')).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    expect(await screen.findByText('gluetun')).toBeTruthy()
  })

  it('hides Un-ignore controls in replica mode', async () => {
    vi.mocked(isReplicaMode).mockReturnValue(true)
    vi.mocked(api.listIgnoredItems).mockResolvedValueOnce([
      { item_type: 'container', item_name: 'gluetun', created_at: '2026-12-01T10:00:00Z' },
    ])

    await openGeneral()
    expect(await screen.findByText('gluetun')).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Un-ignore gluetun' })).toBeNull()
  })
})
