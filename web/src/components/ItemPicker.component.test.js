import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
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
