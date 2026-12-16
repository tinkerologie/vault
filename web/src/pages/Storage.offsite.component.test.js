// Offsite / On site classification badge on Storage page Destination cards (#837).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/svelte'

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

vi.mock('../lib/ws.svelte.js', () => ({
  onWsMessage: () => () => {},
}))

import Storage from './Storage.svelte'

const makeDest = (over = {}) => ({
  id: 1,
  name: 'Local Pool',
  type: 'local',
  config: JSON.stringify({ path: '/mnt/user/backups' }),
  dedup_enabled: false,
  backup_database_enabled: false,
  counts_as_offsite: null,
  offsite: false,
  created_at: '2026-10-01T00:00:00Z',
  ...over,
})

function cardFor(name) {
  const heading = screen.getByRole('heading', { name })
  return /** @type {HTMLElement} */ (heading.closest('.rounded-xl'))
}

describe('Storage Destination offsite classification (#837)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('shows On site without manual hint for a default local Destination', async () => {
    api.listStorage.mockResolvedValueOnce([
      makeDest({ id: 1, name: 'Local Pool', type: 'local', offsite: false, counts_as_offsite: null }),
    ])

    render(Storage)
    await screen.findByRole('heading', { name: 'Local Pool' })

    const badge = within(cardFor('Local Pool')).getByRole('note', {
      name: 'Offsite classification for Local Pool: On site',
    })
    expect(badge.textContent?.trim()).toBe('On site')
    expect(badge.textContent).not.toMatch(/set manually/i)
  })

  it('shows Offsite without manual hint for a default remote Destination', async () => {
    api.listStorage.mockResolvedValueOnce([
      makeDest({
        id: 2,
        name: 'Backblaze B2',
        type: 's3',
        config: JSON.stringify({ bucket: 'vault', region: 'us-west-004' }),
        offsite: true,
        counts_as_offsite: null,
      }),
    ])

    render(Storage)
    await screen.findByRole('heading', { name: 'Backblaze B2' })

    const badge = within(cardFor('Backblaze B2')).getByRole('note', {
      name: 'Offsite classification for Backblaze B2: Offsite',
    })
    expect(badge.textContent?.trim()).toBe('Offsite')
    expect(badge.textContent).not.toMatch(/set manually/i)
  })

  it('shows Offsite (set manually) when a local Destination overrides counts_as_offsite to true', async () => {
    api.listStorage.mockResolvedValueOnce([
      makeDest({
        id: 3,
        name: 'Rotated USB',
        type: 'local',
        offsite: true,
        counts_as_offsite: true,
      }),
    ])

    render(Storage)
    await screen.findByRole('heading', { name: 'Rotated USB' })

    const badge = within(cardFor('Rotated USB')).getByRole('note', {
      name: 'Offsite classification for Rotated USB: Offsite (set manually)',
    })
    expect(badge.textContent?.trim()).toBe('Offsite (set manually)')
  })

  it('shows On site (set manually) when a remote Destination overrides counts_as_offsite to false', async () => {
    api.listStorage.mockResolvedValueOnce([
      makeDest({
        id: 4,
        name: 'LAN NAS',
        type: 'smb',
        config: JSON.stringify({ host: 'nas.local', share: 'backups' }),
        offsite: false,
        counts_as_offsite: false,
      }),
    ])

    render(Storage)
    await screen.findByRole('heading', { name: 'LAN NAS' })

    const badge = within(cardFor('LAN NAS')).getByRole('note', {
      name: 'Offsite classification for LAN NAS: On site (set manually)',
    })
    expect(badge.textContent?.trim()).toBe('On site (set manually)')
  })

  it('trusts the API offsite field directly rather than recomputing defaults from type', async () => {
    api.listStorage.mockResolvedValueOnce([
      makeDest({
        id: 5,
        name: 'API Driven',
        type: 'local',
        offsite: true,
        counts_as_offsite: null,
      }),
    ])

    render(Storage)
    await screen.findByRole('heading', { name: 'API Driven' })

    const badge = within(cardFor('API Driven')).getByRole('note', {
      name: 'Offsite classification for API Driven: Offsite',
    })
    expect(badge.textContent?.trim()).toBe('Offsite')
  })
})
