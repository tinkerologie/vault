// Compression Guide ratings: dots are decorative, the cell says "X out of 5" (#884).
import { describe, expect, it } from 'vitest'
import { render } from '@testing-library/svelte'
import RatingDots from './RatingDots.svelte'

describe('RatingDots', () => {
  it.each([0, 3, 5])('exposes "%i out of 5" and hides the dots', (value) => {
    const { container } = render(RatingDots, { value, tone: 'success' })
    expect(container.textContent.trim()).toBe(`${value} out of 5`)
    const dots = container.querySelector('[aria-hidden="true"]')
    expect(dots).toBeTruthy()
    expect(dots.children).toHaveLength(5)
    expect(dots.querySelectorAll('.bg-success')).toHaveLength(value)
  })

  it('uses the info tone for filled dots when asked', () => {
    const { container } = render(RatingDots, { value: 2, tone: 'info' })
    expect(container.querySelectorAll('.bg-info')).toHaveLength(2)
    expect(container.querySelectorAll('.bg-surface-4')).toHaveLength(3)
  })
})
