// Google Drive sign-in inside the destination form (#1091).
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'

const api = vi.hoisted(() => ({
  gdriveStatus: vi.fn(),
  gdriveConnect: vi.fn(),
  gdrivePoll: vi.fn(),
  createStorage: vi.fn(),
}))
vi.mock('../lib/api.js', () => ({ api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }) }))
vi.mock('../lib/clipboard.js', () => ({ copyText: vi.fn(async () => true) }))

import StorageForm from './StorageForm.svelte'

const started = { device_code: 'dev', user_code: 'ABCD-EFGH', verification_url: 'https://www.google.com/device', expires_in: 60, interval: 5 }
const drive = (config, extra = {}) => ({ name: 'Drive', type: 'gdrive', config: JSON.stringify(config), ...extra })
const httpError = (status, message) => Object.assign(new Error(message), { status })
const tick = (ms) => vi.advanceTimersByTimeAsync(ms)
const button = (name) => screen.getByRole('button', { name })

beforeEach(() => {
  vi.useFakeTimers()
  api.gdriveStatus.mockReset().mockResolvedValue({ built_in_client: true })
  api.gdriveConnect.mockReset().mockResolvedValue(started)
  api.gdrivePoll.mockReset().mockResolvedValue({ status: 'pending' })
})
afterEach(() => vi.useRealTimers())

async function open(initial = drive({})) {
  const view = render(StorageForm, { props: { initial } })
  await tick(0)
  return view
}

describe('Google Drive sign-in', () => {
  it('shows the code, waits, and connects', async () => {
    await open()
    await fireEvent.click(button('Connect Google Drive'))
    await tick(0)
    expect(screen.getByText('ABCD-EFGH')).toBeTruthy()
    const link = screen.getByRole('link', { name: 'Copy code and open Google' })
    expect(link.getAttribute('href')).toBe('https://www.google.com/device')
    link.addEventListener('click', (e) => e.preventDefault())
    await fireEvent.click(link)
    await tick(0)
    expect(screen.getByText(/Code copied/)).toBeTruthy()

    await tick(5000)
    expect(api.gdrivePoll).toHaveBeenCalledTimes(1)
    expect(api.gdrivePoll.mock.calls[0][0]).toMatchObject({ type: 'gdrive', device_code: 'dev' })
    api.gdrivePoll.mockResolvedValueOnce({ status: 'slow_down' })
    await tick(5000)
    await tick(5000)
    expect(api.gdrivePoll).toHaveBeenCalledTimes(2) // now every 10 seconds
    api.gdrivePoll.mockResolvedValueOnce({ status: 'connected', refresh_token: 'tok' })
    await tick(5000)
    expect(screen.getByText('Connected to Google Drive.')).toBeTruthy()
    expect(button('Reconnect')).toBeTruthy()
    await tick(60000)
    expect(api.gdrivePoll).toHaveBeenCalledTimes(3)
  })

  it.each([
    [{ status: 'denied' }, /denied/],
    [{ status: 'expired' }, /expired/],
  ])('ends on %o', async (answer, message) => {
    await open()
    api.gdrivePoll.mockResolvedValue(answer)
    await fireEvent.click(button('Connect Google Drive'))
    await tick(5000)
    expect(screen.getByRole('alert').textContent).toMatch(message)
    expect(button('Connect Google Drive')).toBeTruthy()
  })

  it('survives a lost request but not a refusal', async () => {
    await open()
    api.gdrivePoll.mockRejectedValueOnce(httpError(502, 'no route'))
    await fireEvent.click(button('Connect Google Drive'))
    await tick(5000)
    expect(screen.getByText('no route')).toBeTruthy()
    expect(screen.getByText('ABCD-EFGH')).toBeTruthy()
    api.gdrivePoll.mockRejectedValueOnce(httpError(400, 'bad client'))
    await tick(5000)
    expect(screen.getByText('bad client')).toBeTruthy()
    expect(screen.queryByText('ABCD-EFGH')).toBeNull()
  })

  it('clears the error of a lost request once connected', async () => {
    await open()
    api.gdrivePoll.mockRejectedValueOnce(httpError(502, 'no route'))
    await fireEvent.click(button('Connect Google Drive'))
    await tick(5000)
    api.gdrivePoll.mockResolvedValueOnce({ status: 'connected', refresh_token: 'tok' })
    await tick(5000)
    expect(screen.getByText('Connected to Google Drive.')).toBeTruthy()
    expect(screen.queryByText('no route')).toBeNull()
  })

  it('ends a sign-in when the client secret changes', async () => {
    await open(drive({ client_id: 'mine', client_secret: 'old' }))
    await fireEvent.click(button('Connect Google Drive'))
    await tick(0)
    await fireEvent.input(document.getElementById('gd_secret'), { target: { value: 'new' } })
    await tick(20000)
    expect(api.gdrivePoll).not.toHaveBeenCalled()
    expect(button('Connect Google Drive')).toBeTruthy()
  })

  it('gives up when the code runs out', async () => {
    await open()
    await fireEvent.click(button('Connect Google Drive'))
    await tick(70000)
    expect(screen.getByRole('alert').textContent).toMatch(/expired/)
  })

  it('reports a sign-in that cannot start, and can be cancelled', async () => {
    await open()
    api.gdriveConnect.mockRejectedValueOnce(httpError(502, 'invalid_client'))
    await fireEvent.click(button('Connect Google Drive'))
    await tick(0)
    expect(screen.getByRole('alert').textContent).toMatch(/invalid_client/)
    await fireEvent.click(button('Connect Google Drive'))
    await tick(0)
    await fireEvent.click(button('Cancel sign-in'))
    await tick(20000)
    expect(api.gdrivePoll).not.toHaveBeenCalled()
  })

  it('stops asking when the form closes', async () => {
    const { unmount } = await open()
    await fireEvent.click(button('Connect Google Drive'))
    await tick(0)
    unmount()
    await tick(20000)
    expect(api.gdrivePoll).not.toHaveBeenCalled()
  })

  it('does not save without a sign-in', async () => {
    const { container } = await open()
    await fireEvent.submit(container.querySelector('form'))
    await tick(0)
    expect(screen.getByText('Connect Google Drive first.')).toBeTruthy()
    expect(api.createStorage).not.toHaveBeenCalled()
  })

  it('keeps a saved sign-in until the client changes', async () => {
    await open(drive({ client_id: 'mine', client_secret: '••••••••', refresh_token: '••••••••', base_path: 'Vault' }, { id: 3 }))
    expect(screen.getByText('Connected to Google Drive.')).toBeTruthy()
    expect(document.getElementById('gd_secret').getAttribute('placeholder')).toBe('Saved')
    await fireEvent.input(document.getElementById('gd_client'), { target: { value: 'other' } })
    expect(screen.queryByText('Connected to Google Drive.')).toBeNull()
    expect(button('Connect Google Drive')).toBeTruthy()

    // Back to Vault's client: the stored secret must not be sent along.
    await fireEvent.input(document.getElementById('gd_client'), { target: { value: '' } })
    await fireEvent.click(button('Connect Google Drive'))
    await tick(0)
    expect(JSON.parse(api.gdriveConnect.mock.calls[0][0].config)).toMatchObject({ client_id: '', client_secret: '', refresh_token: '' })
  })

  it('asks for a client when the build has none', async () => {
    api.gdriveStatus.mockResolvedValue({ built_in_client: false })
    await open()
    expect(screen.getByText('Your Google OAuth client')).toBeTruthy()
    expect(document.getElementById('gd_client').closest('details').open).toBe(true)
    expect(screen.getByText(/create a Google client and enter its details here/)).toBeTruthy()
    // It opens the steps, not the top of the section (#1100).
    expect(screen.getByRole('link', { name: 'Show me how' }).getAttribute('href'))
      .toBe('https://tinkerologie.github.io/vault/guides/storage-destinations/#use-your-own-google-client')
  })

  it('still opens when the status cannot be read', async () => {
    api.gdriveStatus.mockRejectedValue(new Error('offline'))
    await open()
    expect(document.getElementById('gd_client').closest('details').open).toBe(false)
  })
})
