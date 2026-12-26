import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import Recovery from './Recovery.svelte'
import { api } from '../lib/api.js'

let replica = false
vi.mock('../lib/api.js', () => ({
  isReplicaMode: () => replica,
  api: {
    getRecoveryPlan: vi.fn(async () => ({ server_info: { vault_version: 'test' }, steps: [], warnings: [] })),
    listContainers: vi.fn(async () => ({ items: [], available: true })),
    listVMs: vi.fn(async () => ({ items: [], available: true })),
    listFolders: vi.fn(async () => ({ items: [], available: true })),
    getSettings: vi.fn(async () => ({})),
    getHealthSummary: vi.fn(async () => ({ server_key_at_risk: true })),
    acknowledgeServerKey: vi.fn(),
    exportRecoveryKit: vi.fn(async () => ({ blob: new Blob(['PK']), filename: 'vault-dr-kit-Tower-2026-12-13.zip' })),
  },
}))

beforeEach(() => {
  replica = false
  vi.clearAllMocks()
  api.getHealthSummary.mockResolvedValue({ server_key_at_risk: true })
  api.getSettings.mockResolvedValue({})
  URL.createObjectURL = vi.fn(() => 'blob:kit')
  URL.revokeObjectURL = vi.fn()
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
})
afterEach(() => vi.restoreAllMocks())

describe('Disaster Recovery page kit export', () => {
  it('exports with vault.key and refreshes the Server Key caution and export time', async () => {
    render(Recovery)
    expect(await screen.findByText('Save a copy of vault.key')).toBeTruthy()
    // A passphrase can be set without covering every Destination yet (#1042).
    expect(screen.queryByText(/No Backup Passphrase is set/)).toBeNull()
    expect(screen.getByText('No kit exported yet.')).toBeTruthy()

    api.getHealthSummary.mockResolvedValue({ server_key_at_risk: false })
    api.getSettings.mockResolvedValue({ dr_kit_exported_at: new Date().toISOString() })
    await fireEvent.click(screen.getByRole('button', { name: 'Export Disaster Recovery Kit' }))
    const dialog = await screen.findByRole('dialog', { name: 'Export Disaster Recovery Kit' })
    await fireEvent.click(within(dialog).getByRole('checkbox', { name: 'Include vault.key' }))
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Export kit' }))

    await waitFor(() => expect(screen.queryByText('Save a copy of vault.key')).toBeNull())
    expect(api.exportRecoveryKit).toHaveBeenCalledWith(true)
    expect(await screen.findByText(/Last exported/)).toBeTruthy()
  })

  it('keeps the page as it was when the refresh fails', async () => {
    render(Recovery)
    await screen.findByText('Save a copy of vault.key')
    api.getHealthSummary.mockRejectedValue(new Error('offline'))
    api.getSettings.mockRejectedValue(new Error('offline'))
    await fireEvent.click(screen.getByRole('button', { name: 'Export Disaster Recovery Kit' }))
    const dialog = await screen.findByRole('dialog', { name: 'Export Disaster Recovery Kit' })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Export kit' }))
    await waitFor(() => expect(api.exportRecoveryKit).toHaveBeenCalledWith(false))
    expect(screen.getByText('Save a copy of vault.key')).toBeTruthy()
  })

  it('is not offered on a read-only replica', async () => {
    replica = true
    render(Recovery)
    await screen.findByText('Recovery Readiness')
    expect(screen.queryByRole('button', { name: 'Export Disaster Recovery Kit' })).toBeNull()
  })
})
