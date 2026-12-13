// Per-container orchestration overrides (#798): keep running (no_stop) and a
// graceful stop timeout.
import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
import ContainerItemOverrides from './ContainerItemOverrides.svelte'
import { MAX_STOP_TIMEOUT_SECONDS } from '../lib/jobForm.js'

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
    expect(onchange).toHaveBeenLastCalledWith({ stop_timeout_seconds: MAX_STOP_TIMEOUT_SECONDS })
    expect(input.getAttribute('max')).toBe(String(MAX_STOP_TIMEOUT_SECONDS))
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

describe('ContainerItemOverrides Container Groups (#800)', () => {
  it('suggests the groups already used in the Job and shows the saved one', () => {
    render(ContainerItemOverrides, { name: 'plex', settings: { group: 'media' }, groups: ['dl', 'media'], onchange: vi.fn() })
    const input = /** @type {HTMLInputElement} */ (screen.getByRole('combobox', { name: /Container Group for plex/i }))
    expect(input.value).toBe('media')
    const list = /** @type {HTMLDataListElement} */ (document.getElementById(input.getAttribute('list') ?? ''))
    expect([...list.options].map((o) => o.value)).toEqual(['dl', 'media'])
  })

  it('reports a trimmed group and clears group and skip_backup together', async () => {
    const onchange = vi.fn()
    render(ContainerItemOverrides, { name: 'plex', settings: { group: 'media', skip_backup: true }, groups: [], onchange })
    const input = screen.getByRole('combobox', { name: /Container Group for plex/i })
    await fireEvent.change(input, { target: { value: '  stack  ' } })
    expect(onchange).toHaveBeenLastCalledWith({ group: 'stack' })
    await fireEvent.change(input, { target: { value: '   ' } })
    expect(onchange).toHaveBeenLastCalledWith({ group: null, skip_backup: null })
  })

  it('caps the group name at 64 characters', async () => {
    const onchange = vi.fn()
    render(ContainerItemOverrides, { name: 'plex', settings: {}, groups: [], onchange })
    const input = /** @type {HTMLInputElement} */ (screen.getByRole('combobox', { name: /Container Group for plex/i }))
    expect(input.maxLength).toBe(64)
  })

  it('offers Coordinate stop/start only only for a grouped container', async () => {
    const onchange = vi.fn()
    const { rerender } = render(ContainerItemOverrides, { name: 'vpn', settings: {}, groups: [], onchange })
    const skip = /** @type {HTMLInputElement} */ (screen.getByRole('checkbox', { name: /Coordinate stop\/start only for vpn/i }))
    expect(skip.disabled).toBe(true)
    expect(screen.getByText(/Put this container in a Container Group first/i)).toBeTruthy()
    await rerender({ name: 'vpn', settings: { group: 'dl' }, groups: ['dl'], onchange })
    expect(skip.disabled).toBe(false)
    await fireEvent.click(skip)
    expect(onchange).toHaveBeenLastCalledWith({ skip_backup: true })
  })
})

// Post-backup auto-update override (#801).
describe('ContainerItemOverrides auto-update', () => {
  it('reports the override and clears it on inherit', async () => {
    const onchange = vi.fn()
    render(ContainerItemOverrides, { name: 'plex', settings: { auto_update: 'off' }, onchange })
    const select = screen.getByLabelText(/Auto-update for plex/i)
    expect(select.value).toBe('off')
    await fireEvent.change(select, { target: { value: 'on' } })
    expect(onchange).toHaveBeenLastCalledWith({ auto_update: 'on' })
    await fireEvent.change(select, { target: { value: 'inherit' } })
    expect(onchange).toHaveBeenLastCalledWith({ auto_update: null })
  })

  it('is unavailable for a container Vault never stops or backs up', () => {
    render(ContainerItemOverrides, { name: 'plex', settings: { no_stop: true }, onchange: vi.fn() })
    const select = screen.getByLabelText(/Auto-update for plex/i)
    expect(select.disabled).toBe(true)
    expect(document.getElementById(select.getAttribute('aria-describedby')).textContent).toMatch(/never stopped/)
  })

  it('is unavailable for Coordinate stop/start only', () => {
    render(ContainerItemOverrides, { name: 'vpn', settings: { group: 'stack', skip_backup: true }, onchange: vi.fn() })
    expect(screen.getByLabelText(/Auto-update for vpn/i).disabled).toBe(true)
  })
})
