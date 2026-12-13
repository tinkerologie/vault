// Cold VM backup shutdown options (#836): graceful shutdown timeout and what
// to do when the guest does not shut down.
import { describe, expect, it } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
import VMShutdownOptions from './VMShutdownOptions.svelte'

describe('VMShutdownOptions', () => {
  it('shows the timeout in seconds, bounded to 30-3600', () => {
    render(VMShutdownOptions, { timeout: 300, policy: 'force' })
    const input = screen.getByLabelText(/Graceful shutdown timeout/i)
    expect(input.value).toBe('300')
    expect(input.getAttribute('min')).toBe('30')
    expect(input.getAttribute('max')).toBe('3600')
  })

  it('offers both failure policies, force selected by default', async () => {
    render(VMShutdownOptions, { timeout: 300, policy: 'force' })
    const group = screen.getByRole('radiogroup', { name: /If graceful shutdown fails/i })
    expect(group).toBeTruthy()
    const force = screen.getByRole('radio', { name: /Force power-off and continue/i })
    const abort = screen.getByRole('radio', { name: /Abort backup and notify/i })
    expect(force.checked).toBe(true)
    await fireEvent.click(abort)
    expect(abort.checked).toBe(true)
  })

  it('flags an out-of-range timeout and keeps the last valid value', async () => {
    render(VMShutdownOptions, { timeout: 300, policy: 'force' })
    const input = screen.getByLabelText(/Graceful shutdown timeout/i)
    await fireEvent.change(input, { target: { value: '10' } })
    expect(input.getAttribute('aria-invalid')).toBe('true')
    expect(screen.getByText(/whole number of seconds from 30 to 3600/i)).toBeTruthy()
    await fireEvent.change(input, { target: { value: '900' } })
    expect(input.getAttribute('aria-invalid')).toBe('false')
    expect(screen.queryByText(/whole number of seconds from 30 to 3600/i)).toBeNull()
  })
})
