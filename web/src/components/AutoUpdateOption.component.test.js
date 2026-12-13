// Job-level post-backup auto-update toggle (#801).
import { describe, expect, it } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
import AutoUpdateOption from './AutoUpdateOption.svelte'

describe('AutoUpdateOption', () => {
  it('is off by default and carries a safety note', () => {
    render(AutoUpdateOption)
    const toggle = screen.getByRole('checkbox', { name: 'Auto-update containers after backup' })
    expect(toggle.checked).toBe(false)
    const help = document.getElementById(toggle.getAttribute('aria-describedby').split(' ')[0])
    expect(help.textContent).toMatch(/rolls back/)
    expect(help.textContent).toMatch(/Docker Compose/)
    expect(help.textContent).toMatch(/digest/)
    // The rollback restores the image, not the data.
    expect(document.body.textContent).toMatch(/not the appdata[\s\S]*Restore Point/)
  })

  it('bounds the observation window to 30-300 seconds', async () => {
    render(AutoUpdateOption, { enabled: true, observeSeconds: 60 })
    const input = screen.getByLabelText(/Keep running for/i)
    expect(input.value).toBe('60')
    await fireEvent.change(input, { target: { value: '5' } })
    expect(input.value).toBe('30')
    await fireEvent.change(input, { target: { value: '9000' } })
    expect(input.value).toBe('300')
    await fireEvent.change(input, { target: { value: '' } })
    expect(input.value).toBe('30')
  })

  it('hides the observation window while off', () => {
    render(AutoUpdateOption)
    expect(screen.queryByLabelText(/Keep running for/i)).toBeNull()
  })

  it('turns on', async () => {
    render(AutoUpdateOption)
    const toggle = screen.getByRole('checkbox', { name: 'Auto-update containers after backup' })
    await fireEvent.click(toggle)
    expect(toggle.checked).toBe(true)
  })
})
