// StorageForm can move its actions into the enclosing Modal's sticky footer,
// so Test connection, Cancel and Add Storage never fall below the fold (#883).
import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
import { tick } from 'svelte'

const api = vi.hoisted(() => ({
  createStorage: vi.fn(async (payload) => ({ id: 9, ...payload })),
  testStorageConfig: vi.fn(async () => ({ success: true })),
}))
vi.mock('../lib/api.js', () => ({ api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }) }))

import StorageForm from './StorageForm.svelte'
import Harness from '../test-support/StorageFormModalHarness.svelte'

const footer = () => document.querySelector('[data-modal-footer]')
const ACTIONS = [/test connection/i, /^cancel$/i, /^add storage$/i]

describe('StorageForm sticky actions (#883)', () => {
  it('renders its actions in the Modal footer, outside the form', async () => {
    render(Harness)
    await tick()
    const form = document.querySelector('[data-modal-body] form')
    for (const name of ACTIONS) {
      const button = screen.getByRole('button', { name })
      expect(footer().contains(button)).toBe(true)
      expect(form.contains(button)).toBe(false)
    }
  })

  it('submits the form from the footer through the form attribute', async () => {
    api.createStorage.mockClear()
    const onsaved = vi.fn()
    render(Harness, { onsaved })
    await tick()
    await fireEvent.input(screen.getByLabelText('Name'), { target: { value: 'Backup NAS' } })
    await fireEvent.input(screen.getByLabelText('Path'), { target: { value: '/mnt/user/backups' } })
    const submit = screen.getByRole('button', { name: /^add storage$/i })
    expect(submit.getAttribute('form')).toBe(document.querySelector('[data-modal-body] form').id)
    await fireEvent.click(submit)
    await vi.waitFor(() => expect(api.createStorage).toHaveBeenCalledTimes(1))
    expect(api.createStorage.mock.calls[0][0].name).toBe('Backup NAS')
    await vi.waitFor(() => expect(onsaved).toHaveBeenCalledTimes(1))
  })

  it('cancels from the footer', async () => {
    const oncancel = vi.fn()
    render(Harness, { oncancel })
    await tick()
    await fireEvent.click(screen.getByRole('button', { name: /^cancel$/i }))
    expect(oncancel).toHaveBeenCalledTimes(1)
  })

  it('keeps its actions inline when not asked to move them', async () => {
    render(Harness, { stickyActions: false })
    await tick()
    expect(footer()).toBeNull()
    expect(document.querySelector('form').contains(screen.getByRole('button', { name: /^add storage$/i }))).toBe(true)
  })

  it('keeps its actions inline outside a Modal, even when asked to move them', async () => {
    render(StorageForm, { stickyActions: true })
    await tick()
    expect(document.querySelector('form').contains(screen.getByRole('button', { name: /^add storage$/i }))).toBe(true)
  })
})
