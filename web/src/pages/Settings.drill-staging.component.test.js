// Settings: Temporary Work Area warns when Restore Drills will not use the override (#793).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor } from '@testing-library/svelte'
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
    setStagingOverride: vi.fn(async () => null),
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

describe('Settings Temporary Work Area and Restore Drills', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    vi.mocked(isReplicaMode).mockReturnValue(false)
  })

  it('says when Restore Drills will not stage in the custom location', async () => {
    vi.mocked(api.getStagingInfo).mockResolvedValue({
      resolved_path: '/mnt/user/stage/.vault-stage', source: 'override', override: '/mnt/user/stage',
      disk_free_bytes: 0, disk_total_bytes: 0, cascade: [],
      drill_staging_warning: 'Restore Drills never stage under /mnt/user; choose a directory on a cache pool or disk (/mnt/<pool>/...)',
    })
    await navigate('/settings/general')
    render(Settings)
    const note = await screen.findByText(/Restore Drills never stage under \/mnt\/user/)
    expect(note.textContent).toMatch(/Backups can still use this location/)
    expect(note.closest('[role="status"]')).toBeTruthy()
  })

  it('shows no warning for an accepted location', async () => {
    vi.mocked(api.getStagingInfo).mockResolvedValue({
      resolved_path: '/mnt/cache/stage/.vault-stage', source: 'override', override: '/mnt/cache/stage',
      disk_free_bytes: 0, disk_total_bytes: 0, cascade: [],
    })
    await navigate('/settings/general')
    render(Settings)
    await screen.findByText('/mnt/cache/stage/.vault-stage')
    await waitFor(() => expect(document.querySelector('[data-drill-staging-warning]')).toBeNull())
  })

  it('links to Drill settings on the Disaster Recovery page instead of holding the limits (#855)', async () => {
    await navigate('/settings/general')
    render(Settings)
    const link = await screen.findByRole('link', { name: 'Open Drill settings in Disaster Recovery' })
    expect(link.getAttribute('href')).toBe('#/recovery/drill-settings')
    expect(screen.queryByLabelText('Memory per container (MiB)')).toBeNull()
  })
})
