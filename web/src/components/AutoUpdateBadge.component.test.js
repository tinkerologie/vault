// Backup Run item badge for the post-backup auto-update (#801).
import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import AutoUpdateBadge from './AutoUpdateBadge.svelte'

describe('AutoUpdateBadge', () => {
  it('labels an update with the old and new digests', () => {
    render(AutoUpdateBadge, {
      item: { auto_update: { status: 'updated', old_digest: 'sha256:aaaaaaaaaaaa', new_digest: 'sha256:bbbbbbbbbbbb' } },
    })
    const badge = screen.getByText('Updated')
    expect(badge.getAttribute('title')).toMatch(/sha256:aaaaaaaaaaaa → sha256:bbbbbbbbbbbb/)
    expect(badge.closest('[data-auto-update]').getAttribute('data-auto-update')).toBe('updated')
  })

  it('explains a rollback in text, not colour alone', () => {
    render(AutoUpdateBadge, { item: { auto_update: { status: 'rolled_back', error: 'health check failed: exit code 1' } } })
    const badge = screen.getByText('Rolled back').closest('[data-auto-update]')
    expect(badge.getAttribute('title')).toMatch(/health check failed: exit code 1/)
    expect(badge.textContent).toMatch(/runs its previous image again/)
    expect(badge.textContent).toMatch(/appdata is not rolled back.*Restore Point/)
  })

  it('labels a failed update', () => {
    render(AutoUpdateBadge, { item: { auto_update: { status: 'failed', error: 'renaming the original back failed' } } })
    expect(screen.getByText('Update failed').closest('[data-auto-update]').getAttribute('title')).toMatch(/renaming the original back failed/)
  })

  it('says when a failed update left the container stopped', () => {
    render(AutoUpdateBadge, { item: { auto_update: { status: 'failed', error: 'port in use', container_down: true } } })
    const badge = screen.getByText('Update failed: stopped').closest('[data-auto-update]')
    expect(badge.textContent).toMatch(/not running: start it from the Docker tab/)
  })

  it('renders nothing for up to date, skipped or no update', () => {
    for (const item of [{ auto_update: { status: 'up_to_date' } }, { auto_update: { status: 'skipped', reason: 'x' } }, {}]) {
      const { container, unmount } = render(AutoUpdateBadge, { item })
      expect(container.textContent.trim()).toBe('')
      unmount()
    }
  })
})
