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

describe('ContainerItemOverrides Snapshot-and-Resume (#799)', () => {
  it('shows the saved override and defaults to the Job setting', () => {
    render(ContainerItemOverrides, { name: 'plex', settings: { snapshot_resume: 'off' }, onchange: vi.fn() })
    expect(screen.getByLabelText(/Snapshot-and-Resume for plex/i).value).toBe('off')
  })

  it('sends on/off and removes the key for inherit', async () => {
    const onchange = vi.fn()
    render(ContainerItemOverrides, { name: 'plex', settings: {}, onchange })
    const select = screen.getByLabelText(/Snapshot-and-Resume for plex/i)
    expect(select.value).toBe('inherit')
    await fireEvent.change(select, { target: { value: 'on' } })
    expect(onchange).toHaveBeenLastCalledWith({ snapshot_resume: 'on' })
    await fireEvent.change(select, { target: { value: 'inherit' } })
    expect(onchange).toHaveBeenLastCalledWith({ snapshot_resume: null })
  })

  it('is disabled for a container kept running', () => {
    render(ContainerItemOverrides, { name: 'plex', settings: { no_stop: true }, onchange: vi.fn() })
    const select = screen.getByLabelText(/Snapshot-and-Resume for plex/i)
    expect(select.disabled).toBe(true)
    expect(screen.getByText(/never stopped or snapshotted/i)).toBeTruthy()
  })
})
