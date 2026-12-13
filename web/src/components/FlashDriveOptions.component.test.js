// Flash Drive Backup options in the Job Editor (#796): scope, opt-in logs and
// the read-only safety exclusion chips.
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, within } from '@testing-library/svelte'
import FlashDriveOptions from './FlashDriveOptions.svelte'
import { api } from '../lib/api.js'

vi.mock('../lib/api.js', () => ({
  api: {
    getFlashPreset: vi.fn(async () => ({
      default_scope: 'full',
      logs_pattern: 'logs',
      safety_exclusions: [
        { pattern: 'prev', reason: 'Previous Unraid OS image' },
        { pattern: '*.tmp', reason: 'Temporary file' },
        { pattern: 'config/plugins/vault/vault.db-wal', reason: 'Vault database write-ahead log' },
      ],
    })),
  },
}))

const legacyItem = { item_type: 'folder', item_name: 'Flash Drive', settings: '{"path":"/boot","preset":"flash"}' }

describe('FlashDriveOptions', () => {
  beforeEach(() => vi.clearAllMocks())

  it('defaults a legacy item to the whole drive with logs left out', async () => {
    render(FlashDriveOptions, { item: legacyItem, onchange: vi.fn() })
    expect(screen.getByRole('radio', { name: /Whole flash drive/ }).checked).toBe(true)
    expect(screen.getByRole('radio', { name: /Configuration only/ }).checked).toBe(false)
    expect(screen.getByRole('switch', { name: 'Include the logs folder' }).getAttribute('aria-checked')).toBe('false')
  })

  it('shows the safety exclusions as read-only chips with their reasons', async () => {
    render(FlashDriveOptions, { item: legacyItem, onchange: vi.fn() })
    const list = await screen.findByRole('list', { name: 'Always excluded for safety' })
    const chips = within(list).getAllByRole('listitem')
    expect(chips.map((c) => c.textContent.replace(/\s+/g, ' ').trim())).toEqual([
      'prev – Previous Unraid OS image',
      '*.tmp – Temporary file',
      'config/plugins/vault/vault.db-wal – Vault database write-ahead log',
      'logs – Excluded unless you include the logs folder',
    ])
    // Read-only: nothing in the chip list can be clicked or edited.
    expect(within(list).queryAllByRole('button')).toEqual([])
    expect(within(list).queryAllByRole('textbox')).toEqual([])
    expect(api.getFlashPreset).toHaveBeenCalledOnce()
  })

  it('reports scope and logs changes as updated item settings', async () => {
    const onchange = vi.fn()
    render(FlashDriveOptions, { item: legacyItem, onchange })
    await fireEvent.click(screen.getByRole('radio', { name: /Configuration only/ }))
    expect(JSON.parse(onchange.mock.calls[0][0].settings)).toMatchObject({ preset: 'flash', flash_scope: 'config' })

    await fireEvent.click(screen.getByRole('switch', { name: 'Include the logs folder' }))
    expect(JSON.parse(onchange.mock.calls[1][0].settings)).toMatchObject({ include_logs: true })
  })

  it('drops the logs chip when logs are included and hides the logs switch for config scope', async () => {
    const { rerender } = render(FlashDriveOptions, {
      item: { ...legacyItem, settings: '{"preset":"flash","include_logs":true}' },
      onchange: vi.fn(),
    })
    const list = await screen.findByRole('list', { name: 'Always excluded for safety' })
    expect(within(list).queryByText('logs')).toBeNull()

    await rerender({ item: { ...legacyItem, settings: '{"preset":"flash","flash_scope":"config"}' }, onchange: vi.fn() })
    expect(screen.queryByRole('switch', { name: 'Include the logs folder' })).toBeNull()
  })

  it('still offers the scope when the safety list cannot load', async () => {
    vi.mocked(api.getFlashPreset).mockRejectedValueOnce(new Error('offline'))
    render(FlashDriveOptions, { item: legacyItem, onchange: vi.fn() })
    expect(await screen.findByText(/Couldn't load the safety exclusions/)).toBeTruthy()
    expect(screen.getByRole('radio', { name: /Whole flash drive/ })).toBeTruthy()
  })
})
