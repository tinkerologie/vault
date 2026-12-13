// Per-item SQLite Online Backup switch (#791): on by default for a container
// kept running, an opt-in for stopped containers and folder items.
import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
import SQLiteBackupToggle from './SQLiteBackupToggle.svelte'

const box = (name) => screen.getByRole('checkbox', { name: new RegExp(`SQLite Online Backup for ${name}`, 'i') })

describe('SQLiteBackupToggle', () => {
  it('is on by default for a container kept running, and opting out stores false', async () => {
    const onchange = vi.fn()
    render(SQLiteBackupToggle, { name: 'plex', itemType: 'container', settings: { no_stop: true }, onchange })
    expect(box('plex').checked).toBe(true)
    expect(screen.getByText(/on by default while the container keeps running/i)).toBeTruthy()
    await fireEvent.click(box('plex'))
    expect(onchange).toHaveBeenCalledWith(false)
  })

  it('shows a saved opt-out and returns to the default when switched back on', async () => {
    const onchange = vi.fn()
    render(SQLiteBackupToggle, { name: 'plex', itemType: 'container', settings: { no_stop: true, sqlite_online_backup: false }, onchange })
    expect(box('plex').checked).toBe(false)
    await fireEvent.click(box('plex'))
    expect(onchange).toHaveBeenCalledWith(null)
  })

  it('is an opt-in for a stopped container', async () => {
    const onchange = vi.fn()
    render(SQLiteBackupToggle, { name: 'sonarr', itemType: 'container', settings: {}, onchange })
    expect(box('sonarr').checked).toBe(false)
    expect(screen.queryByText(/on by default/i)).toBeNull()
    await fireEvent.click(box('sonarr'))
    expect(onchange).toHaveBeenCalledWith(true)
  })

  it('is an opt-in for a folder item, even one carrying no_stop', async () => {
    const onchange = vi.fn()
    render(SQLiteBackupToggle, { name: 'appdata', itemType: 'folder', settings: { no_stop: true }, onchange })
    expect(box('appdata').checked).toBe(false)
    await fireEvent.click(box('appdata'))
    expect(onchange).toHaveBeenCalledWith(true)
  })

  it('shows a saved folder opt-in', () => {
    render(SQLiteBackupToggle, { name: 'appdata', itemType: 'folder', settings: { sqlite_online_backup: true }, onchange: vi.fn() })
    expect(box('appdata').checked).toBe(true)
  })
})
