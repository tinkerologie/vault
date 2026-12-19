// Logs page while the background history load runs (#915, critique F2): a
// quiet "Loading older history…" line, "Oldest" disabled until the history is
// complete, and a return visit that reuses the loaded history.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import { createFixtureStore } from '../test-support/logs-store.svelte.js'
import { makeEntries } from '../test-support/logs-entries.js'
import { flush, installScrollBox } from '../test-support/scroll-box.js'

const current = vi.hoisted(() => ({ fixture: null, created: 0 }))

vi.mock('../lib/unifiedlog.svelte.js', () => ({
  createUnifiedLogStore: () => { current.created++; return current.fixture.store },
}))
vi.mock('../lib/clipboard.js', () => ({ copyText: vi.fn(async () => true) }))
vi.mock('../lib/api.js', async () => (await import('../test-support/scroll-box.js')).apiModuleMock())

import Logs from './Logs.svelte'

let geo
beforeEach(() => {
  geo = installScrollBox({ clientHeight: 400, rowHeight: 20 })
  window.location.hash = '#/logs'
  current.created = 0
})
afterEach(() => {
  geo.restore()
  current.fixture = null
  window.location.hash = ''
})

async function mountLogs({ hasMore }) {
  current.fixture = createFixtureStore({ entries: makeEntries(30), hasMore })
  const view = render(Logs)
  await flush()
  return { ...view, ...current.fixture }
}

const indicator = () => screen.queryByText('Loading older history…', { selector: '[data-history-loading] *, [data-history-loading]' })
const oldest = () => /** @type {HTMLButtonElement} */ (screen.getByRole('button', { name: 'Jump to oldest log' }))
const announcer = () => /** @type {HTMLElement} */ (document.querySelector('[data-log-announcer]'))

describe('Logs while older history loads', () => {
  it('says older history is still loading and keeps Oldest disabled until it is complete', async () => {
    const { control } = await mountLogs({ hasMore: true })
    expect(indicator()).toBeTruthy()
    expect(oldest().disabled).toBe(true)
    // Screen readers hear it through the page's status, not the console.
    expect(announcer().textContent).toContain('Loading older history…')
    expect(document.querySelector('[data-log-console]').textContent).not.toContain('Loading older history')

    control.setHasMore(false)
    await flush()
    expect(indicator()).toBeNull()
    expect(oldest().disabled).toBe(false)
    expect(announcer().textContent).not.toContain('Loading older history')
  })

  it('stops saying so, and enables Oldest, when the background load has stopped', async () => {
    const { control } = await mountLogs({ hasMore: true })
    control.setHistoryStopped(true)
    await flush()
    expect(indicator()).toBeNull()
    expect(oldest().disabled).toBe(false)
  })

  it('shows nothing extra when the history is already complete', async () => {
    await mountLogs({ hasMore: false })
    expect(indicator()).toBeNull()
    expect(oldest().disabled).toBe(false)
  })
})

describe('coming back to Logs (#915)', () => {
  it('reuses the loaded history: catches up instead of loading it again', async () => {
    const { store, unmount } = await mountLogs({ hasMore: false })
    expect(store.load).toHaveBeenCalledOnce()
    unmount()
    expect(store.dispose).toHaveBeenCalledOnce()

    render(Logs)
    await flush()
    expect(current.created).toBe(1)
    expect(store.resume).toHaveBeenCalledOnce()
    expect(store.catchUp).toHaveBeenCalledOnce()
    expect(store.load).toHaveBeenCalledOnce()
    expect(store.loadAll).toHaveBeenCalledTimes(2) // a no-op when already complete
  })

  it('loads from scratch when the kept history cannot be reused', async () => {
    const { store, unmount } = await mountLogs({ hasMore: false })
    unmount()
    store.resume.mockReturnValueOnce(false)
    render(Logs)
    await flush()
    expect(store.catchUp).not.toHaveBeenCalled()
    expect(store.load).toHaveBeenCalledTimes(2)
  })
})
