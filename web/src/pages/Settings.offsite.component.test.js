// Settings: No Offsite Copy acknowledgement toggle (#785).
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

async function openGeneralSettings() {
  await navigate('/settings/general')
  render(Settings)
  return screen.findByRole('switch', { name: 'Toggle external offsite copy acknowledgement' })
}

// No Offsite Copy acknowledgement (#785): reversible from Settings.
describe('Settings external offsite copy acknowledgement', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    vi.mocked(isReplicaMode).mockReturnValue(false)
  })

  it('is off by default and turns the acknowledgement on', async () => {
    vi.mocked(api.getSettings).mockResolvedValueOnce({})
    const toggle = await openGeneralSettings()
    expect(toggle.getAttribute('aria-checked')).toBe('false')
    await fireEvent.click(toggle)
    await waitFor(() => expect(api.updateSettings).toHaveBeenCalledWith({ offsite_copy_acknowledged: 'true' }))
    await waitFor(() => expect(toggle.getAttribute('aria-checked')).toBe('true'))
  })

  it('withdraws a saved acknowledgement', async () => {
    vi.mocked(api.getSettings).mockResolvedValueOnce({ offsite_copy_acknowledged: 'true' })
    const toggle = await openGeneralSettings()
    await waitFor(() => expect(toggle.getAttribute('aria-checked')).toBe('true'))
    await fireEvent.click(toggle)
    await waitFor(() => expect(api.updateSettings).toHaveBeenCalledWith({ offsite_copy_acknowledged: 'false' }))
  })
})
