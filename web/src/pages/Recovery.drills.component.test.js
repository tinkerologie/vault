import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import Recovery from './Recovery.svelte'
import { api } from '../lib/api.js'

let replica = false
const leave = vi.hoisted(() => ({ guard: null }))
vi.mock('../lib/router.svelte.js', () => ({
  getSubpath: () => '',
  onBeforeLeave: (fn) => {
    leave.guard = fn
    return () => { if (leave.guard === fn) leave.guard = null }
  },
}))
vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: () => () => {} }))
vi.mock('../lib/api.js', () => ({
  isReplicaMode: () => replica,
  api: {
    getRecoveryPlan: vi.fn(async () => ({ server_info: { vault_version: 'test' }, steps: [], warnings: [] })),
    listContainers: vi.fn(async () => ({ items: [], available: true })),
    listVMs: vi.fn(async () => ({ items: [], available: true })),
    listFolders: vi.fn(async () => ({ items: [], available: true })),
    getSettings: vi.fn(async () => ({})),
    getHealthSummary: vi.fn(async () => ({})),
    getRecoveryDrills: vi.fn(async () => ({ active: null, items: [], jobs: [], enabled: true })),
    updateSettings: vi.fn(),
    updateJobDrillSchedule: vi.fn(),
  },
}))

const DRILLS_WITH_JOB = {
  active: null,
  enabled: true,
  items: [{ job_id: 1, job_name: 'Apps', item_name: 'pg', dump_kind: 'postgres', latest: null, last_passed: null }],
  jobs: [{ job_id: 1, job_name: 'Apps', enabled: true, drill_schedule: '' }],
}

beforeEach(() => {
  replica = false
  leave.guard = null
  vi.clearAllMocks()
  api.getRecoveryDrills.mockResolvedValue({ active: null, items: [], jobs: [], enabled: true })
})

describe('Disaster Recovery page sections (#855)', () => {
  it('lists its sections and holds the Drill settings', async () => {
    render(Recovery)
    const nav = await screen.findByRole('navigation', { name: 'On this page' })
    expect(within(nav).getByRole('link', { name: 'Overview' }).getAttribute('href')).toBe('#/recovery/overview')
    expect(within(nav).getByRole('link', { name: 'Restore Drills' }).getAttribute('href')).toBe('#/recovery/drills')
    expect(within(nav).getByRole('link', { name: 'Drill settings' }).getAttribute('href')).toBe('#/recovery/drill-settings')
    const settings = await waitFor(() => {
      const el = document.getElementById('drill-settings')
      expect(el).toBeTruthy()
      return el
    })
    expect(within(settings).getByRole('switch', { name: 'Restore Drills' })).toBeTruthy()
    expect(within(settings).getByLabelText('Memory per container (MiB)')).toBeTruthy()
  })

  it('turning Restore Drills off reloads the drills and the checklist', async () => {
    api.updateSettings.mockResolvedValue({ restore_drills_enabled: 'false' })
    render(Recovery)
    const toggle = await screen.findByRole('switch', { name: 'Restore Drills' })
    await waitFor(() => expect(api.getRecoveryDrills).toHaveBeenCalledTimes(1))
    const summaries = api.getHealthSummary.mock.calls.length
    api.getRecoveryDrills.mockResolvedValue({ active: null, items: [], jobs: [], enabled: false })
    await fireEvent.click(toggle)
    await waitFor(() => expect(api.getRecoveryDrills).toHaveBeenCalledTimes(2))
    expect(api.getHealthSummary.mock.calls.length).toBeGreaterThan(summaries)
    await waitFor(() => expect(screen.getByRole('switch', { name: 'Restore Drills' }).getAttribute('aria-checked')).toBe('false'))
  })
})

describe('Disaster Recovery schedule draft safety (#860)', () => {
  it('keeps an open schedule draft intact when saving Drill Container limits', async () => {
    api.getRecoveryDrills.mockResolvedValue(DRILLS_WITH_JOB)
    api.updateSettings.mockResolvedValue({ drill_container_memory_mib: '2048', drill_container_timeout_minutes: '10' })
    render(Recovery)

    const editBtn = await screen.findByRole('button', { name: 'Edit drill schedule for Apps' })
    await fireEvent.click(editBtn)
    const scheduleBox = screen.getByLabelText('Run Restore Drills on a schedule')
    await fireEvent.click(scheduleBox)
    expect(scheduleBox.checked).toBe(true)

    const memoryInput = screen.getByLabelText('Memory per container (MiB)')
    await fireEvent.input(memoryInput, { target: { value: '2048' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))

    await waitFor(() => expect(api.updateSettings).toHaveBeenCalledWith({
      drill_container_memory_mib: '2048',
      drill_container_timeout_minutes: '10',
    }))
    await waitFor(() => expect(api.getRecoveryDrills).toHaveBeenCalledTimes(2))
    expect(screen.getByLabelText('Run Restore Drills on a schedule').checked).toBe(true)
    expect(screen.getByRole('button', { name: 'Save schedule' })).toBeTruthy()
  })

  it('guards in-app navigation and tab close/reload when a schedule draft or limits are dirty', async () => {
    api.getRecoveryDrills.mockResolvedValue(DRILLS_WITH_JOB)
    render(Recovery)

    const editBtn = await screen.findByRole('button', { name: 'Edit drill schedule for Apps' })
    await fireEvent.click(editBtn)
    // Opened without changes: clean.
    expect(await leave.guard()).toBe(true)
    let unload = new Event('beforeunload', { cancelable: true })
    window.dispatchEvent(unload)
    expect(unload.defaultPrevented).toBe(false)

    // Modify schedule draft: now dirty.
    await fireEvent.click(screen.getByLabelText('Run Restore Drills on a schedule'))
    unload = new Event('beforeunload', { cancelable: true })
    window.dispatchEvent(unload)
    expect(unload.defaultPrevented).toBe(true)

    let answer = leave.guard()
    expect(await screen.findByText(/Unsaved Restore Drill schedule changes will be lost/)).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: 'Keep editing' }))
    expect(await answer).toBe(false)
    expect(screen.getByLabelText('Run Restore Drills on a schedule').checked).toBe(true)

    // Dirty limits as well: combined message.
    await fireEvent.input(screen.getByLabelText('Memory per container (MiB)'), { target: { value: '2048' } })
    answer = leave.guard()
    expect(await screen.findByText(/Unsaved Restore Drill limits and schedule changes will be lost/)).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: 'Discard' }))
    expect(await answer).toBe(true)
  })
})
