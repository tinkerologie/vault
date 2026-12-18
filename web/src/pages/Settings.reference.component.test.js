// Settings → Reference → Compression Guide: every Speed and Ratio cell has an
// accessible "X out of 5" rating, and its dots are hidden from assistive tech (#884).
import { describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/svelte'
import Settings from './Settings.svelte'
import { navigate } from '../lib/router.svelte.js'

vi.mock('../lib/api.js', () => ({
  isReplicaMode: vi.fn(() => false),
  api: {
    health: vi.fn(async () => ({ version: 'test' })),
    getSettings: vi.fn(async () => ({ replication_enabled: 'false' })),
    updateSettings: vi.fn(async (patch) => ({ ...patch })),
    getEncryptionStatus: vi.fn(async () => null),
    getStagingInfo: vi.fn(async () => null),
    getDatabaseInfo: vi.fn(async () => null),
    getAPIKeyStatus: vi.fn(async () => null),
    getChangelog: vi.fn(async () => []),
    getLatestRelease: vi.fn(async () => null),
    getAppdataPath: vi.fn(async () => null),
    getRuntime: vi.fn(async () => null),
    listAssistantKeys: vi.fn(async () => []),
    listIgnoredItems: vi.fn(async () => []),
  },
}))

describe('Settings Compression Guide ratings', () => {
  it('gives every Speed and Ratio cell an "X out of 5" rating', async () => {
    await navigate('/settings/reference')
    render(Settings)
    const heading = await screen.findByRole('heading', { name: 'Compression Guide' })
    const table = within(heading.closest('.rounded-xl')).getByRole('table')
    const rows = within(table).getAllByRole('row').slice(1)
    const ratings = rows.map((r) => {
      const cells = within(r).getAllByRole('cell')
      return [cells[0].textContent.replace('recommended', '').trim(), cells[1].textContent.trim(), cells[2].textContent.trim()]
    })
    expect(ratings).toEqual([
      ['Zstandard', '4 out of 5', '4 out of 5'],
      ['Gzip', '3 out of 5', '3 out of 5'],
      ['None', '5 out of 5', '0 out of 5'],
    ])
    for (const row of rows) {
      for (const cell of within(row).getAllByRole('cell').slice(1, 3)) {
        for (const dot of cell.querySelectorAll('.rounded-full')) {
          expect(dot.closest('[aria-hidden="true"]')).toBeTruthy()
        }
      }
    }
  })
})
