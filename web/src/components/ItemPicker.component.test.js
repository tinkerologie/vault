import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import ItemPicker from './ItemPicker.svelte'
import { api } from '../lib/api.js'

vi.mock('../lib/api.js', () => ({
  api: {
    listContainers: vi.fn(),
    listVMs: vi.fn(),
    listFolders: vi.fn(),
    listPlugins: vi.fn(),
    listZFSDatasets: vi.fn(),
    pathExists: vi.fn(),
    browse: vi.fn(),
  },
}))

beforeEach(() => {
  vi.clearAllMocks()
  api.listContainers.mockResolvedValue({
    available: true,
    items: [
      { name: 'plex', type: 'container', settings: {} },
      { name: 'pg-drill', type: 'container', settings: {} },
      { name: 'sonarr', type: 'container', settings: {} },
    ],
  })
  api.listVMs.mockResolvedValue({ available: false, items: [] })
  api.listFolders.mockResolvedValue({ available: true, items: [] })
  api.listPlugins.mockResolvedValue({ available: false, items: [] })
  api.listZFSDatasets.mockResolvedValue({ available: false, items: [] })
})

describe('ItemPicker select all (#856)', () => {
  it('counts and toggles only the containers it can select, a drill target left out', async () => {
    render(ItemPicker, { items: [], blockedContainers: { 'pg-drill': 'pg-drill is a drill target' } })
    const selectAll = await screen.findByRole('button', { name: 'Select all (2)' })
    await fireEvent.click(selectAll)
    const deselect = await screen.findByRole('button', { name: 'Deselect all (2)' })
    const pressed = () => screen.getAllByRole('button').filter((b) => b.getAttribute('aria-pressed') === 'true').map((b) => b.textContent)
    expect(pressed().some((t) => t.includes('plex'))).toBe(true)
    expect(pressed().some((t) => t.includes('sonarr'))).toBe(true)
    expect(pressed().some((t) => t.includes('pg-drill'))).toBe(false)
    await fireEvent.click(deselect)
    expect(await screen.findByRole('button', { name: 'Select all (2)' })).toBeTruthy()
    expect(pressed()).toEqual([])
  })
})

describe('ItemPicker folders with one name (#1037)', () => {
  const folderItem = (path) => ({ item_type: 'folder', item_name: 'data', item_id: path, settings: JSON.stringify({ path, preset: '' }) })
  const lastItems = (onchange) => onchange.mock.calls.at(-1)[0].map((i) => [i.item_name, i.item_id])

  async function addFolder(path) {
    await fireEvent.click(await screen.findByRole('button', { name: 'Add Custom Folder' }))
    await fireEvent.input(screen.getByLabelText('Custom folder path'), { target: { value: path } })
    await fireEvent.click(screen.getByRole('button', { name: 'Add Folder' }))
  }

  beforeEach(() => {
    api.browse.mockResolvedValue({ path: '/mnt', entries: [] })
    api.pathExists.mockResolvedValue({ exists: true, is_dir: true })
  })

  it('keeps both folders, the second under a name of its own', async () => {
    const onchange = vi.fn()
    render(ItemPicker, { items: [folderItem('/mnt/user/a/data')], allowedTypes: ['folders'], onchange })
    await addFolder('/mnt/user/b/data')
    await waitFor(() => expect(lastItems(onchange)).toEqual([['data', '/mnt/user/a/data'], ['b-data', '/mnt/user/b/data']]))
    await addFolder('/mnt/cache/b/data')
    await waitFor(() => expect(lastItems(onchange)).toHaveLength(3))
    expect(lastItems(onchange)[2]).toEqual(['cache-b-data', '/mnt/cache/b/data'])
  })

  it('does not reuse the name of a selected container', async () => {
    const onchange = vi.fn()
    render(ItemPicker, { items: [{ item_type: 'container', item_name: 'plex', item_id: 'x', settings: '{}' }], allowedTypes: ['folders', 'containers'], onchange })
    await addFolder('/mnt/user/appdata/plex')
    await waitFor(() => expect(lastItems(onchange)).toEqual([['plex', 'x'], ['appdata-plex', '/mnt/user/appdata/plex']]))
  })

  it('says so when the same folder is added again', async () => {
    const onchange = vi.fn()
    render(ItemPicker, { items: [folderItem('/mnt/user/a/data')], allowedTypes: ['folders'], onchange })
    await addFolder('/mnt/user/a/data/')
    expect(await screen.findByText('This folder is already selected.')).toBeTruthy()
    expect(onchange).not.toHaveBeenCalled()
  })

  it('names the folder it leaves out of a Job that already has two of one name', async () => {
    const onchange = vi.fn()
    render(ItemPicker, { items: [folderItem('/mnt/user/a/data'), folderItem('/mnt/user/b/data')], allowedTypes: ['folders'], onchange })
    expect(await screen.findByText(/another selected item has the same name: \/mnt\/user\/b\/data/)).toBeTruthy()
    expect(lastItems(onchange)).toEqual([['data', '/mnt/user/a/data']])
  })
})
