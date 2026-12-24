import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import RestoreDrillLimits from './RestoreDrillLimits.svelte'
import { api } from '../lib/api.js'

vi.mock('../lib/api.js', () => ({
  api: { updateSettings: vi.fn() },
}))
const leave = vi.hoisted(() => ({ guard: null }))
vi.mock('../lib/router.svelte.js', () => ({
  onBeforeLeave: (fn) => {
    leave.guard = fn
    return () => { if (leave.guard === fn) leave.guard = null }
  },
}))

beforeEach(() => vi.clearAllMocks())

const memory = () => screen.getByLabelText('Memory per container (MiB)')
const timeout = () => screen.getByLabelText('Time per database (minutes)')
const save = () => screen.getByRole('button', { name: 'Save' })

describe('RestoreDrillLimits', () => {
  it('shows the stored limits and saves bounded changes', async () => {
    const onsaved = vi.fn()
    const stored = { drill_container_memory_mib: '2048', drill_container_timeout_minutes: '30' }
    api.updateSettings.mockResolvedValue(stored)
    render(RestoreDrillLimits, { memoryMiB: '1024', timeoutMinutes: '10', onsaved })
    expect(memory().value).toBe('1024')
    expect(timeout().value).toBe('10')
    expect(save().disabled).toBe(true)

    await fireEvent.input(memory(), { target: { value: '2048' } })
    await fireEvent.input(timeout(), { target: { value: '30' } })
    expect(save().disabled).toBe(false)
    await fireEvent.click(save())
    await waitFor(() => expect(onsaved).toHaveBeenCalledWith(stored))
    expect(api.updateSettings).toHaveBeenCalledWith(stored)
    expect(screen.getByRole('status').textContent).toBe('Restore Drill limits saved')
  })

  it('keeps Save secondary, so Disaster Recovery has one primary action (#1019)', () => {
    render(RestoreDrillLimits, {})
    expect(save().classList.contains('btn-secondary')).toBe(true)
    expect(save().className).not.toMatch(/\bbg-vault\b|btn-primary/)
  })

  it('refuses values out of bounds', async () => {
    render(RestoreDrillLimits, {})
    for (const v of ['255', '8193', '']) {
      await fireEvent.input(memory(), { target: { value: v } })
      expect(save().disabled, v).toBe(true)
      expect(memory().getAttribute('aria-invalid')).toBe('true')
    }
    await fireEvent.input(memory(), { target: { value: '512' } })
    for (const v of ['1', '61']) {
      await fireEvent.input(timeout(), { target: { value: v } })
      expect(save().disabled, v).toBe(true)
    }
    await fireEvent.input(timeout(), { target: { value: '60' } })
    expect(save().disabled).toBe(false)
  })

  it('reports a save error', async () => {
    api.updateSettings.mockRejectedValue(new Error('drill_container_memory_mib must be a whole number of MiB from 256 to 8192'))
    render(RestoreDrillLimits, {})
    await fireEvent.input(memory(), { target: { value: '300' } })
    await fireEvent.click(save())
    await waitFor(() => expect(screen.getByRole('alert').textContent).toMatch(/256 to 8192/))
  })

  it('is read-only on a replica', () => {
    render(RestoreDrillLimits, { readOnly: true })
    expect(memory().disabled).toBe(true)
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull()
  })

  it('asks before leaving the page with unsaved limits (#855)', async () => {
    render(RestoreDrillLimits, { memoryMiB: '1024', timeoutMinutes: '10' })
    expect(await leave.guard()).toBe(true)
    await fireEvent.input(memory(), { target: { value: '2048' } })
    let answer = leave.guard()
    await fireEvent.click(await screen.findByRole('button', { name: 'Keep editing' }))
    expect(await answer).toBe(false)
    answer = leave.guard()
    await fireEvent.click(await screen.findByRole('button', { name: 'Discard' }))
    expect(await answer).toBe(true)
    const e = new Event('beforeunload', { cancelable: true })
    window.dispatchEvent(e)
    expect(e.defaultPrevented).toBe(true)
  })

  it('keeps its fields touch-sized on phones', () => {
    render(RestoreDrillLimits, {})
    expect(memory().className).toMatch(/max-lg:min-h-11/)
    expect(timeout().className).toMatch(/max-lg:min-h-11/)
  })
})
