// Disaster Recovery "Before you need it": No Offsite Copy warning (#785).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import { fireEvent } from '@testing-library/dom'

const api = vi.hoisted(() => ({
  getRecoveryPlan: vi.fn(async () => ({ steps: [], warnings: [], server_info: { vault_version: 'test' } })),
  listContainers: vi.fn(async () => ({ available: true, items: [] })),
  listVMs: vi.fn(async () => ({ available: true, items: [] })),
  listFolders: vi.fn(async () => ({ available: true, items: [] })),
  getSettings: vi.fn(async () => ({})),
  getHealthSummary: vi.fn(),
  updateSettings: vi.fn(async () => ({})),
}))

vi.mock('../lib/api.js', () => ({ api, isReplicaMode: () => false }))

import Recovery from './Recovery.svelte'

const summary = (acknowledged) => ({
  total_items: 0, protected_items: 0, protected_keys: [], pending_keys: [], out_of_date_keys: [],
  server_key_at_risk: false,
  no_offsite_copy: !acknowledged,
  offsite_copy: { retained_restore_points: 3, offsite_restore_points: 0, acknowledged, read_only: false, no_offsite_copy: !acknowledged },
})

describe('Recovery No Offsite Copy (#785)', () => {
  beforeEach(() => vi.clearAllMocks())

  it('lists the warning under Before you need it and acknowledges it', async () => {
    api.getHealthSummary.mockResolvedValueOnce(summary(false)).mockResolvedValue(summary(true))
    render(Recovery)
    expect(await screen.findByRole('heading', { name: 'Before you need it' })).toBeTruthy()
    expect(screen.getByRole('heading', { name: 'No offsite copy' })).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: /copied offsite outside Vault/ }))
    expect(api.updateSettings).toHaveBeenCalledWith({ offsite_copy_acknowledged: 'true' })
    expect(await screen.findByRole('button', { name: 'Show the warning again' })).toBeTruthy()
    expect(screen.queryByRole('heading', { name: 'No offsite copy' })).toBeNull()
  })

  it('lets an acknowledged operator turn the warning back on', async () => {
    api.getHealthSummary.mockResolvedValueOnce(summary(true)).mockResolvedValue(summary(false))
    render(Recovery)
    await fireEvent.click(await screen.findByRole('button', { name: 'Show the warning again' }))
    expect(api.updateSettings).toHaveBeenCalledWith({ offsite_copy_acknowledged: 'false' })
    expect(await screen.findByRole('heading', { name: 'No offsite copy' })).toBeTruthy()
  })
})
