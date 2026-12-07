import { render, screen, fireEvent, waitFor } from '@testing-library/svelte'
import { describe, it, expect, vi, beforeEach } from 'vitest'

vi.mock('../lib/api.js', () => ({
  api: {
    browseFiles: vi.fn(),
  },
}))

import { api } from '../lib/api.js'
import FileBrowser from './FileBrowser.svelte'

describe('FileBrowser', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('browses directories and selects a file via api.browseFiles', async () => {
    api.browseFiles
      .mockResolvedValueOnce({
        path: '',
        entries: [
          { name: 'boot', path: '/boot', is_dir: true },
          { name: 'mnt', path: '/mnt', is_dir: true },
        ],
      })
      .mockResolvedValueOnce({
        path: '/boot/config/plugins/appdata.backup',
        entries: [
          { name: 'config.json', path: '/boot/config/plugins/appdata.backup/config.json', is_dir: false },
        ],
      })

    const onselect = vi.fn()
    render(FileBrowser, {
      props: {
        value: '',
        label: 'Config file path',
        title: 'Select Config File',
        placeholder: '/boot/config/plugins/appdata.backup/config.json',
        ariaLabel: 'Browse config file',
        onselect,
      },
    })

    const input = screen.getByLabelText('Config file path')
    expect(input.getAttribute('placeholder')).toBe('/boot/config/plugins/appdata.backup/config.json')

    await fireEvent.click(screen.getByRole('button', { name: 'Browse config file' }))

    await waitFor(() => {
      expect(api.browseFiles).toHaveBeenCalledWith('', { includeZfs: false })
      expect(screen.getByRole('heading', { name: 'Select Config File' })).toBeTruthy()
      expect(screen.getByText('boot')).toBeTruthy()
    })

    await fireEvent.click(screen.getByText('boot'))

    await waitFor(() => {
      expect(api.browseFiles).toHaveBeenCalledWith('/boot', { includeZfs: false })
      expect(screen.getByText('config.json')).toBeTruthy()
    })

    await fireEvent.click(screen.getByText('config.json'))

    await waitFor(() => {
      expect(onselect).toHaveBeenCalledWith('/boot/config/plugins/appdata.backup/config.json')
      expect(input.value).toBe('/boot/config/plugins/appdata.backup/config.json')
      expect(screen.queryByRole('heading', { name: 'Select Config File' })).toBeNull()
    })
  })

  it('falls back to root listing when parent directory of current value fails to load', async () => {
    api.browseFiles
      .mockRejectedValueOnce(new Error('not found'))
      .mockResolvedValueOnce({
        path: '',
        entries: [{ name: 'boot', path: '/boot', is_dir: true }],
      })

    render(FileBrowser, {
      props: {
        value: '/missing/dir/config.json',
        label: 'Config file path',
        ariaLabel: 'Browse config file',
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Browse config file' }))

    await waitFor(() => {
      expect(api.browseFiles).toHaveBeenNthCalledWith(1, '/missing/dir', { includeZfs: false })
      expect(api.browseFiles).toHaveBeenNthCalledWith(2, '', { includeZfs: false })
      expect(screen.getByText('boot')).toBeTruthy()
    })
  })

  it('supports breadcrumb navigation, clear button, and disabled state', async () => {
    api.browseFiles
      .mockResolvedValueOnce({
        path: '/boot/config',
        entries: [],
      })
      .mockResolvedValueOnce({
        path: '/boot',
        entries: [{ name: 'config', path: '/boot/config', is_dir: true }],
      })

    const onselect = vi.fn()
    const { rerender } = render(FileBrowser, {
      props: {
        value: '/boot/config/file.json',
        label: 'Config file path',
        ariaLabel: 'Browse config file',
        onselect,
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Browse config file' }))

    await waitFor(() => {
      expect(screen.getByText('Empty directory')).toBeTruthy()
    })

    await fireEvent.click(screen.getByRole('button', { name: 'boot' }))
    await waitFor(() => {
      expect(api.browseFiles).toHaveBeenCalledWith('/boot', { includeZfs: false })
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    await waitFor(() => {
      expect(screen.queryByRole('heading', { name: 'Select File' })).toBeNull()
    })

    // Clear button clears the value
    await fireEvent.click(screen.getByRole('button', { name: 'Clear' }))
    expect(screen.getByLabelText('Config file path').value).toBe('')
    expect(onselect).toHaveBeenCalledWith('')

    // Disabled state disables input and browse button
    await rerender({ value: '', label: 'Config file path', ariaLabel: 'Browse config file', disabled: true })
    expect(screen.getByLabelText('Config file path').disabled).toBe(true)
    expect(screen.getByRole('button', { name: 'Browse config file' }).disabled).toBe(true)
  })
})
