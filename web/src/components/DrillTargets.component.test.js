import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import DrillTargets from './DrillTargets.svelte'
import { api } from '../lib/api.js'

vi.mock('../lib/api.js', () => ({
  api: {
    getRecoveryDrills: vi.fn(),
    addDrillTarget: vi.fn(),
    deleteDrillTarget: vi.fn(),
  },
}))

const CONTAINERS = [
  { name: 'pg-drill', settings: { database_kind: 'postgres' } },
  { name: 'plex', settings: {} },
  { name: 'redis-drill', settings: { database_kind: 'redis' } },
]
const TARGET = { id: 4, container_name: 'redis-drill', db_kind: 'redis', confirmed_at: '2026-12-21T01:00:00Z' }

beforeEach(() => {
  vi.clearAllMocks()
  api.getRecoveryDrills.mockResolvedValue({ drill_targets: [TARGET] })
})

describe('DrillTargets (#856)', () => {
  it('lists the targets and offers only database containers that are not targets', async () => {
    render(DrillTargets, { containers: CONTAINERS })
    expect(await screen.findByText('redis-drill')).toBeTruthy()
    const options = [...screen.getByLabelText('Container').options].map((o) => o.value)
    expect(options).toEqual(['', 'pg-drill'])
  })

  it('adds a target only after the data loss is confirmed', async () => {
    api.addDrillTarget.mockResolvedValue({ id: 5 })
    render(DrillTargets, { containers: CONTAINERS })
    await screen.findByText('redis-drill')
    const add = screen.getByRole('button', { name: 'Add drill target' })
    expect(add.disabled).toBe(true)
    await fireEvent.change(screen.getByLabelText('Container'), { target: { value: 'pg-drill' } })
    expect(add.disabled).toBe(true)
    await fireEvent.click(screen.getByLabelText(/deletes its PostgreSQL data/))
    expect(add.disabled).toBe(false)
    await fireEvent.click(add)
    await waitFor(() => expect(api.addDrillTarget).toHaveBeenCalledWith('pg-drill', 'postgres'))
    await waitFor(() => expect(api.getRecoveryDrills).toHaveBeenCalledTimes(2))
  })

  it('shows why the server refused a target', async () => {
    api.addDrillTarget.mockRejectedValue(new Error('pg-drill cannot be a drill target: it uses the host network mode'))
    render(DrillTargets, { containers: CONTAINERS })
    await screen.findByText('redis-drill')
    await fireEvent.change(screen.getByLabelText('Container'), { target: { value: 'pg-drill' } })
    await fireEvent.click(screen.getByLabelText(/deletes its PostgreSQL data/))
    await fireEvent.click(screen.getByRole('button', { name: 'Add drill target' }))
    expect((await screen.findByRole('alert')).textContent).toMatch(/host network mode/)
  })

  it('removes a target', async () => {
    api.deleteDrillTarget.mockResolvedValue(null)
    render(DrillTargets, { containers: CONTAINERS })
    await fireEvent.click(await screen.findByRole('button', { name: 'Remove redis-drill as a drill target' }))
    expect(api.deleteDrillTarget).toHaveBeenCalledWith(4)
  })

  it('is read-only on a replica', async () => {
    render(DrillTargets, { containers: CONTAINERS, readOnly: true })
    await screen.findByText('redis-drill')
    expect(screen.queryByRole('button', { name: /Remove/ })).toBeNull()
    expect(screen.queryByLabelText('Container')).toBeNull()
  })

  it('says when the targets cannot be loaded', async () => {
    api.getRecoveryDrills.mockRejectedValue(new Error('boom'))
    render(DrillTargets, { containers: CONTAINERS })
    expect((await screen.findByRole('alert')).textContent).toMatch(/Could not load the drill targets: boom/)
  })
})
