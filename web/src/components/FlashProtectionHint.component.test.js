import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import FlashProtectionHint from './FlashProtectionHint.svelte'

const flashItem = (state) => ({ key: 'folder:Flash Drive', type: 'folder', name: 'Flash Drive', group: 'flash', state })

describe('FlashProtectionHint', () => {
  it('appears when the Flash Drive is in no backup job', () => {
    render(FlashProtectionHint, { protection: { known: true, groups: { flash: [flashItem('unprotected')] } } })
    expect(screen.getByText('Your flash drive is not backed up')).toBeTruthy()
    expect(screen.getByRole('link', { name: /Add the Flash Drive to a backup job/ }).getAttribute('href')).toBe('#/jobs')
  })

  it('stays hidden when protected, pending, unknown or not tracked', () => {
    for (const protection of [
      { known: true, groups: { flash: [flashItem('protected')] } },
      { known: true, groups: { flash: [flashItem('pending')] } },
      { known: false, groups: { flash: [flashItem('unprotected')] } },
      { known: true, groups: { flash: [] } },
      { known: true, groups: {} },
    ]) {
      const { unmount } = render(FlashProtectionHint, { protection })
      expect(screen.queryByText('Your flash drive is not backed up')).toBeNull()
      unmount()
    }
  })
})
