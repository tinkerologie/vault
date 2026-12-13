// Disaster Recovery shows a light hint when the Flash Drive is in no backup
// job (#796), separate from the checklist.
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import Recovery from './Recovery.svelte'
import { api } from '../lib/api.js'

vi.mock('../lib/api.js', () => ({
  isReplicaMode: () => false,
  api: {
    getRecoveryPlan: vi.fn(),
    listContainers: vi.fn(async () => ({ items: [], available: true })),
    listVMs: vi.fn(async () => ({ items: [], available: true })),
    listFolders: vi.fn(async () => ({ items: [{ name: 'Flash Drive', type: 'folder', settings: { path: '/boot', preset: 'flash' } }], available: true })),
    getSettings: vi.fn(async () => ({})),
    getHealthSummary: vi.fn(),
    acknowledgeServerKey: vi.fn(),
  },
}))

describe('Recovery — unprotected Flash Drive hint', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    vi.mocked(api.getRecoveryPlan).mockResolvedValue({ steps: [], warnings: [], server_info: { vault_version: 'test' } })
  })

  it('shows the hint when the Flash Drive is in no job', async () => {
    vi.mocked(api.getHealthSummary).mockResolvedValue({ protected_keys: [], pending_keys: [] })
    render(Recovery)
    expect(await screen.findByText('Your flash drive is not backed up')).toBeTruthy()
  })

  it('hides it once the Flash Drive is protected', async () => {
    vi.mocked(api.getHealthSummary).mockResolvedValue({ protected_keys: ['folder:Flash Drive'], pending_keys: [] })
    render(Recovery)
    await screen.findByText('Recovery Readiness')
    expect(screen.queryByText('Your flash drive is not backed up')).toBeNull()
  })
})
