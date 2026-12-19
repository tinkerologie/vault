// InlineNotice: a status message shows a decorative icon as well as its tone colour (#930).
import { describe, expect, it } from 'vitest'
import { render } from '@testing-library/svelte'
import { createRawSnippet } from 'svelte'
import InlineNotice from './InlineNotice.svelte'
import { ICONS } from '../lib/icons.js'

const text = (t) => createRawSnippet(() => ({ render: () => `<span>${t}</span>` }))

function renderNotice(props) {
  const { container } = render(InlineNotice, { children: text('Message'), ...props })
  return container.querySelector('[data-inline-notice]')
}

describe('InlineNotice', () => {
  it.each([
    ['warning', 'text-warning', ICONS.warning],
    ['danger', 'text-danger', ICONS.error],
    ['info', 'text-info', ICONS.info],
  ])('renders the %s tone with its colour and an aria-hidden icon', (tone, cls, icon) => {
    const el = renderNotice({ tone })
    expect(el.textContent).toContain('Message')
    expect(el.className).toMatch(new RegExp(`\\b${cls}\\b`))
    const svg = el.querySelector('svg')
    expect(svg.getAttribute('aria-hidden')).toBe('true')
    expect(svg.querySelector('path').getAttribute('d')).toBe(icon)
  })

  it('falls back to the warning tone for an unknown tone', () => {
    const el = renderNotice({ tone: 'loud' })
    expect(el.className).toMatch(/\btext-warning\b/)
    expect(el.querySelector('path').getAttribute('d')).toBe(ICONS.warning)
  })

  it('passes extra classes and attributes through', () => {
    const el = renderNotice({ class: 'mt-2', role: 'status', 'data-extra': '' })
    expect(el.className).toMatch(/\bmt-2\b/)
    expect(el.getAttribute('role')).toBe('status')
    expect(el.hasAttribute('data-extra')).toBe(true)
  })
})
