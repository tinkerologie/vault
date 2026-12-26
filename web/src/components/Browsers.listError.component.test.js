// A folder that cannot be listed is an error, not an empty folder, and the root
// listing is not a folder to select (#1053).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'

const api = vi.hoisted(() => ({ browse: vi.fn(), browseFiles: vi.fn() }))
vi.mock('../lib/api.js', () => ({ api }))

import FileBrowser from './FileBrowser.svelte'
import PathBrowser from './PathBrowser.svelte'
import ScriptBrowser from './ScriptBrowser.svelte'

const root = { path: '/mnt', entries: [{ name: 'User Shares', path: '/mnt/user', is_dir: true }] }

describe.each([
  ['PathBrowser', PathBrowser, 'browse', 'Browse directories'],
  ['ScriptBrowser', ScriptBrowser, 'browseFiles', 'Browse for script'],
  ['FileBrowser', FileBrowser, 'browseFiles', 'Browse files'],
])('%s', (_name, component, method, opener) => {
  beforeEach(() => {
    vi.resetAllMocks()
    api[method].mockResolvedValueOnce(root)
  })

  it('shows a failed listing with a Retry', async () => {
    render(component)
    await fireEvent.click(screen.getByRole('button', { name: opener }))
    api[method].mockRejectedValueOnce(new Error('permission denied'))
    await fireEvent.click(await screen.findByText('User Shares'))
    expect(await screen.findByText('permission denied')).toBeTruthy()
    expect(screen.queryByText(/No subdirectories|Empty directory/)).toBeNull()

    api[method].mockResolvedValueOnce({ path: '/mnt/user', entries: [{ name: 'data', path: '/mnt/user/data', is_dir: true }] })
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    expect(await screen.findByText('data')).toBeTruthy()
    expect(api[method].mock.lastCall[0]).toBe('/mnt/user')
  })
})

describe('PathBrowser selection', () => {
  beforeEach(() => vi.resetAllMocks())
  const select = () => screen.getByRole('button', { name: 'Select This Path' })

  it('selects a folder, but not the root listing or one that failed', async () => {
    api.browse.mockResolvedValueOnce(root)
    render(PathBrowser)
    await fireEvent.click(screen.getByRole('button', { name: 'Browse directories' }))
    await screen.findByText('User Shares')
    expect(select().disabled).toBe(true)

    api.browse.mockRejectedValueOnce(new Error('gone'))
    await fireEvent.click(screen.getByText('User Shares'))
    await screen.findByText('gone')
    expect(select().disabled).toBe(true)

    api.browse.mockResolvedValueOnce({ path: '/mnt/user', entries: [] })
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    await screen.findByText('No subdirectories')
    expect(select().disabled).toBe(false)
  })
})
