// Backup Run item badge for Snapshot-and-Resume (#799).
import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import SnapshotResumeBadge from './SnapshotResumeBadge.svelte'

describe('SnapshotResumeBadge', () => {
  it('labels a ZFS snapshot with the downtime', () => {
    render(SnapshotResumeBadge, { item: { snapshot_mode: 'zfs', container_downtime_ms: 2400 } })
    const badge = screen.getByText('ZFS Snapshot')
    expect(badge.getAttribute('title')).toMatch(/container down for 2.4s/)
  })

  it('labels a btrfs snapshot', () => {
    render(SnapshotResumeBadge, { item: { snapshot_mode: 'btrfs' } })
    expect(screen.getByText('btrfs Snapshot').getAttribute('title')).toMatch(/read-only snapshot\.$/)
  })

  it('explains a fallback in text, not colour alone', () => {
    render(SnapshotResumeBadge, {
      item: { snapshot_mode: 'fallback', snapshot_fallback_reason: '/mnt/user/media spans 2 disks or pools', container_downtime_ms: 90000 },
    })
    const badge = screen.getByText('Fallback')
    expect(badge.getAttribute('title')).toMatch(/spans 2 disks or pools\. Backed up while stopped \(down for 1m 30s\)/)
    expect(badge.textContent).toMatch(/Snapshot-and-Resume not used/)
  })

  it('renders nothing for disabled or missing modes', () => {
    const { container } = render(SnapshotResumeBadge, { item: { snapshot_mode: 'disabled' } })
    expect(container.textContent.trim()).toBe('')
    const other = render(SnapshotResumeBadge, { item: {} })
    expect(other.container.textContent.trim()).toBe('')
  })
})
