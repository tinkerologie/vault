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
    getDatabaseInfo: vi.fn(async () => ({
      mode: 'hybrid',
      working_path: '/var/local/vault/vault.db',
      snapshot_path: '/mnt/cache/.vault/vault.db',
      snapshot_path_override: '/mnt/cache/.vault/vault.db',
      usb_backup_enabled: true,
    })),
    setSnapshotPath: vi.fn(async (path) => ({
      mode: 'hybrid',
      working_path: '/var/local/vault/vault.db',
      snapshot_path: path || '/mnt/cache/.vault/vault.db',
      snapshot_path_override: path,
      usb_backup_enabled: true,
    })),
    setUSBBackupEnabled: vi.fn(async (enabled) => ({
      mode: 'hybrid',
      working_path: '/var/local/vault/vault.db',
      snapshot_path: '/mnt/cache/.vault/vault.db',
      snapshot_path_override: '/mnt/cache/.vault/vault.db',
      usb_backup_enabled: enabled,
    })),
    getAPIKeyStatus: vi.fn(async () => null),
    getChangelog: vi.fn(async () => []),
    getLatestRelease: vi.fn(async () => null),
    getAppdataPath: vi.fn(async () => null),
    getRuntime: vi.fn(async () => null),
    listAssistantKeys: vi.fn(async () => []),
  },
}))

async function openDatabaseSettings() {
  await navigate('/settings/system')
  render(Settings)
  return screen.findByRole('heading', { name: 'Database Location' })
}

describe('Settings Database Location — USB Database Shadow toggle', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    vi.mocked(isReplicaMode).mockReturnValue(false)
    vi.mocked(api.getDatabaseInfo).mockResolvedValue({
      mode: 'hybrid',
      working_path: '/var/local/vault/vault.db',
      snapshot_path: '/mnt/cache/.vault/vault.db',
      snapshot_path_override: '/mnt/cache/.vault/vault.db',
      usb_backup_enabled: true,
    })
  })

  it('renders the switch in writable Hybrid mode, defaults missing field to on, and explains recovery separation', async () => {
    vi.mocked(api.getDatabaseInfo).mockResolvedValueOnce({
      mode: 'hybrid',
      working_path: '/var/local/vault/vault.db',
      snapshot_path: '/mnt/cache/.vault/vault.db',
      snapshot_path_override: '',
    })

    await openDatabaseSettings()
    const toggle = await screen.findByRole('switch', { name: 'Toggle USB Database Shadow' })
    expect(toggle.getAttribute('aria-checked')).toBe('true')
    expect(document.body.textContent).toContain('USB Database Shadow')
    // Never called a flash backup: that name belongs to Flash Drive Backups (#796).
    expect(document.body.textContent).not.toMatch(/USB flash backup/i)
    expect(document.body.textContent).toContain('Configuration Snapshot')
    expect(document.body.textContent).toContain('Database Backups')
  })

  it('hides the switch in Legacy USB mode', async () => {
    vi.mocked(api.getDatabaseInfo).mockResolvedValueOnce({
      mode: 'legacy_usb',
      working_path: '/boot/config/plugins/vault/vault.db',
      usb_backup_enabled: true,
    })
    await openDatabaseSettings()
    expect(screen.queryByRole('switch', { name: 'Toggle USB Database Shadow' })).toBeNull()
  })

  it('hides the switch in read-only replica mode', async () => {
    vi.mocked(isReplicaMode).mockReturnValue(true)
    vi.mocked(api.getDatabaseInfo).mockResolvedValueOnce({
      mode: 'hybrid',
      working_path: '/var/local/vault/vault.db',
      snapshot_path: '/mnt/cache/.vault/vault.db',
      usb_backup_enabled: true,
    })
    await openDatabaseSettings()
    expect(screen.queryByRole('switch', { name: 'Toggle USB Database Shadow' })).toBeNull()
  })

  it('sends immediate PUT, disables controls while pending, and preserves dirty snapshot path draft', async () => {
    await openDatabaseSettings()
    const toggle = await screen.findByRole('switch', { name: 'Toggle USB Database Shadow' })

    // Dirty the custom snapshot path input first.
    const pathInput = /** @type {HTMLInputElement} */ (document.querySelector('#set-database input[type="text"]'))
    expect(pathInput).toBeTruthy()
    await fireEvent.input(pathInput, { target: { value: '/mnt/nvme/.vault/vault.db' } })
    expect(await screen.findByText('Unsaved changes')).toBeTruthy()

    let release = () => {}
    vi.mocked(api.setUSBBackupEnabled).mockImplementationOnce((enabled) => new Promise((resolve) => {
      release = () => resolve({
        mode: 'hybrid',
        working_path: '/var/local/vault/vault.db',
        snapshot_path: '/mnt/cache/.vault/vault.db',
        snapshot_path_override: '/mnt/cache/.vault/vault.db',
        usb_backup_enabled: enabled,
      })
    }))

    await fireEvent.click(toggle)
    expect(api.setUSBBackupEnabled).toHaveBeenCalledWith(false)
    expect(toggle.hasAttribute('disabled')).toBe(true)

    const dbSection = /** @type {HTMLElement} */ (document.querySelector('#set-database'))
    const applyBtn = /** @type {HTMLButtonElement} */ (Array.from(dbSection.querySelectorAll('button')).find((b) => b.textContent?.includes('Apply')))
    const resetBtn = /** @type {HTMLButtonElement} */ (Array.from(dbSection.querySelectorAll('button')).find((b) => b.textContent?.includes('Reset to default')))
    expect(applyBtn.disabled).toBe(true)
    expect(resetBtn.disabled).toBe(true)

    release()
    await waitFor(() => expect(toggle.getAttribute('aria-checked')).toBe('false'))
    await waitFor(() => expect(toggle.hasAttribute('disabled')).toBe(false))
    expect(applyBtn.disabled).toBe(false)
    expect(resetBtn.disabled).toBe(false)
    expect(pathInput.value).toBe('/mnt/nvme/.vault/vault.db')
    expect(screen.getByText('Unsaved changes')).toBeTruthy()
  })

  it('shows warning when saved preference returns usb_backup_warning and error feedback on failure', async () => {
    vi.mocked(api.getDatabaseInfo).mockResolvedValueOnce({
      mode: 'hybrid',
      working_path: '/var/local/vault/vault.db',
      snapshot_path: '/mnt/cache/.vault/vault.db',
      usb_backup_enabled: false,
    })
    await openDatabaseSettings()
    const toggle = await screen.findByRole('switch', { name: 'Toggle USB Database Shadow' })
    expect(toggle.getAttribute('aria-checked')).toBe('false')

    vi.mocked(api.setUSBBackupEnabled).mockResolvedValueOnce({
      mode: 'hybrid',
      working_path: '/var/local/vault/vault.db',
      snapshot_path: '/mnt/cache/.vault/vault.db',
      usb_backup_enabled: true,
      usb_backup_warning: 'USB Database Shadow enabled, but immediate shadow copy was skipped: FAT32 limit',
    })

    await fireEvent.click(toggle)
    await waitFor(() => expect(toggle.getAttribute('aria-checked')).toBe('true'))
    expect((await screen.findAllByText(/FAT32 limit/)).length).toBeGreaterThan(0)

    vi.mocked(api.setUSBBackupEnabled).mockRejectedValueOnce(new Error('disk offline'))
    await fireEvent.click(toggle)
    expect((await screen.findAllByText(/disk offline/)).length).toBeGreaterThan(0)
    expect(toggle.getAttribute('aria-checked')).toBe('true')
  })
})
