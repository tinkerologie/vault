// Job-level Container Options (#798): order source, autostart delays and the
// default stop timeout.
import { describe, expect, it } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
import ContainerOrderOptions from './ContainerOrderOptions.svelte'
import { MAX_STOP_TIMEOUT_SECONDS } from '../lib/jobForm.js'

describe('ContainerOrderOptions', () => {
  it('offers the Unraid and custom orders and reports the choice', async () => {
    const { component } = render(ContainerOrderOptions, {
      containerOrder: 'unraid',
      respectAutostartDelays: true,
      defaultStopTimeout: 0,
    })
    const unraid = screen.getByRole('radio', { name: /Unraid Docker tab/i })
    const custom = screen.getByRole('radio', { name: /Job item order/i })
    expect(unraid.checked).toBe(true)
    await fireEvent.click(custom)
    expect(custom.checked).toBe(true)
    expect(component).toBeTruthy()
  })

  it('exposes the autostart delay switch with an accessible name', () => {
    render(ContainerOrderOptions, { containerOrder: 'unraid', respectAutostartDelays: true, defaultStopTimeout: 0 })
    const sw = screen.getByRole('checkbox', { name: /Respect Unraid autostart delays/i })
    expect(sw.checked).toBe(true)
  })

  it('explains the fallback to the item order', () => {
    render(ContainerOrderOptions, { containerOrder: 'unraid', respectAutostartDelays: true, defaultStopTimeout: 0 })
    expect(screen.getByText(/falls back to the Job item order/i)).toBeTruthy()
  })

  it('bounds the default stop timeout to 0-600 seconds', () => {
    render(ContainerOrderOptions, { containerOrder: 'custom', respectAutostartDelays: false, defaultStopTimeout: 45 })
    const input = screen.getByLabelText(/Default stop timeout/i)
    expect(input.value).toBe('45')
    expect(input.getAttribute('min')).toBe('0')
    expect(input.getAttribute('max')).toBe(String(MAX_STOP_TIMEOUT_SECONDS))
  })

  it('clamps a typed default stop timeout to the engine limit', async () => {
    render(ContainerOrderOptions, { containerOrder: 'custom', respectAutostartDelays: false, defaultStopTimeout: 0 })
    const input = screen.getByLabelText(/Default stop timeout/i)
    await fireEvent.change(input, { target: { value: '9000' } })
    expect(input.value).toBe(String(MAX_STOP_TIMEOUT_SECONDS))
    await fireEvent.change(input, { target: { value: '-5' } })
    expect(input.value).toBe('0')
  })
})
