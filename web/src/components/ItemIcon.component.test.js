import { render, fireEvent } from '@testing-library/svelte'
import { describe, expect, it } from 'vitest'
import ItemIcon from './ItemIcon.svelte'

describe('ItemIcon', () => {
  it('renders an Unraid icon img URL for containers and falls back to SVG on error', async () => {
    const { container } = render(ItemIcon, { props: { type: 'container', name: 'MariaDB' } })
    const img = container.querySelector('img')
    expect(img).not.toBeNull()
    expect(img.getAttribute('src')).toBe('/api/v1/icons/container/MariaDB')

    await fireEvent.error(img)
    expect(container.querySelector('img')).toBeNull()
    expect(container.querySelector('svg[aria-hidden="true"]')).not.toBeNull()
  })

  it('renders an Unraid icon img URL for VMs', () => {
    const { container } = render(ItemIcon, { props: { type: 'vm', name: 'Fedora' } })
    const img = container.querySelector('img')
    expect(img).not.toBeNull()
    expect(img.getAttribute('src')).toBe('/api/v1/icons/vm/Fedora')
  })

  it('renders vector fallback directly for non-icon types like folder', () => {
    const { container } = render(ItemIcon, { props: { type: 'folder', name: 'appdata' } })
    expect(container.querySelector('img')).toBeNull()
    expect(container.querySelector('svg[aria-hidden="true"]')).not.toBeNull()
  })
})
