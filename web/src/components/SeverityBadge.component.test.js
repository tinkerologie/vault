// Anomaly severity reads as an icon plus a word, never colour alone (#884).
import { describe, expect, it } from 'vitest'
import { render } from '@testing-library/svelte'
import SeverityBadge from './SeverityBadge.svelte'

describe('SeverityBadge', () => {
  it.each([
    ['critical', 'Critical'],
    ['warning', 'Warning'],
    ['info', 'Info'],
  ])('shows a visible %s label with a decorative icon', (severity, label) => {
    const { container } = render(SeverityBadge, { severity })
    const badge = container.querySelector('[data-severity]')
    expect(badge.getAttribute('data-severity')).toBe(severity)
    expect(badge.textContent.trim()).toBe(label)
    const icon = badge.querySelector('svg')
    expect(icon).toBeTruthy()
    expect(icon.getAttribute('aria-hidden')).toBe('true')
  })

  it('gives each severity a different icon shape', () => {
    const paths = ['critical', 'warning', 'info'].map((severity) => {
      const { container } = render(SeverityBadge, { severity })
      return container.querySelector('svg path').getAttribute('d')
    })
    expect(new Set(paths).size).toBe(3)
  })

  it('falls back to Info for an unknown severity', () => {
    const { container } = render(SeverityBadge, { severity: 'bogus' })
    expect(container.querySelector('[data-severity]').textContent.trim()).toBe('Info')
  })
})
