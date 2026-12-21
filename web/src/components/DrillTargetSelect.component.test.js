import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
import DrillTargetSelect from './DrillTargetSelect.svelte'

const TARGETS = [
  { container_name: 'pg-drill', db_kind: 'postgres' },
  { container_name: 'maria-drill', db_kind: 'mariadb' },
]
const select = () => screen.getByLabelText('Restore Drill target for db')

describe('DrillTargetSelect (#856)', () => {
  it('offers only targets of the item database family and stores the choice', async () => {
    const onchange = vi.fn()
    render(DrillTargetSelect, { name: 'db', kind: 'mysql', targets: TARGETS, value: '', onchange })
    const names = [...select().options].map((o) => o.value)
    expect(names).toEqual(['', 'maria-drill'])
    expect(screen.getByText(/throwaway container with no network/)).toBeTruthy()
    await fireEvent.change(select(), { target: { value: 'maria-drill' } })
    expect(onchange).toHaveBeenLastCalledWith('maria-drill')
    await fireEvent.change(select(), { target: { value: '' } })
    expect(onchange).toHaveBeenLastCalledWith(null)
  })

  it('warns that the chosen target loses its data', () => {
    render(DrillTargetSelect, { name: 'db', kind: 'postgres', targets: TARGETS, value: 'pg-drill', onchange: vi.fn() })
    expect(select().value).toBe('pg-drill')
    expect(screen.getByText(/deletes the data in pg-drill/)).toBeTruthy()
  })

  it('keeps a target that is no longer designated visible, with why drills skip', () => {
    render(DrillTargetSelect, { name: 'db', kind: 'postgres', targets: [], value: 'gone', onchange: vi.fn() })
    expect(select().value).toBe('gone')
    expect(screen.getByText(/gone is no longer a drill target/).className).toMatch(/text-danger/)
  })

  it('shows nothing when no target fits', () => {
    render(DrillTargetSelect, { name: 'db', kind: 'redis', targets: TARGETS, value: '', onchange: vi.fn() })
    expect(screen.queryByLabelText('Restore Drill target for db')).toBeNull()
  })
})
