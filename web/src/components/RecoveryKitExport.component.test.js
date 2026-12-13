import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import RecoveryKitExport from './RecoveryKitExport.svelte'
import { api } from '../lib/api.js'

vi.mock('../lib/api.js', () => ({
  api: {
    exportRecoveryKit: vi.fn(async () => ({ blob: new Blob(['PK']), filename: 'vault-dr-kit-Tower-2026-12-13.zip' })),
  },
}))

let clicked
beforeEach(() => {
  vi.clearAllMocks()
  clicked = []
  URL.createObjectURL = vi.fn(() => 'blob:kit')
  URL.revokeObjectURL = vi.fn()
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function () { clicked.push(this.download) })
})
afterEach(() => vi.restoreAllMocks())

async function openDialog() {
  await fireEvent.click(screen.getByRole('button', { name: 'Export Disaster Recovery Kit' }))
  return screen.findByRole('dialog', { name: 'Export Disaster Recovery Kit' })
}

describe('RecoveryKitExport', () => {
  it('exports without vault.key by default and downloads the ZIP', async () => {
    const onexported = vi.fn()
    render(RecoveryKitExport, { remote: false, onexported })
    const dialog = await openDialog()
    const box = within(dialog).getByRole('checkbox', { name: 'Include vault.key' })
    expect(box.checked).toBe(false)
    expect(box.disabled).toBe(false)
    expect(within(dialog).getByText(/never includes storage passwords/i)).toBeTruthy()

    await fireEvent.click(within(dialog).getByRole('button', { name: 'Export kit' }))
    await waitFor(() => expect(onexported).toHaveBeenCalledWith({ includedServerKey: false }))
    expect(api.exportRecoveryKit).toHaveBeenCalledWith(false)
    expect(clicked).toEqual(['vault-dr-kit-Tower-2026-12-13.zip'])
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    expect(screen.getByRole('status').textContent).toMatch(/Disaster Recovery Kit downloaded/)
  })

  it('includes vault.key only when ticked, with a warning', async () => {
    const onexported = vi.fn()
    render(RecoveryKitExport, { remote: false, onexported })
    const dialog = await openDialog()
    await fireEvent.click(within(dialog).getByRole('checkbox', { name: 'Include vault.key' }))
    expect(within(dialog).getByText(/Anyone with this ZIP/)).toBeTruthy()
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Export kit' }))
    await waitFor(() => expect(onexported).toHaveBeenCalledWith({ includedServerKey: true }))
    expect(api.exportRecoveryKit).toHaveBeenCalledWith(true)
  })

  it('disables vault.key with an explanation on a remote API-key session', async () => {
    render(RecoveryKitExport, { remote: true })
    const dialog = await openDialog()
    const box = within(dialog).getByRole('checkbox', { name: 'Include vault.key' })
    expect(box.disabled).toBe(true)
    expect(box.checked).toBe(false)
    const reason = within(dialog).getByText(/only from the Unraid server/)
    expect(box.getAttribute('aria-describedby')).toBe(reason.id)
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Export kit' }))
    await waitFor(() => expect(api.exportRecoveryKit).toHaveBeenCalledWith(false))
  })

  it('keeps the dialog open and reports a failure', async () => {
    api.exportRecoveryKit.mockRejectedValueOnce(Object.assign(new Error('Too Many Requests'), { status: 429 }))
    const onexported = vi.fn()
    render(RecoveryKitExport, { remote: false, onexported })
    const dialog = await openDialog()
    await fireEvent.click(within(dialog).getByRole('checkbox', { name: 'Include vault.key' }))
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Export kit' }))
    expect((await within(dialog).findByRole('alert')).textContent).toMatch(/Too Many Requests/)
    expect(onexported).not.toHaveBeenCalled()
    expect(clicked).toEqual([])
    expect(within(dialog).getByRole('button', { name: 'Export kit' }).disabled).toBe(false)
  })

  it('resets the opt-in each time the dialog opens and can be cancelled', async () => {
    render(RecoveryKitExport, { remote: false })
    let dialog = await openDialog()
    await fireEvent.click(within(dialog).getByRole('checkbox', { name: 'Include vault.key' }))
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }))
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    dialog = await openDialog()
    expect(within(dialog).getByRole('checkbox', { name: 'Include vault.key' }).checked).toBe(false)
    expect(api.exportRecoveryKit).not.toHaveBeenCalled()
  })

  it('shows when a kit was last exported', () => {
    render(RecoveryKitExport, { remote: false, exportedAt: '2026-12-01T10:00:00Z' })
    expect(screen.getByText(/Last exported/)).toBeTruthy()
  })

  it('says when no kit has been exported yet', () => {
    render(RecoveryKitExport, { remote: false })
    expect(screen.getByText(/No kit exported yet/)).toBeTruthy()
  })
})
