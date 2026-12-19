// Logs on a phone (#923): Wrap defaults from the screen width and the user's
// choice is remembered; below 640 px Copy and Export move into the ⋮ menu,
// which a read-only replica gets too (without Purge).
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
import { createFixtureStore } from '../test-support/logs-store.svelte.js'
import { makeEntries } from '../test-support/logs-entries.js'
import { flush, installScrollBox } from '../test-support/scroll-box.js'

const current = vi.hoisted(() => ({ fixture: null, replica: false }))

vi.mock('../lib/unifiedlog.svelte.js', () => ({
  createUnifiedLogStore: () => current.fixture.store,
}))
vi.mock('../lib/clipboard.js', () => ({ copyText: vi.fn(async () => true) }))
vi.mock('../lib/api.js', async () => ({
  ...(await import('../test-support/scroll-box.js')).apiModuleMock(),
  isReplicaMode: () => current.replica,
}))

import Logs from './Logs.svelte'
import { copyText } from '../lib/clipboard.js'
import { logLine } from '../lib/logline.js'

const WRAP_KEY = 'vault-logs-wrap'
let geo
/** @type {{ matches: boolean, listeners: Set<(e: { matches: boolean }) => void> }} */
let screenWidth

/** Mock matchMedia so `(max-width: 639px)` matches when `phone` is true. */
function setScreen(phone) {
  screenWidth = { matches: phone, listeners: new Set() }
  const mq = (query) => ({
    media: query,
    get matches() { return query === '(max-width: 639px)' && screenWidth.matches },
    addEventListener: (_type, fn) => screenWidth.listeners.add(fn),
    removeEventListener: (_type, fn) => screenWidth.listeners.delete(fn),
  })
  vi.stubGlobal('matchMedia', vi.fn(mq))
}

beforeEach(() => {
  geo = installScrollBox({ clientHeight: 400, rowHeight: 20 })
  localStorage.clear()
  current.replica = false
})

afterEach(() => {
  geo.restore()
  current.fixture = null
  vi.unstubAllGlobals()
  localStorage.clear()
})

async function mountLogs({ entries = makeEntries(3) } = {}) {
  current.fixture = createFixtureStore({ entries })
  const view = render(Logs)
  await flush()
  return { ...view, ...current.fixture }
}

const wrapButton = () => screen.getByRole('button', { name: /^Wrap/ })
const more = () => screen.getByRole('button', { name: 'More log actions' })
async function openMenu() {
  await fireEvent.click(more())
  await flush()
  return screen.getByRole('menu', { name: 'More log actions' })
}
const menuItems = () => screen.queryAllByRole('menuitem').map((el) => el.textContent.trim())

describe('Wrap default and preference (#923)', () => {
  it('is on with no saved choice on a phone', async () => {
    setScreen(true)
    await mountLogs()
    expect(wrapButton().getAttribute('aria-pressed')).toBe('true')
    expect(screen.getByTitle('Log line 0').className).toContain('whitespace-pre-wrap')
  })

  it('is off with no saved choice at desktop width', async () => {
    setScreen(false)
    await mountLogs()
    expect(wrapButton().getAttribute('aria-pressed')).toBe('false')
  })

  it('is off when the browser has no matchMedia', async () => {
    vi.stubGlobal('matchMedia', undefined)
    await mountLogs()
    expect(wrapButton().getAttribute('aria-pressed')).toBe('false')
  })

  it('saves the choice when the user toggles Wrap', async () => {
    setScreen(true)
    await mountLogs()
    await fireEvent.click(wrapButton())
    await flush()
    expect(localStorage.getItem(WRAP_KEY)).toBe('off')
    await fireEvent.click(wrapButton())
    await flush()
    expect(localStorage.getItem(WRAP_KEY)).toBe('on')
  })

  it('lets a saved choice win over the width default', async () => {
    setScreen(true)
    localStorage.setItem(WRAP_KEY, 'off')
    const first = await mountLogs()
    expect(wrapButton().getAttribute('aria-pressed')).toBe('false')
    first.unmount()

    setScreen(false)
    localStorage.setItem(WRAP_KEY, 'on')
    await mountLogs()
    expect(wrapButton().getAttribute('aria-pressed')).toBe('true')
  })

  it('ignores a saved value it does not recognise', async () => {
    setScreen(false)
    localStorage.setItem(WRAP_KEY, 'sideways')
    await mountLogs()
    expect(wrapButton().getAttribute('aria-pressed')).toBe('false')
  })

  it('falls back to the width default and still toggles when localStorage throws', async () => {
    setScreen(true)
    const blocked = () => { throw new DOMException('blocked', 'SecurityError') }
    vi.spyOn(Storage.prototype, 'getItem').mockImplementation(blocked)
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(blocked)
    await mountLogs()
    expect(wrapButton().getAttribute('aria-pressed')).toBe('true')
    await fireEvent.click(wrapButton())
    await flush()
    expect(wrapButton().getAttribute('aria-pressed')).toBe('false')
  })

  it('shows a short label on phones and the on/off text from sm up', async () => {
    setScreen(true)
    await mountLogs()
    const state = wrapButton().querySelector('[data-toggle-state]')
    expect(state?.textContent).toBe(': on')
    expect(state?.className).toContain('max-sm:hidden')
  })
})

describe('Copy and Export on a phone (#923)', () => {
  it('moves them into the ⋮ menu above Purge, with a separator', async () => {
    setScreen(true)
    await mountLogs()
    expect(screen.queryByTitle('Copy all filtered logs')).toBeNull()
    expect(screen.queryByTitle('Export logs')).toBeNull()
    const menu = await openMenu()
    expect(menuItems()).toEqual(['Copy all', 'Export', 'Purge all logs…'])
    expect(menu.querySelector('[role="separator"]')).not.toBeNull()
  })

  it('keeps them as buttons at desktop width', async () => {
    setScreen(false)
    await mountLogs()
    expect(screen.getByTitle('Copy all filtered logs')).toBeTruthy()
    expect(screen.getByTitle('Export logs')).toBeTruthy()
    await openMenu()
    expect(menuItems()).toEqual(['Purge all logs…'])
  })

  it('follows the screen width as it changes', async () => {
    setScreen(false)
    await mountLogs()
    expect(screen.getByTitle('Export logs')).toBeTruthy()
    screenWidth.matches = true
    for (const fn of screenWidth.listeners) fn({ matches: true })
    await flush()
    expect(screen.queryByTitle('Export logs')).toBeNull()
  })

  it('copies the filtered lines, closes the menu, returns focus and confirms', async () => {
    setScreen(true)
    const { store } = await mountLogs()
    await openMenu()
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Copy all' }))
    await flush()
    expect(copyText).toHaveBeenCalledWith(store.filtered.map((e) => logLine(e)).join('\n'))
    expect(screen.queryByRole('menu')).toBeNull()
    expect(document.activeElement).toBe(more())
    expect(screen.getByText('Copied 3 lines')).toBeTruthy()
  })

  it('says so when the copy fails', async () => {
    setScreen(true)
    copyText.mockResolvedValueOnce(false)
    await mountLogs({ entries: makeEntries(1) })
    await openMenu()
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Copy all' }))
    await flush()
    expect(screen.getByRole('alert').textContent).toContain('Could not copy the logs')
  })

  it('confirms a single line in the singular', async () => {
    setScreen(true)
    await mountLogs({ entries: makeEntries(1) })
    await openMenu()
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Copy all' }))
    await flush()
    expect(screen.getByText('Copied 1 line')).toBeTruthy()
  })

  it('exports the filtered lines as a download and closes the menu', async () => {
    setScreen(true)
    const created = []
    vi.stubGlobal('URL', Object.assign(Object.create(URL), {
      createObjectURL: vi.fn((blob) => { created.push(blob); return 'blob:logs' }),
      revokeObjectURL: vi.fn(),
    }))
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
    const { store } = await mountLogs()
    await openMenu()
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Export' }))
    await flush()
    expect(click).toHaveBeenCalledOnce()
    expect(await created[0].text()).toBe(store.filtered.map((e) => logLine(e)).join('\n'))
    expect(screen.queryByRole('menu')).toBeNull()
    expect(document.activeElement).toBe(more())
  })

  it('disables them when no line matches', async () => {
    setScreen(true)
    await mountLogs({ entries: [] })
    await openMenu()
    expect(screen.getByRole('menuitem', { name: 'Copy all' }).disabled).toBe(true)
    expect(screen.getByRole('menuitem', { name: 'Export' }).disabled).toBe(true)
  })

  it('closes on Escape from a menu item and returns focus to ⋮, and closes when focus leaves', async () => {
    setScreen(true)
    await mountLogs()
    await openMenu()
    const copy = screen.getByRole('menuitem', { name: 'Copy all' })
    copy.focus()
    await fireEvent.keyDown(copy, { key: 'Escape' })
    await flush()
    expect(screen.queryByRole('menu')).toBeNull()
    expect(document.activeElement).toBe(more())

    await openMenu()
    const exp = screen.getByRole('menuitem', { name: 'Export' })
    await fireEvent.focusOut(more().parentElement, { relatedTarget: exp })
    await flush()
    expect(screen.getByRole('menu')).toBeTruthy()
    await fireEvent.focusOut(more().parentElement, { relatedTarget: document.body })
    await flush()
    expect(screen.queryByRole('menu')).toBeNull()
  })
})

describe('⋮ menu on a read-only replica (#923)', () => {
  it('shows Copy and Export but not Purge on a phone', async () => {
    setScreen(true)
    current.replica = true
    await mountLogs()
    await openMenu()
    expect(menuItems()).toEqual(['Copy all', 'Export'])
    expect(screen.getByRole('menu').querySelector('[role="separator"]')).toBeNull()
  })

  it('has no ⋮ at desktop width, where Copy and Export are buttons', async () => {
    setScreen(false)
    current.replica = true
    await mountLogs()
    expect(screen.queryByRole('button', { name: 'More log actions' })).toBeNull()
    expect(screen.getByTitle('Copy all filtered logs')).toBeTruthy()
  })
})
