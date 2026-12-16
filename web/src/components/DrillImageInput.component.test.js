import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
import DrillImageInput from './DrillImageInput.svelte'

const input = () => screen.getByLabelText('Restore Drill image for pg (optional)')

describe('DrillImageInput (#855)', () => {
  it('stores a trimmed image name and clears an empty one', async () => {
    const onchange = vi.fn()
    render(DrillImageInput, { name: 'pg', kind: 'postgres', value: '', onchange })
    expect(screen.getByText(/must already be on this server/)).toBeTruthy()
    expect(screen.getByText(/a PostgreSQL image/)).toBeTruthy()
    await fireEvent.change(input(), { target: { value: ' postgres:17 ' } })
    expect(onchange).toHaveBeenLastCalledWith('postgres:17')
    await fireEvent.change(input(), { target: { value: '  ' } })
    expect(onchange).toHaveBeenLastCalledWith(null)
  })

  it('refuses a name Docker would not accept', async () => {
    const onchange = vi.fn()
    render(DrillImageInput, { name: 'pg', kind: 'postgres', value: 'postgres:16', onchange })
    expect(input().value).toBe('postgres:16')
    await fireEvent.input(input(), { target: { value: 'bad image' } })
    expect(input().getAttribute('aria-invalid')).toBe('true')
    expect(screen.getByText(/Use an image name such as postgres:16/).className).toMatch(/text-danger/)
    await fireEvent.change(input(), { target: { value: 'bad image' } })
    expect(onchange).not.toHaveBeenCalled()
  })

  it('reports its validity so the Job cannot save over an invalid edit', async () => {
    const onvalidity = vi.fn()
    render(DrillImageInput, { name: 'pg', kind: 'postgres', value: 'postgres:16', onchange: vi.fn(), onvalidity })
    await fireEvent.input(input(), { target: { value: 'bad image' } })
    expect(onvalidity).toHaveBeenLastCalledWith(false)
    await fireEvent.input(input(), { target: { value: 'postgres:17' } })
    expect(onvalidity).toHaveBeenLastCalledWith(true)
  })

  it('clears an invalid state when unmounted (#860)', async () => {
    const onvalidity = vi.fn()
    const { unmount } = render(DrillImageInput, { name: 'pg', kind: 'postgres', value: 'postgres:16', onchange: vi.fn(), onvalidity })
    expect(onvalidity).toHaveBeenLastCalledWith(true)
    await fireEvent.input(input(), { target: { value: 'bad image' } })
    expect(onvalidity).toHaveBeenLastCalledWith(false)
    unmount()
    expect(onvalidity).toHaveBeenLastCalledWith(true)
  })
})
