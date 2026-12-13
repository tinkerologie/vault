import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import RestoreDrillSettings from './RestoreDrillSettings.svelte'
import { api } from '../lib/api.js'

vi.mock('../lib/api.js', () => ({
  api: { updateSettings: vi.fn() },
}))

beforeEach(() => vi.clearAllMocks())

const toggle = () => screen.getByRole('switch', { name: 'Restore Drills' })

describe('RestoreDrillSettings (#855)', () => {
  it('turns Restore Drills off and on, and holds the container limits', async () => {
    const onsaved = vi.fn()
    api.updateSettings.mockResolvedValue({ restore_drills_enabled: 'false' })
    render(RestoreDrillSettings, { settings: {}, onsaved })
    expect(toggle().getAttribute('aria-checked')).toBe('true')
    expect(screen.getByLabelText('Memory per container (MiB)').value).toBe('1024')

    await fireEvent.click(toggle())
    await waitFor(() => expect(onsaved).toHaveBeenCalledWith({ restore_drills_enabled: 'false' }))
    expect(api.updateSettings).toHaveBeenCalledWith({ restore_drills_enabled: 'false' })
  })

  it('explains what off means and offers turning them back on', async () => {
    api.updateSettings.mockResolvedValue({ restore_drills_enabled: 'true' })
    render(RestoreDrillSettings, { settings: { restore_drills_enabled: 'false', drill_container_memory_mib: '2048' } })
    expect(toggle().getAttribute('aria-checked')).toBe('false')
    expect(screen.getByText(/No Restore Drill runs, manual or scheduled\. Job drill schedules are kept/)).toBeTruthy()
    expect(screen.getByLabelText('Memory per container (MiB)').value).toBe('2048')
    await fireEvent.click(toggle())
    expect(api.updateSettings).toHaveBeenCalledWith({ restore_drills_enabled: 'true' })
  })

  it('reports a failed save and keeps the stored state', async () => {
    api.updateSettings.mockRejectedValue(new Error('offline'))
    render(RestoreDrillSettings, { settings: {} })
    await fireEvent.click(toggle())
    await waitFor(() => expect(screen.getByRole('alert').textContent).toBe('Could not turn Restore Drills off: offline'))
    expect(toggle().getAttribute('aria-checked')).toBe('true')
  })

  it('is read-only on a replica', () => {
    render(RestoreDrillSettings, { settings: {}, readOnly: true })
    expect(toggle().disabled).toBe(true)
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull()
  })
})
