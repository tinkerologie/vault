// Job-level Snapshot-and-Resume toggle and its wizard hint (#799).
import { describe, expect, it } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
import SnapshotResumeOption from './SnapshotResumeOption.svelte'

describe('SnapshotResumeOption', () => {
  it('is off by default and labelled', () => {
    render(SnapshotResumeOption, {})
    const sw = screen.getByRole('checkbox', { name: 'Snapshot-and-Resume' })
    expect(sw.checked).toBe(false)
  })

  it('hints when the appdata share is on ZFS and the toggle is off', async () => {
    render(SnapshotResumeOption, { snapshotFilesystem: 'zfs' })
    expect(screen.getByTestId('snapshot-resume-hint').textContent).toMatch(/on a ZFS pool/)
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Snapshot-and-Resume' }))
    expect(screen.queryByTestId('snapshot-resume-hint')).toBeNull()
  })

  it('names btrfs and stays quiet when nothing eligible was found', () => {
    const { unmount } = render(SnapshotResumeOption, { snapshotFilesystem: 'btrfs' })
    expect(screen.getByTestId('snapshot-resume-hint').textContent).toMatch(/on a btrfs pool/)
    unmount()
    render(SnapshotResumeOption, { snapshotFilesystem: '' })
    expect(screen.queryByTestId('snapshot-resume-hint')).toBeNull()
  })

  it('explains that Stop all containers does not use it', () => {
    render(SnapshotResumeOption, { enabled: true, containerMode: 'stop_all' })
    expect(screen.getByRole('note').textContent).toMatch(/Not used with Stop all containers/)
  })
})
