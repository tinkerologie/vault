// Job-level post-backup auto-update toggle (#801).
import { describe, expect, it } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
import AutoUpdateOption from './AutoUpdateOption.svelte'

describe('AutoUpdateOption', () => {
  it('is off by default and carries a safety note', () => {
    render(AutoUpdateOption)
    const toggle = screen.getByRole('checkbox', { name: 'Auto-update containers after backup' })
    expect(toggle.checked).toBe(false)
    const help = document.getElementById(toggle.getAttribute('aria-describedby'))
    expect(help.textContent).toMatch(/rolls back/)
    expect(help.textContent).toMatch(/Docker Compose/)
    expect(help.textContent).toMatch(/digest/)
  })

  it('turns on', async () => {
    render(AutoUpdateOption)
    const toggle = screen.getByRole('checkbox', { name: 'Auto-update containers after backup' })
    await fireEvent.click(toggle)
    expect(toggle.checked).toBe(true)
  })
})
