import { render, fireEvent, waitFor } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { setApiKey } from '../lib/auth.svelte.js'
import ItemIcon from './ItemIcon.svelte'

afterEach(() => {
  setApiKey('')
  vi.restoreAllMocks()
})

describe('ItemIcon', () => {
  it('renders an Unraid icon img URL for containers and falls back to SVG on error', async () => {
    const { container } = render(ItemIcon, { props: { type: 'container', name: 'MariaDB', hasIcon: true } })
    const img = container.querySelector('img')
    expect(img).not.toBeNull()
    expect(img.getAttribute('src')).toBe('/api/v1/icons/container/MariaDB')

    await fireEvent.error(img)
    expect(container.querySelector('img')).toBeNull()
    expect(container.querySelector('svg[aria-hidden="true"]')).not.toBeNull()
  })

  it('renders an Unraid icon img URL for VMs', () => {
    const { container } = render(ItemIcon, { props: { type: 'vm', name: 'Fedora', hasIcon: true } })
    const img = container.querySelector('img')
    expect(img).not.toBeNull()
    expect(img.getAttribute('src')).toBe('/api/v1/icons/vm/Fedora')
  })

  it('fetches with X-API-Key and uses a blob URL when an API key is configured', async () => {
    setApiKey('test-secret-key')
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      /** @type {any} */ ({ ok: true, status: 200, blob: async () => new Blob(['png'], { type: 'image/png' }) }),
    )
    const createMock = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:icon-1')
    const revokeMock = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => {})

    const { container, unmount } = render(ItemIcon, { props: { type: 'container', name: 'Grafana', hasIcon: true } })
    await waitFor(() => {
      const img = container.querySelector('img')
      expect(img?.getAttribute('src')).toBe('blob:icon-1')
    })
    expect(fetchMock).toHaveBeenCalledWith(
      '/api/v1/icons/container/Grafana',
      expect.objectContaining({ headers: expect.objectContaining({ 'X-API-Key': 'test-secret-key' }) }),
    )
    expect(createMock).toHaveBeenCalled()
    unmount()
    expect(revokeMock).toHaveBeenCalledWith('blob:icon-1')
  })

  it('renders vector fallback directly for non-icon types like folder', () => {
    const { container } = render(ItemIcon, { props: { type: 'folder', name: 'appdata' } })
    expect(container.querySelector('img')).toBeNull()
    expect(container.querySelector('svg[aria-hidden="true"]')).not.toBeNull()
  })

  // An item the daemon reports without an icon never asks for one, so the
  // browser logs no 404 for it (#939).
  it.each([
    ['reported without an icon', { hasIcon: false }],
    ['not known to have an icon', {}],
  ])('renders the fallback with no icon request for an item %s', (_label, extra) => {
    setApiKey('test-secret-key')
    const fetchMock = vi.spyOn(globalThis, 'fetch')
    for (const type of ['container', 'vm']) {
      const { container, unmount } = render(ItemIcon, { props: { type, name: 'Ghost', ...extra } })
      expect(container.querySelector('img')).toBeNull()
      expect(container.querySelector('svg[aria-hidden="true"]')).not.toBeNull()
      unmount()
    }
    expect(fetchMock).not.toHaveBeenCalled()
  })
})
