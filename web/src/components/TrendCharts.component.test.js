// History trend charts (#690): readable HTML axis labels, keyboard-reachable
// bars, a data table for screen readers, and a message instead of nothing.
import { describe, expect, it } from 'vitest'
import { fireEvent, render, screen, within } from '@testing-library/svelte'
import SizeChart from './SizeChart.svelte'
import DurationChart from './DurationChart.svelte'

const GB = 1024 ** 3
const sizeBuckets = ['2026-10-01', '2026-10-02', '2026-10-03'].map((day, i) => ({
  start: `${day}T12:00:00Z`,
  total_bytes: (i + 2) * GB,
  categories: { containers: GB, vms: (i + 1) * GB },
}))
const durationBuckets = ['2026-10-01', '2026-10-02'].map((day, i) => ({
  start: `${day}T12:00:00Z`, avg_duration_seconds: 600 * (i + 1), run_count: i + 1,
}))

describe('SizeChart', () => {
  it('lets Tab reach each bar and shows its breakdown on focus', async () => {
    const { container } = render(SizeChart, { buckets: sizeBuckets })
    const bars = screen.getAllByRole('img')
    expect(bars).toHaveLength(3)
    for (const bar of bars) expect(bar.getAttribute('tabindex')).toBe('0')
    expect(bars[0].getAttribute('aria-label')).toMatch(/2 GB total \(Containers 1 GB, VMs 1 GB\)/)

    expect(container.querySelector('[data-chart-tooltip]')).toBeNull()
    await fireEvent.focus(bars[1])
    const tooltip = /** @type {HTMLElement} */ (container.querySelector('[data-chart-tooltip]'))
    expect(tooltip.textContent).toContain('3 GB total')
    await fireEvent.blur(bars[1])
    expect(container.querySelector('[data-chart-tooltip]')).toBeNull()
  })

  it('exposes a table with date, total and category columns', () => {
    render(SizeChart, { buckets: sizeBuckets })
    const table = screen.getByRole('table', { name: 'Backup size by date' })
    const headers = within(table).getAllByRole('columnheader').map((th) => th.textContent)
    expect(headers).toEqual(['Date', 'Total', 'Containers', 'VMs'])
    expect(within(table).getAllByRole('row')).toHaveLength(4)
  })

  it('draws axis labels as HTML text, not scaled SVG text', () => {
    const { container } = render(SizeChart, { buckets: sizeBuckets })
    expect(container.querySelector('svg text')).toBeNull()
    expect(container.querySelectorAll('[data-axis-label]').length).toBeGreaterThan(3)
  })

  it('does not hide the bars behind aria-hidden', () => {
    const { container } = render(SizeChart, { buckets: sizeBuckets })
    const svg = /** @type {Element} */ (container.querySelector('svg[role="group"]'))
    expect(svg.getAttribute('aria-hidden')).toBeNull()
    expect(svg.closest('[role="img"]')).toBeNull()
  })

  it('colours each category with its own hue, the same in the legend and the bars (#937)', () => {
    const all = sizeBuckets.map((b) => ({ ...b, categories: { containers: GB, vms: GB, folders: GB, flash: GB, other: GB }, total_bytes: 5 * GB }))
    const { container } = render(SizeChart, { buckets: all })
    const expected = {
      containers: 'var(--color-hue-blue-bg)',
      vms: 'var(--color-hue-purple-bg)',
      folders: 'var(--color-hue-cyan)',
      flash: 'var(--color-hue-rose-bg)',
      other: 'var(--color-text-dim)',
    }
    for (const [key, color] of Object.entries(expected)) {
      const swatch = /** @type {HTMLElement} */ (container.querySelector(`[data-legend-swatch="${key}"]`))
      expect(swatch.getAttribute('style')).toContain(color)
      const fills = [...container.querySelectorAll(`rect[data-series="${key}"]`)].map((r) => r.getAttribute('fill'))
      expect(fills).toHaveLength(3)
      expect(new Set(fills)).toEqual(new Set([color]))
    }
  })

  it('says when the period has too little data', () => {
    render(SizeChart, { buckets: sizeBuckets.slice(0, 1) })
    expect(screen.getByText(/Not enough data for this period/)).toBeTruthy()
    expect(screen.queryByRole('table')).toBeNull()
  })
})

describe('DurationChart', () => {
  it('keeps focusable bars and its table', async () => {
    const { container } = render(DurationChart, { buckets: durationBuckets })
    const bars = screen.getAllByRole('img')
    expect(bars).toHaveLength(2)
    await fireEvent.focus(bars[1])
    expect(container.querySelector('[data-chart-tooltip]')?.textContent).toContain('2 runs')
    expect(screen.getByRole('table', { name: 'Job duration trend by date' })).toBeTruthy()
    expect(container.querySelector('svg text')).toBeNull()
  })

  it('says when the period has too little data', () => {
    render(DurationChart, { buckets: [] })
    expect(screen.getByText(/Not enough data for this period/)).toBeTruthy()
  })
})

// Malformed trend payloads (#882): buckets without a parseable start are
// dropped before scales, labels, tooltips and tables are built, and a chart
// with fewer than two usable buckets collapses to a compact strip.
describe('malformed trend buckets (#882)', () => {
  const badStarts = [{ start: 'not-a-date' }, { start: '' }, { date: '2026-10-05' }]

  it('SizeChart never renders Invalid Date to sighted or assistive users', async () => {
    const buckets = [...sizeBuckets.slice(0, 2), ...badStarts.map((b) => ({ ...b, total_bytes: 5 * GB, categories: { containers: 5 * GB } })), sizeBuckets[2]]
    const { container } = render(SizeChart, { buckets })
    const bars = screen.getAllByRole('img')
    expect(bars).toHaveLength(3)
    for (const bar of bars) await fireEvent.focus(bar)
    const table = screen.getByRole('table', { name: 'Backup size by date' })
    expect(within(table).getAllByRole('row')).toHaveLength(4)
    expect(container.innerHTML).not.toMatch(/Invalid Date|NaN/)
    for (const bar of bars) expect(bar.getAttribute('aria-label')).not.toMatch(/Invalid Date/)
  })

  it('SizeChart guards non-finite sizes', () => {
    const buckets = [...sizeBuckets, { start: '2026-10-04T12:00:00Z', total_bytes: NaN, categories: { vms: Infinity } }]
    const { container } = render(SizeChart, { buckets })
    expect(container.innerHTML).not.toMatch(/NaN|Infinity/)
  })

  it('SizeChart collapses to a compact strip when fewer than two buckets are usable', () => {
    const buckets = [sizeBuckets[0], ...badStarts, { start: '2026-10-02T12:00:00Z', total_bytes: 0, categories: {} }]
    const { container } = render(SizeChart, { buckets })
    const chart = /** @type {HTMLElement} */ (container.querySelector('[data-chart="size"]'))
    expect(chart.dataset.chartState).toBe('empty')
    expect(screen.getByText(/Not enough data for this period/)).toBeTruthy()
    expect(chart.querySelector('svg')).toBeNull()
    expect(screen.queryByRole('table')).toBeNull()
    expect(/** @type {HTMLElement} */ (chart.querySelector('[data-chart-empty]')).className).not.toMatch(/py-8/)
    expect(chart.innerHTML).not.toMatch(/Invalid Date/)
  })

  it('DurationChart drops buckets without a parseable start', async () => {
    const buckets = [...durationBuckets, ...badStarts.map((b) => ({ ...b, avg_duration_seconds: 900, run_count: 3 }))]
    const { container } = render(DurationChart, { buckets })
    const bars = screen.getAllByRole('img')
    expect(bars).toHaveLength(2)
    for (const bar of bars) await fireEvent.focus(bar)
    const table = screen.getByRole('table', { name: 'Job duration trend by date' })
    expect(within(table).getAllByRole('row')).toHaveLength(3)
    expect(container.innerHTML).not.toMatch(/Invalid Date|NaN/)
  })

  it('DurationChart collapses to a compact strip when only one bucket has a valid date', () => {
    const buckets = [durationBuckets[0], ...badStarts.map((b) => ({ ...b, avg_duration_seconds: 900, run_count: 3 }))]
    const { container } = render(DurationChart, { buckets })
    const chart = /** @type {HTMLElement} */ (container.querySelector('[data-chart="duration"]'))
    expect(chart.dataset.chartState).toBe('empty')
    expect(chart.querySelector('svg')).toBeNull()
    expect(/** @type {HTMLElement} */ (chart.querySelector('[data-chart-empty]')).className).not.toMatch(/py-8/)
  })
})
