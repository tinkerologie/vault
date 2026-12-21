import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import DrillTargets from './DrillTargets.svelte'
import { api } from '../lib/api.js'

vi.mock('../lib/api.js', () => ({
  api: {
    getRecoveryDrills: vi.fn(),
    getDrillTargetCandidates: vi.fn(),
    addDrillTarget: vi.fn(),
    deleteDrillTarget: vi.fn(),
  },
}))

const CANDIDATES = [
  { container_name: 'mariadb', db_kind: 'mariadb', eligible: false, reason: 'a Job backs it up; a drill would replace data that is being backed up' },
  { container_name: 'pg-drill', db_kind: 'postgres', eligible: true, reason: '' },
  { container_name: 'redis-drill', db_kind: 'redis', eligible: false, reason: 'it is already a drill target' },
]
const TARGET = { id: 4, container_name: 'redis-drill', db_kind: 'redis', confirmed_at: '2026-12-21T01:00:00Z' }

beforeEach(() => {
  vi.clearAllMocks()
  api.getRecoveryDrills.mockResolvedValue({ drill_targets: [TARGET] })
  api.getDrillTargetCandidates.mockResolvedValue({ available: true, candidates: CANDIDATES })
})

describe('DrillTargets (#856)', () => {
  it('lists the targets and offers the server\'s candidates, disabling the ineligible with the reason', async () => {
    render(DrillTargets)
    expect(await screen.findByText('Data replaced by drills since', { exact: false })).toBeTruthy()
    await waitFor(() => expect(screen.getByLabelText('Container').options.length).toBe(3))
    const options = [...screen.getByLabelText('Container').options].map((o) => [o.value, o.disabled, o.textContent.trim()])
    expect(options).toEqual([
      ['', false, 'Choose a container'],
      ['mariadb', true, 'mariadb (MariaDB): a Job backs it up; a drill would replace data that is being backed up'],
      ['pg-drill', false, 'pg-drill (PostgreSQL)'],
    ])
  })

  it('says when Docker cannot list containers', async () => {
    api.getDrillTargetCandidates.mockResolvedValue({ available: false, candidates: [] })
    render(DrillTargets)
    expect(await screen.findByText(/Docker is not available/)).toBeTruthy()
  })

  it('adds a target only after the data loss is confirmed', async () => {
    api.addDrillTarget.mockResolvedValue({ id: 5 })
    const onchange = vi.fn()
    render(DrillTargets, { onchange })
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
    await waitFor(() => expect(onchange).toHaveBeenCalledOnce())
  })

  it('says which login works after a drill, by database (#856)', async () => {
    render(DrillTargets)
    await screen.findByText('redis-drill')
    await fireEvent.change(screen.getByLabelText('Container'), { target: { value: 'pg-drill' } })
    expect(screen.getByText(/pg-drill holds the backed-up databases and keeps its own admin login/)).toBeTruthy()
    expect(screen.queryByText(/backup's root password/)).toBeNull()
  })

  it('shows why the server refused a target', async () => {
    api.addDrillTarget.mockRejectedValue(new Error('pg-drill cannot be a drill target: it uses the host network mode'))
    render(DrillTargets)
    await screen.findByText('redis-drill')
    await fireEvent.change(screen.getByLabelText('Container'), { target: { value: 'pg-drill' } })
    await fireEvent.click(screen.getByLabelText(/deletes its PostgreSQL data/))
    await fireEvent.click(screen.getByRole('button', { name: 'Add drill target' }))
    expect((await screen.findByRole('alert')).textContent).toMatch(/host network mode/)
  })

  it('removes a target', async () => {
    api.deleteDrillTarget.mockResolvedValue(null)
    const onchange = vi.fn()
    render(DrillTargets, { onchange })
    await fireEvent.click(await screen.findByRole('button', { name: 'Remove redis-drill as a drill target' }))
    expect(api.deleteDrillTarget).toHaveBeenCalledWith(4)
    await waitFor(() => expect(onchange).toHaveBeenCalledOnce())
  })

  it('says a running drill holds the target it could not remove', async () => {
    api.deleteDrillTarget.mockRejectedValue(new Error('a Restore Drill is using this drill target; remove it once the drill finishes'))
    const onchange = vi.fn()
    render(DrillTargets, { onchange })
    await fireEvent.click(await screen.findByRole('button', { name: 'Remove redis-drill as a drill target' }))
    expect((await screen.findByRole('alert')).textContent).toMatch(/Could not remove redis-drill: a Restore Drill is using this drill target/)
    expect(onchange).not.toHaveBeenCalled()
  })

  it('is read-only on a replica', async () => {
    render(DrillTargets, { readOnly: true })
    await screen.findByText('redis-drill')
    expect(screen.queryByRole('button', { name: /Remove/ })).toBeNull()
    expect(screen.queryByLabelText('Container')).toBeNull()
  })

  it('says when the targets cannot be loaded', async () => {
    api.getRecoveryDrills.mockRejectedValue(new Error('boom'))
    render(DrillTargets)
    expect((await screen.findByRole('alert')).textContent).toMatch(/Could not load the drill targets: boom/)
  })
})
