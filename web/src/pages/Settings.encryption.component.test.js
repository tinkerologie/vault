// Settings → Security: turning encryption off names the Jobs that need it (#1055).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
import Settings from './Settings.svelte'
import { navigate } from '../lib/router.svelte.js'
import { api } from '../lib/api.js'

vi.mock('../lib/api.js', () => ({
  isReplicaMode: () => false,
  isRemoteKeyClient: () => false,
  api: {
    health: vi.fn(async () => ({ version: 'test' })),
    getSettings: vi.fn(async () => ({ replication_enabled: 'false' })),
    getEncryptionStatus: vi.fn(async () => ({ encryption_enabled: true })),
    getStagingInfo: vi.fn(async () => null),
    getDatabaseInfo: vi.fn(async () => null),
    getAPIKeyStatus: vi.fn(async () => ({ enabled: false })),
    listJobs: vi.fn(),
    getChangelog: vi.fn(async () => []),
    getLatestRelease: vi.fn(async () => null),
    getAppdataPath: vi.fn(async () => null),
    getRuntime: vi.fn(async () => null),
    listAssistantKeys: vi.fn(async () => []),
  },
}))

describe('Settings disable encryption', () => {
  beforeEach(() => vi.clearAllMocks())

  async function openDialog() {
    await navigate('/settings/security')
    render(Settings)
    await fireEvent.click(await screen.findByRole('button', { name: 'Disable encryption' }))
    return (await screen.findByRole('dialog', { name: 'Remove Encryption' })).textContent
  }

  it('names every Job that encrypts its backups', async () => {
    vi.mocked(api.listJobs).mockResolvedValue([
      { id: 1, name: 'Photos', encryption: 'age' }, { id: 2, name: 'Plain', encryption: 'none' }, { id: 3, name: 'Appdata', encryption: 'age' },
    ])
    const text = await openDialog()
    expect(text).toContain('2 Jobs encrypt their backups and will fail')
    expect(text).toContain('Photos, Appdata.')
    expect(text).not.toContain('Plain')
  })

  it('says nothing about Jobs when none encrypts', async () => {
    vi.mocked(api.listJobs).mockResolvedValue([{ id: 2, name: 'Plain', encryption: 'none' }])
    expect(await openDialog()).not.toContain('will fail')
  })

  it('still warns when the Jobs cannot be loaded', async () => {
    vi.mocked(api.listJobs).mockRejectedValue(new Error('offline'))
    expect(await openDialog()).toContain('could not check which Jobs encrypt')
  })
})
