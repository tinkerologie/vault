// No Offsite Copy warning (#785): shown from the health summary, with the
// acknowledge action and, where asked for, a way to withdraw it.
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import { fireEvent } from '@testing-library/dom'

const api = vi.hoisted(() => ({
  updateSettings: vi.fn(async () => ({})),
}))

vi.mock('../lib/api.js', () => ({ api }))

import OffsiteCopyWarning from './OffsiteCopyWarning.svelte'

const warning = (extra = {}) => ({
  no_offsite_copy: true,
  offsite_copy: { retained_restore_points: 4, offsite_restore_points: 0, acknowledged: false, read_only: false, no_offsite_copy: true },
  ...extra,
})

const acknowledged = () => ({
  no_offsite_copy: false,
  offsite_copy: { retained_restore_points: 4, offsite_restore_points: 0, acknowledged: true, read_only: false, no_offsite_copy: false },
})

describe('OffsiteCopyWarning', () => {
  beforeEach(() => vi.clearAllMocks())

  it('renders nothing when there is no warning', () => {
    const { container } = render(OffsiteCopyWarning, { summary: { no_offsite_copy: false, offsite_copy: { acknowledged: false } } })
    expect(container.textContent.trim()).toBe('')
  })

  it('renders nothing without a summary', () => {
    const { container } = render(OffsiteCopyWarning, { summary: null })
    expect(container.textContent.trim()).toBe('')
  })

  it('names the problem in text, not colour alone, and links to Storage', () => {
    render(OffsiteCopyWarning, { summary: warning() })
    expect(screen.getByRole('heading', { name: 'No offsite copy' })).toBeTruthy()
    expect(screen.getByText(/4 Restore Points/)).toBeTruthy()
    expect(screen.getByRole('link', { name: /offsite Destination/ }).getAttribute('href')).toBe('#/storage')
  })

  it('acknowledges an external offsite copy and reports the change', async () => {
    const onchange = vi.fn()
    render(OffsiteCopyWarning, { summary: warning(), onchange })
    await fireEvent.click(screen.getByRole('button', { name: /copied offsite outside Vault/ }))
    expect(api.updateSettings).toHaveBeenCalledWith({ offsite_copy_acknowledged: 'true' })
    await vi.waitFor(() => expect(onchange).toHaveBeenCalledWith(true))
  })

  it('shows the error when the acknowledgement cannot be saved', async () => {
    api.updateSettings.mockRejectedValueOnce(new Error('database is locked'))
    const onchange = vi.fn()
    render(OffsiteCopyWarning, { summary: warning(), onchange })
    await fireEvent.click(screen.getByRole('button', { name: /copied offsite outside Vault/ }))
    expect((await screen.findByRole('alert')).textContent).toContain('database is locked')
    expect(onchange).not.toHaveBeenCalled()
  })

  it('hides the acknowledged note unless asked to show it', () => {
    const { container } = render(OffsiteCopyWarning, { summary: acknowledged() })
    expect(container.textContent.trim()).toBe('')
  })

  it('lets the operator withdraw the acknowledgement', async () => {
    const onchange = vi.fn()
    render(OffsiteCopyWarning, { summary: acknowledged(), showAcknowledged: true, onchange })
    expect(screen.getByText(/You confirmed your backups are copied offsite outside Vault/)).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: 'Show the warning again' }))
    expect(api.updateSettings).toHaveBeenCalledWith({ offsite_copy_acknowledged: 'false' })
    await vi.waitFor(() => expect(onchange).toHaveBeenCalledWith(false))
  })
})
