// Per-container orchestration overrides (#798): keep running (no_stop) and a
// graceful stop timeout.
import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
import ContainerItemOverrides from './ContainerItemOverrides.svelte'

describe('ContainerItemOverrides', () => {
  it('shows the saved values', () => {
    render(ContainerItemOverrides, { name: 'mariadb', settings: { no_stop: true, stop_timeout_seconds: 120 }, onchange: vi.fn() })
    expect(screen.getByRole('checkbox', { name: /Keep mariadb running/i }).checked).toBe(true)
    expect(screen.getByLabelText(/Stop timeout.*for mariadb/i).value).toBe('120')
  })

  it('reports no_stop changes', async () => {
    const onchange = vi.fn()
    render(ContainerItemOverrides, { name: 'plex', settings: {}, onchange })
    await fireEvent.click(screen.getByRole('checkbox', { name: /Keep plex running/i }))
    expect(onchange).toHaveBeenCalledWith({ no_stop: true })
  })

  it('reports a stop timeout and clears it when blank', async () => {
    const onchange = vi.fn()
    render(ContainerItemOverrides, { name: 'plex', settings: {}, onchange })
    const input = screen.getByLabelText(/Stop timeout.*for plex/i)
    await fireEvent.change(input, { target: { value: '90' } })
    expect(onchange).toHaveBeenLastCalledWith({ stop_timeout_seconds: 90 })
    await fireEvent.change(input, { target: { value: '' } })
    expect(onchange).toHaveBeenLastCalledWith({ stop_timeout_seconds: null })
  })

  it('clamps an out-of-range timeout into 1-600 seconds', async () => {
    const onchange = vi.fn()
    render(ContainerItemOverrides, { name: 'plex', settings: {}, onchange })
    const input = screen.getByLabelText(/Stop timeout.*for plex/i)
    await fireEvent.change(input, { target: { value: '9000' } })
    expect(onchange).toHaveBeenLastCalledWith({ stop_timeout_seconds: 600 })
    await fireEvent.change(input, { target: { value: '0' } })
    expect(onchange).toHaveBeenLastCalledWith({ stop_timeout_seconds: null })
  })
})
