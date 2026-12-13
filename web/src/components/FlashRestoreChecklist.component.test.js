import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import FlashRestoreChecklist from './FlashRestoreChecklist.svelte'

describe('FlashRestoreChecklist', () => {
  it('covers super.dat, the startArray safeguard and the licence key', () => {
    const { container } = render(FlashRestoreChecklist, { disableAutostart: true })
    expect(screen.getByRole('heading', { name: 'Guided Flash Restore Checklist' })).toBeTruthy()
    const superDat = container.querySelector('[data-check="super-dat"]').textContent
    expect(superDat).toContain('config/super.dat')
    expect(superDat).toContain('Main')
    expect(superDat).toMatch(/parity and data slot/)
    const start = container.querySelector('[data-check="start-array"]').textContent
    expect(start).toContain('startArray="no"')
    expect(start).toContain('Restore Point is not changed')
    expect(container.querySelector('[data-check="licence"]').textContent).toContain('Tools → Registration → Replace key')
  })

  it('warns when the startArray safeguard is off', () => {
    const { container } = render(FlashRestoreChecklist, { disableAutostart: false })
    expect(container.querySelector('[data-check="start-array"]').textContent).toContain('The safeguard is off')
  })
})
