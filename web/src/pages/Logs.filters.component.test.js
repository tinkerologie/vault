// Logs filter polish (#931): Problems is one control (the button), the Job
// filter groups current and deleted Jobs, and an old `level=problems` link
// still filters.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, within } from '@testing-library/svelte'
import { createFixtureStore } from '../test-support/logs-store.svelte.js'
import { makeEntries } from '../test-support/logs-entries.js'
import { flush, installScrollBox } from '../test-support/scroll-box.js'

const current = vi.hoisted(() => ({ fixture: null, listJobs: null }))

vi.mock('../lib/unifiedlog.svelte.js', () => ({
  // Like the real store, start with the filters the URL names.
  createUnifiedLogStore: (initial) => {
    if (initial?.level) current.fixture.store.setLevelFilter(initial.level)
    return current.fixture.store
  },
}))
vi.mock('../lib/clipboard.js', () => ({ copyText: vi.fn(async () => true) }))
vi.mock('../lib/api.js', async () => (await import('../test-support/scroll-box.js')).apiModuleMock({
  listJobs: (...args) => current.listJobs(...args),
}))

import Logs from './Logs.svelte'

let geo
beforeEach(() => {
  geo = installScrollBox({ clientHeight: 400, rowHeight: 20 })
  window.location.hash = '#/logs'
  current.listJobs = vi.fn(async () => [])
})
afterEach(() => {
  geo.restore()
  current.fixture = null
  window.location.hash = ''
})

/** Entries, oldest first, with the given levels and Job names cycled. They
 * carry no Job id, so the groups match them to current Jobs by name. */
function entries({ levels = ['info', 'warn', 'error'], jobs = ['Nightly', 'Weekly'] } = {}) {
  return makeEntries(12).map((e, i) => ({ ...e, level: levels[i % levels.length], jobName: jobs[i % jobs.length], jobId: null }))
}

async function mountLogs(list = entries()) {
  current.fixture = createFixtureStore({ entries: list })
  const view = render(Logs)
  await flush()
  return { ...view, ...current.fixture }
}

const levelSelect = () => screen.getByRole('combobox', { name: 'Level' })
const jobSelect = () => screen.getByRole('combobox', { name: 'Job' })
const problemsButton = () => screen.getByRole('button', { name: 'Problems' })
/** The level of each rendered row, read from its level pill. */
const shownLevels = () => [...document.querySelectorAll('[data-entry-id]')]
  .map((r) => r.querySelector('[title="info"],[title="warn"],[title="error"]')?.getAttribute('title'))

describe('one Problems control', () => {
  it('has no Problems option in the Level dropdown', async () => {
    await mountLogs()
    const options = within(levelSelect()).getAllByRole('option').map((o) => o.textContent)
    expect(options).toEqual(['All', 'Error', 'Warn', 'Info'])
  })

  it('filters to warnings and errors with the Problems button, and the Level dropdown reads All', async () => {
    const { store } = await mountLogs()
    await fireEvent.click(problemsButton())
    await flush()
    expect(store.setLevelFilter).toHaveBeenLastCalledWith('problems')
    expect(problemsButton().getAttribute('aria-pressed')).toBe('true')
    expect(levelSelect().value).toBe('')
    expect(new Set(shownLevels())).toEqual(new Set(['warn', 'error']))
    await fireEvent.click(problemsButton())
    await flush()
    expect(store.setLevelFilter).toHaveBeenLastCalledWith('')
    expect(problemsButton().getAttribute('aria-pressed')).toBe('false')
  })

  it('still filters from an old level=problems link', async () => {
    window.location.hash = '#/logs?level=problems'
    await mountLogs()
    expect(problemsButton().getAttribute('aria-pressed')).toBe('true')
    expect(levelSelect().value).toBe('')
    expect(new Set(shownLevels())).toEqual(new Set(['warn', 'error']))
  })

  it('replaces Problems with the level chosen in the dropdown', async () => {
    const { store } = await mountLogs()
    await fireEvent.click(problemsButton())
    await flush()
    await fireEvent.change(levelSelect(), { target: { value: 'error' } })
    await flush()
    expect(store.setLevelFilter).toHaveBeenLastCalledWith('error')
    expect(problemsButton().getAttribute('aria-pressed')).toBe('false')
    expect(levelSelect().value).toBe('error')
  })
})

describe('Job filter groups', () => {
  const FIVE = ['Archive 2024', 'Docker', 'Old VMs', 'Photos', 'Scratch']

  it('lists current Jobs first, then deleted Jobs, in labelled groups', async () => {
    current.listJobs = vi.fn(async () => [{ id: 1, name: 'Photos' }, { id: 2, name: 'Docker' }, { id: 3, name: 'Never ran' }])
    await mountLogs(entries({ jobs: FIVE }))
    const groups = jobSelect().querySelectorAll('optgroup')
    expect([...groups].map((g) => g.label)).toEqual(['Current Jobs', 'Deleted Jobs'])
    expect([...groups[0].querySelectorAll('option')].map((o) => o.textContent)).toEqual(['Docker', 'Photos'])
    expect([...groups[1].querySelectorAll('option')].map((o) => o.textContent)).toEqual(['Archive 2024', 'Old VMs', 'Scratch'])
    // All stays first, outside the groups.
    expect(jobSelect().options[0].textContent).toBe('All')
    expect(jobSelect().options[0].parentElement).toBe(jobSelect())
  })

  it('groups by Job id: a renamed Job stays current and a reused name stays deleted', async () => {
    // Job 1 was "Old name" and is now "New name"; deleted Job 2 was "Photos",
    // a name new Job 5 has taken but not run under yet.
    current.listJobs = vi.fn(async () => [{ id: 1, name: 'New name' }, { id: 5, name: 'Photos' }])
    const list = makeEntries(6).map((e, i) => ({ ...e, ...[
      { jobName: 'Old name', jobId: 1 }, { jobName: 'New name', jobId: 1 }, { jobName: 'Photos', jobId: 2 },
    ][i % 3] }))
    await mountLogs(list)
    const groups = jobSelect().querySelectorAll('optgroup')
    expect([...groups].map((g) => g.label)).toEqual(['Current Jobs', 'Deleted Jobs'])
    expect([...groups[0].querySelectorAll('option')].map((o) => o.textContent)).toEqual(['New name', 'Old name'])
    expect([...groups[1].querySelectorAll('option')].map((o) => o.textContent)).toEqual(['Photos'])
  })

  it('filters by a deleted Job', async () => {
    current.listJobs = vi.fn(async () => [{ id: 1, name: 'Photos' }])
    const { store } = await mountLogs(entries({ jobs: FIVE }))
    await fireEvent.change(jobSelect(), { target: { value: 'Old VMs' } })
    await flush()
    expect(store.setJobFilter).toHaveBeenLastCalledWith('Old VMs')
    expect(store.filtered.every((e) => e.jobName === 'Old VMs')).toBe(true)
  })

  it('leaves out a group with no names', async () => {
    current.listJobs = vi.fn(async () => [{ id: 1, name: 'Nightly' }, { id: 2, name: 'Weekly' }])
    await mountLogs()
    expect([...jobSelect().querySelectorAll('optgroup')].map((g) => g.label)).toEqual(['Current Jobs'])
  })

  it('shows one flat list when the Jobs cannot be loaded', async () => {
    current.listJobs = vi.fn(async () => { throw new Error('HTTP 500') })
    await mountLogs()
    expect(jobSelect().querySelectorAll('optgroup')).toHaveLength(0)
    expect([...jobSelect().options].map((o) => o.textContent)).toEqual(['All', 'Nightly', 'Weekly'])
  })

  it('asks for the Job list once, without reloading the logs', async () => {
    const { store } = await mountLogs()
    expect(current.listJobs).toHaveBeenCalledOnce()
    expect(store.load).toHaveBeenCalledOnce()
  })
})
