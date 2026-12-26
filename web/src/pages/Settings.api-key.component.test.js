// Settings → Security: creating and replacing the API key (#1054).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import Settings from './Settings.svelte'
import { navigate } from '../lib/router.svelte.js'
import { api } from '../lib/api.js'

vi.mock('../lib/api.js', () => ({
  isReplicaMode: () => false,
  isRemoteKeyClient: () => false,
  api: {
    health: vi.fn(async () => ({ version: 'test' })),
    getSettings: vi.fn(async () => ({ replication_enabled: 'false' })),
    getEncryptionStatus: vi.fn(async () => ({ encryption_enabled: false })),
    getStagingInfo: vi.fn(async () => null),
    getDatabaseInfo: vi.fn(async () => null),
    getAPIKeyStatus: vi.fn(async () => ({ enabled: false })),
    generateAPIKey: vi.fn(),
    rotateAPIKey: vi.fn(async () => ({ api_key: 'vault_new' })),
    getChangelog: vi.fn(async () => []),
    getLatestRelease: vi.fn(async () => null),
    getAppdataPath: vi.fn(async () => null),
    getRuntime: vi.fn(async () => null),
    listAssistantKeys: vi.fn(async () => []),
  },
}))

describe('Settings API key', () => {
  beforeEach(() => vi.clearAllMocks())

  it('shows the existing key when another client made one first', async () => {
    vi.mocked(api.getAPIKeyStatus).mockResolvedValue({ enabled: false })
    vi.mocked(api.generateAPIKey).mockRejectedValue(Object.assign(new Error('an API key already exists'), { status: 409 }))
    await navigate('/settings/security')
    render(Settings)
    await fireEvent.click(await screen.findByRole('button', { name: 'Generate API Key' }))
    expect(await screen.findByRole('button', { name: 'Rotate' })).toBeTruthy()
    expect(screen.queryByText('No API key configured')).toBeNull()
  })

  it('replaces the key only after a confirmation', async () => {
    vi.mocked(api.getAPIKeyStatus).mockResolvedValue({ enabled: true })
    await navigate('/settings/security')
    render(Settings)
    const rotate = await screen.findByRole('button', { name: 'Rotate' })
    await fireEvent.click(rotate)
    await screen.findByRole('dialog', { name: 'Rotate API key?' })
    await fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(api.rotateAPIKey).not.toHaveBeenCalled()

    await fireEvent.click(rotate)
    const dialog = await screen.findByRole('dialog', { name: 'Rotate API key?' })
    await fireEvent.click([...dialog.querySelectorAll('button')].find((b) => b.textContent?.trim() === 'Rotate'))
    await waitFor(() => expect(screen.getByText('vault_new')).toBeTruthy())
    expect(api.rotateAPIKey).toHaveBeenCalledTimes(1)
  })
})
