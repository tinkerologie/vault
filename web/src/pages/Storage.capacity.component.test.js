// Destination capacity readout (#882): a partial or malformed capacity payload
// renders a derived figure or "Used space unavailable", never NaN% or a 0 B
// that only means "unknown".
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'

const api = vi.hoisted(() => ({
  listStorage: vi.fn(),
  getDependentJobs: vi.fn(async () => ({ job_count: 0 })),
  getCapacityTrajectory: vi.fn(async () => ({ samples: [] })),
  dedupStats: vi.fn(async () => null),
}))

vi.mock('../lib/api.js', () => ({
  api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }),
  isReplicaMode: () => false,
}))

vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: () => () => {} }))

import Storage from './Storage.svelte'

const TB = 1024 ** 4

const makeDest = (capacity) => ({
  id: 1,
  name: 'Local Array Backup',
  type: 'local',
  config: JSON.stringify({ path: '/mnt/user/backups' }),
  dedup_enabled: false,
  backup_database_enabled: false,
  breaker_state: 'closed',
  created_at: '2026-10-01T00:00:00Z',
  capacity: { probed_at: '2026-11-10T12:00:00Z', source: 'statfs', error: '', ...capacity },
})

async function renderCapacity(capacity) {
  api.listStorage.mockResolvedValueOnce([makeDest(capacity)])
  const { container } = render(Storage)
  await screen.findByText('Local Array Backup')
  const block = /** @type {HTMLElement} */ (await vi.waitFor(() => {
    const el = container.querySelector('[data-capacity]')
    if (!el) throw new Error('capacity block not rendered')
    return el
  }))
  return block
}

const meterWidth = (block) => /** @type {HTMLElement|null} */ (block.querySelector('.vault-meter-fill'))?.style.width

describe('Storage capacity readout (#882)', () => {
  beforeEach(() => vi.clearAllMocks())

  it('derives used space from total minus free when used_bytes is missing', async () => {
    const block = await renderCapacity({ total_bytes: 4 * TB, free_bytes: 1 * TB })
    expect(block.textContent).toContain('3 TB / 4 TB')
    expect(block.textContent).toContain('75.0% used')
    expect(meterWidth(block)).toBe('75%')
    expect(block.innerHTML).not.toMatch(/NaN/)
  })

  it('derives used space when the daemon sent 0 but free is below the total', async () => {
    const block = await renderCapacity({ total_bytes: 4 * TB, used_bytes: 0, free_bytes: 1 * TB })
    expect(block.textContent).toContain('3 TB / 4 TB')
    expect(block.textContent).toContain('75.0% used')
  })

  it('keeps a genuinely empty destination at 0 B and 0%', async () => {
    const block = await renderCapacity({ total_bytes: 4 * TB, used_bytes: 0, free_bytes: 4 * TB })
    expect(block.textContent).toContain('0 B / 4 TB')
    expect(block.textContent).toContain('0.0% used')
    expect(block.textContent).not.toContain('Used space unavailable')
  })

  it('says used space is unavailable instead of NaN% or 0 B', async () => {
    const block = await renderCapacity({ total_bytes: 4 * TB, used_bytes: NaN, free_bytes: undefined })
    expect(block.textContent).toContain('Used space unavailable')
    expect(block.textContent).not.toMatch(/% used/)
    expect(block.textContent).not.toContain('0 B')
    expect(block.querySelector('.vault-meter-fill')).toBeNull()
    expect(block.innerHTML).not.toMatch(/NaN/)
  })

  it('clamps an over-full payload to a 100% bar', async () => {
    const block = await renderCapacity({ total_bytes: 4 * TB, used_bytes: 6 * TB, free_bytes: 0 })
    expect(block.textContent).toContain('100.0% used')
    expect(meterWidth(block)).toBe('100%')
  })

  it('says used space is unavailable for a failed quota-less probe', async () => {
    const block = await renderCapacity({ total_bytes: 0, used_bytes: 0, free_bytes: 0, error: 'statvfs not supported by server' })
    expect(block.textContent).toContain('Used space unavailable')
    expect(block.textContent).not.toContain('0 B')
  })

  it('still shows a quota-less object store total', async () => {
    const block = await renderCapacity({ total_bytes: 0, used_bytes: 250 * 1024 ** 3, free_bytes: 0 })
    expect(block.textContent).toContain('Used (no quota)')
    expect(block.textContent).toContain('250 GB')
  })
})
