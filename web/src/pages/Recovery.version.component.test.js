// The Recovery Readiness summary line never prints "Vault v?" (#933): an
// unknown version is left out rather than shown as a placeholder.
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import Recovery from './Recovery.svelte'
import { api } from '../lib/api.js'

vi.mock('../lib/api.js', () => ({
  isReplicaMode: () => false,
  api: {
    getRecoveryPlan: vi.fn(),
    listContainers: vi.fn(async () => ({ items: [{ name: 'plex' }], available: true })),
    listVMs: vi.fn(async () => ({ items: [], available: true })),
    listFolders: vi.fn(async () => ({ items: [], available: true })),
    getSettings: vi.fn(async () => ({})),
    getHealthSummary: vi.fn(async () => ({ protected_keys: ['container:plex'], pending_keys: [] })),
    acknowledgeServerKey: vi.fn(),
    getRecoveryDrills: vi.fn(async () => ({ active: null, items: [], jobs: [], enabled: true })),
  },
}))

const summaryLine = () => screen.findByText(/item tracked/)

describe('Recovery — Vault version in the summary line', () => {
  beforeEach(() => vi.clearAllMocks())

  it('shows the version when the plan reports one', async () => {
    vi.mocked(api.getRecoveryPlan).mockResolvedValue({ steps: [], warnings: [], server_info: { vault_version: '2026.12.1' } })
    render(Recovery)
    expect((await summaryLine()).textContent.trim()).toBe('1 item tracked · Vault v2026.12.1')
  })

  it.each([
    ['an empty version', { vault_version: '' }],
    ['no version field', {}],
    ['no server info', undefined],
  ])('omits the version part for %s', async (_label, serverInfo) => {
    vi.mocked(api.getRecoveryPlan).mockResolvedValue({ steps: [], warnings: [], server_info: serverInfo })
    render(Recovery)
    const line = await summaryLine()
    expect(line.textContent.trim()).toBe('1 item tracked')
    expect(document.body.textContent).not.toMatch(/v\?/)
  })
})
