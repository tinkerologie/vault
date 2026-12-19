import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'

vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: () => () => {} }))

vi.mock('../lib/api.js', () => ({
  api: {
    getRestorePoints: vi.fn(async () => []),
    getRunnerStatus: vi.fn(async () => ({})),
    listStorage: vi.fn(async () => []),
    listJobDrills: vi.fn(async () => []),
  },
  isReplicaMode: () => false,
}))

import RestoreWizard from './RestoreWizard.svelte'

const NOW = new Date('2026-12-19T12:00:00Z')

const item = (name, latest) => ({
  item_name: name, item_type: 'container', item_id: name, settings: '{}',
  ...(latest ? { latest_restore_point: latest } : {}),
})

const jobs = [{
  id: 1,
  name: 'Docker & Appdata',
  encryption: 'none',
  storage_dest_id: 10,
  items: [
    item('plex', { created_at: '2026-12-19T11:00:00Z', verified: true, out_of_date: false }),
    item('radarr', { created_at: '2026-12-19T10:00:00Z', verified: false, out_of_date: false }),
    item('sonarr', { created_at: '2026-12-10T12:00:00Z', verified: true, out_of_date: true }),
    item('lidarr', { created_at: '2026-12-10T12:00:00Z', verified: false, out_of_date: true }),
    item('pending'),
  ],
  historical_items: [{ item_name: 'gone', item_type: 'container', last_backup_at: '2026-12-01T00:00:00Z', restore_points: 1 }],
}]

const card = (name) => screen.getByRole('button', { name: new RegExp(`^${name}\\b`, 'i') })

describe('RestoreWizard step 1 shows how fresh each item is (#927)', () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['Date'] })
    vi.setSystemTime(NOW)
  })
  afterEach(() => vi.useRealTimers())

  it('shows the age and Verified state of a fresh verified item', async () => {
    render(RestoreWizard, { jobs })
    await screen.findByRole('button', { name: /^plex/i })
    const line = card('plex').querySelector('[data-freshness]')
    expect(line?.textContent?.replace(/\s+/g, ' ').trim()).toBe('Latest: 1h ago · Verified')
    expect(line?.dataset.freshness).toBe('verified')
    expect(line?.querySelector('svg')).not.toBeNull()
  })

  it('says a fresh item without Verification is not verified, without green', async () => {
    render(RestoreWizard, { jobs })
    await screen.findByRole('button', { name: /^radarr/i })
    const line = card('radarr').querySelector('[data-freshness]')
    expect(line?.textContent?.replace(/\s+/g, ' ').trim()).toBe('Latest: 2h ago · Not verified')
    expect(line?.dataset.freshness).toBe('unverified')
    expect(line?.className).not.toMatch(/success/)
  })

  it('warns with an icon and text when an item is out of date, and still says it is Verified', async () => {
    render(RestoreWizard, { jobs })
    await screen.findByRole('button', { name: /^sonarr/i })
    const line = card('sonarr').querySelector('[data-freshness]')
    expect(line?.textContent?.replace(/\s+/g, ' ').trim()).toBe('Latest: 9d ago · older than its schedule · Verified')
    expect(line?.dataset.freshness).toBe('out-of-date')
    const warning = line?.querySelector('.text-warning')
    expect(warning?.textContent).toContain('older than its schedule')
    expect(warning?.querySelector('svg')).not.toBeNull()
    expect(line?.querySelector('.text-success')?.textContent?.trim()).toBe('Verified')
  })

  it('says an out-of-date item without Verification is not verified', async () => {
    render(RestoreWizard, { jobs })
    await screen.findByRole('button', { name: /^lidarr/i })
    const line = card('lidarr').querySelector('[data-freshness]')
    expect(line?.textContent?.replace(/\s+/g, ' ').trim()).toBe('Latest: 9d ago · older than its schedule · Not verified')
    expect(line?.querySelector('.text-success')).toBeNull()
  })

  it('shows no freshness badge for a historical item or an item without a Restore Point', async () => {
    render(RestoreWizard, { jobs })
    await screen.findByRole('button', { name: /^gone/i })
    expect(card('gone').querySelector('[data-freshness]')).toBeNull()
    expect(card('gone').textContent).toContain('No longer in a job')
    expect(card('pending').querySelector('[data-freshness]')).toBeNull()
  })
})
