// Job Editor: scheduled Restore Drills with a one-click weekly preset (#795).
import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
import { flushSync } from 'svelte'

const api = vi.hoisted(() => ({ previewSchedule: vi.fn(async () => ({ runs: [], timezone: 'UTC', utc_offset: '+00:00' })) }))
vi.mock('../lib/api.js', () => ({ api }))
import DrillScheduleOptions from './DrillScheduleOptions.svelte'
import { WEEKLY_DRILL_SCHEDULE } from '../lib/jobForm.js'

function renderBound(value = '', props = {}) {
  render(DrillScheduleOptions, { value, ...props })
  const preset = () => screen.queryByRole('button', { name: 'Use weekly preset (Sunday 05:00)' })
  return () => {
    const box = screen.getByRole('checkbox', { name: 'Run Restore Drills on a schedule' })
    if (!box.checked) return ''
    return preset()?.getAttribute('aria-pressed') === 'true' ? WEEKLY_DRILL_SCHEDULE : 'other'
  }
}

describe('DrillScheduleOptions', () => {
  it('is manual only by default', () => {
    renderBound('')
    expect(screen.getByRole('checkbox', { name: 'Run Restore Drills on a schedule' }).checked).toBe(false)
    expect(screen.getByText(/Manual only/)).toBeTruthy()
    expect(screen.queryByRole('button', { name: /Weekly/ })).toBeNull()
  })

  it('turns on with the weekly preset and off again to manual only', async () => {
    const value = renderBound('')
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Run Restore Drills on a schedule' }))
    flushSync()
    expect(value()).toBe(WEEKLY_DRILL_SCHEDULE)
    expect(WEEKLY_DRILL_SCHEDULE).toBe('0 5 * * 0')
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Run Restore Drills on a schedule' }))
    flushSync()
    expect(value()).toBe('')
  })

  it('applies the weekly preset in one click over a custom schedule', async () => {
    const value = renderBound('0 3 1 * *')
    expect(value()).toBe('other')
    const preset = screen.getByRole('button', { name: 'Use weekly preset (Sunday 05:00)' })
    expect(preset.getAttribute('aria-pressed')).toBe('false')
    await fireEvent.click(preset)
    flushSync()
    expect(value()).toBe(WEEKLY_DRILL_SCHEDULE)
    expect(preset.getAttribute('aria-pressed')).toBe('true')
  })

  it('explains that drills are deferred while the Destination is busy', () => {
    renderBound('0 5 * * 0')
    expect(screen.getByText(/waits while a Backup Run or Restore Run uses the same Destination/)).toBeTruthy()
  })

  it('is read-only on a replica', () => {
    renderBound('0 5 * * 0', { disabled: true })
    expect(screen.getByRole('checkbox', { name: 'Run Restore Drills on a schedule' }).disabled).toBe(true)
  })
})
