import { afterEach, describe, expect, it, vi } from 'vitest'
import { forgetLogSession, openLogSession } from './logsession.js'

afterEach(forgetLogSession)

describe('Logs page session (#915)', () => {
  it('creates the store on the first visit and reuses it on the next', () => {
    const store = { resume: vi.fn(() => true) }
    const create = vi.fn(() => store)
    expect(openLogSession(create, { category: 'backup' })).toEqual({ store, reuse: false })
    expect(create).toHaveBeenCalledWith({ category: 'backup' })
    expect(store.resume).not.toHaveBeenCalled()

    expect(openLogSession(create, { level: 'error' })).toEqual({ store, reuse: true })
    expect(create).toHaveBeenCalledOnce()
    expect(store.resume).toHaveBeenCalledWith({ level: 'error' })
  })

  it('passes on the store\'s answer when its history cannot be reused', () => {
    const store = { resume: () => false }
    openLogSession(() => store, {})
    expect(openLogSession(() => store, {}).reuse).toBe(false)
  })

  it('starts again after it is forgotten', () => {
    const create = vi.fn(() => ({ resume: () => true }))
    openLogSession(create, {})
    forgetLogSession()
    expect(openLogSession(create, {}).reuse).toBe(false)
    expect(create).toHaveBeenCalledTimes(2)
  })
})
