import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte'

vi.mock('../lib/api.js', () => ({
  api: { downloadFlashZip: vi.fn(), downloadFlashFile: vi.fn() },
}))

import { api } from '../lib/api.js'
import FlashRestorePanel from './FlashRestorePanel.svelte'

describe('FlashRestorePanel', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    URL.createObjectURL = vi.fn(() => 'blob:x')
    URL.revokeObjectURL = vi.fn()
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
  })
  afterEach(() => vi.restoreAllMocks())
  afterEach(() => vi.useRealTimers())

  it('downloads the bootable ZIP with the startArray safeguard on by default', async () => {
    api.downloadFlashZip.mockResolvedValue({ blob: new Blob(['z']), filename: 'tower-boot-backup-20261213-0905.zip' })
    render(FlashRestorePanel, { pointId: 5, itemName: 'Flash Drive', passphrase: 'pw' })
    expect(screen.getByText(/never restores it onto the running boot drive/)).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: 'Download Bootable ZIP' }))
    await waitFor(() => expect(screen.getByText('Downloaded tower-boot-backup-20261213-0905.zip.')).toBeTruthy())
    expect(api.downloadFlashZip).toHaveBeenCalledWith(5, { item: 'Flash Drive', disable_autostart: true, passphrase: 'pw' })
    expect(URL.createObjectURL).toHaveBeenCalled()
  })

  it('labels a config-scope export and passes the safeguard choice', async () => {
    api.downloadFlashZip.mockResolvedValue({ blob: new Blob(['z']), filename: 'c.zip' })
    render(FlashRestorePanel, { pointId: 5, itemName: 'Flash Drive', scope: 'config', disableAutostart: false })
    await fireEvent.click(screen.getByRole('button', { name: 'Download Config ZIP' }))
    await waitFor(() => expect(api.downloadFlashZip).toHaveBeenCalledWith(5, { item: 'Flash Drive', disable_autostart: false }))
    expect(screen.getByText(/The safeguard is off/)).toBeTruthy()
  })

  it('downloads one picked file and needs exactly one', async () => {
    api.downloadFlashFile.mockResolvedValue({ blob: new Blob(['cfg']), filename: 'disk.cfg' })
    const { rerender } = render(FlashRestorePanel, { pointId: 5, itemName: 'Flash Drive' })
    const button = screen.getByRole('button', { name: 'Download one file' })
    expect(button.disabled).toBe(true)
    await rerender({ pointId: 5, itemName: 'Flash Drive', selectedFile: 'config/disk.cfg' })
    await fireEvent.click(screen.getByRole('button', { name: 'Download config/disk.cfg' }))
    await waitFor(() => expect(api.downloadFlashFile).toHaveBeenCalledWith(5, { item: 'Flash Drive', disable_autostart: true, path: 'config/disk.cfg' }))
  })

  it('reports a failed download as text, not colour alone', async () => {
    api.downloadFlashZip.mockRejectedValue(new Error('a backup is running'))
    render(FlashRestorePanel, { pointId: 5, itemName: 'Flash Drive' })
    await fireEvent.click(screen.getByRole('button', { name: 'Download Bootable ZIP' }))
    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toBe('Download failed: a backup is running')
  })

  it('reports the safeguard switch change', async () => {
    const onautostartchange = vi.fn()
    render(FlashRestorePanel, { pointId: 5, itemName: 'Flash Drive', onautostartchange })
    const sw = screen.getByRole('switch', { name: 'Set startArray to no in config/disk.cfg' })
    expect(sw.getAttribute('aria-checked')).toBe('true')
    await fireEvent.click(sw)
    expect(onautostartchange).toHaveBeenCalledWith(false)
  })
})
