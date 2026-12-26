// Settings → Notification Channels: the HTTP push provider forms (#786).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, within } from '@testing-library/svelte'
import { api } from '../../lib/api.js'
import NotificationChannels from './NotificationChannels.svelte'

vi.mock('../../lib/api.js', () => ({
  api: {
    listNotificationChannels: vi.fn(),
    getNotificationEvents: vi.fn(),
    getNotificationChannel: vi.fn(),
    createNotificationChannel: vi.fn(),
    updateNotificationChannel: vi.fn(),
    deleteNotificationChannel: vi.fn(),
    testNotificationChannel: vi.fn(),
    testNotificationDraft: vi.fn(),
  },
}))

const MARKER = '••••••••'
const unraid = { id: 1, name: 'Unraid', type: 'unraid', enabled: true, builtin: true, events: ['backup.failure'], min_anomaly_severity: '', config: {}, credentials_locked: false, warnings: [], job_count: 0, last_sent_at: null, last_error: '', last_error_at: null }
const hook = { ...unraid, id: 4, name: 'n8n', type: 'webhook', builtin: false, config: { webhook_url: MARKER, auth_header: MARKER }, warnings: ['plaintext_lan'] }
const catalog = {
  events: [{ key: 'backup.failure', label: 'Backup failed', group: 'Backups' }],
  providers: ['discord', 'email', 'gotify', 'ntfy', 'pushover', 'slack', 'telegram', 'unraid', 'webhook'].map((type) => ({
    type,
    label: { ntfy: 'ntfy', pushover: 'Pushover', gotify: 'Gotify', slack: 'Slack', telegram: 'Telegram', webhook: 'Generic Webhook', discord: 'Discord', email: 'Email (SMTP)', unraid: 'Unraid' }[type],
  })),
}

beforeEach(() => {
  vi.clearAllMocks()
  vi.mocked(api.listNotificationChannels).mockResolvedValue([unraid, hook])
  vi.mocked(api.getNotificationEvents).mockResolvedValue(catalog)
  vi.mocked(api.testNotificationDraft).mockResolvedValue({ message: 'ok' })
})

async function openNew(label) {
  render(NotificationChannels, { ontoast: () => {} })
  await screen.findByTestId('channel-4')
  const picker = screen.getByRole('combobox', { name: 'Provider for the new channel' })
  const type = catalog.providers.find((p) => p.label === label).type
  await fireEvent.change(picker, { target: { value: type } })
  await fireEvent.click(screen.getByRole('button', { name: 'Add Channel' }))
  const dialog = await screen.findByRole('dialog', { name: `Add ${label} Channel` })
  await fireEvent.input(within(dialog).getByLabelText('Name'), { target: { value: label + ' alerts' } })
  return dialog
}

const input = (dialog, label) => within(dialog).getByLabelText(new RegExp('^' + label), { selector: 'input, select' })

describe('push provider forms', () => {
  it('offers every configurable provider, Email included, sorted, and never Unraid', async () => {
    render(NotificationChannels, { ontoast: () => {} })
    await screen.findByTestId('channel-4')
    const options = within(screen.getByRole('combobox', { name: 'Provider for the new channel' })).getAllByRole('option').map((o) => o.textContent)
    expect(options).toEqual(['Discord', 'Email (SMTP)', 'Generic Webhook', 'Gotify', 'ntfy', 'Pushover', 'Slack', 'Telegram'])
  })

  it('ntfy: warns about plain http on the LAN and refuses a token with a login', async () => {
    const dialog = await openNew('ntfy')
    const test = within(dialog).getByRole('button', { name: 'Send Test' })
    expect(test.hasAttribute('disabled')).toBe(true)
    await fireEvent.input(input(dialog, 'Topic'), { target: { value: 'vault-alerts' } })
    expect(test.hasAttribute('disabled')).toBe(false)
    expect(within(dialog).queryByText(/Plain HTTP:/)).toBeNull()
    await fireEvent.input(input(dialog, 'Server URL'), { target: { value: 'http://192.168.1.20:8080' } })
    expect(within(dialog).getByText(/Plain HTTP:/).closest('p').id).toBe(input(dialog, 'Server URL').getAttribute('aria-describedby').split(' ').find((x) => x.endsWith('-plain')))
    await fireEvent.input(input(dialog, 'Access Token'), { target: { value: 'tk_1' } })
    await fireEvent.input(input(dialog, 'Username'), { target: { value: 'u' } })
    expect(within(dialog).getByText('Use an access token or a username and password, not both.')).toBeTruthy()
    expect(input(dialog, 'Access Token').getAttribute('aria-invalid')).toBe('true')
    expect(test.hasAttribute('disabled')).toBe(true)
    await fireEvent.input(input(dialog, 'Username'), { target: { value: '' } })
    await fireEvent.change(input(dialog, 'Priority'), { target: { value: '5' } })
    await fireEvent.click(test)
    expect(api.testNotificationDraft).toHaveBeenCalledWith(expect.objectContaining({
      type: 'ntfy', config: { server_url: 'http://192.168.1.20:8080', topic: 'vault-alerts', token: 'tk_1', priority: '5' },
    }))
  })

  it('Pushover: shows retry and expire only for Emergency and checks their bounds', async () => {
    const dialog = await openNew('Pushover')
    await fireEvent.input(input(dialog, 'Application Token'), { target: { value: 'azGDORePK8gMaC0QOYAMyEEuzJnyUi' } })
    await fireEvent.input(input(dialog, 'User Key'), { target: { value: 'uQiRzpo4DXghDmr9QzzfQu27cmVRsG' } })
    expect(within(dialog).queryByLabelText(/^Retry/)).toBeNull()
    await fireEvent.change(input(dialog, 'Priority'), { target: { value: '2' } })
    await fireEvent.input(input(dialog, 'Retry'), { target: { value: '10' } })
    expect(within(dialog).getByText('Retry (seconds) must be a whole number from 30 to 10800.')).toBeTruthy()
    expect(within(dialog).getByRole('button', { name: 'Save Channel' }).hasAttribute('disabled')).toBe(true)
    await fireEvent.input(input(dialog, 'Retry'), { target: { value: '30' } })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Send Test' }))
    expect(api.testNotificationDraft).toHaveBeenCalledWith(expect.objectContaining({
      type: 'pushover', config: { token: 'azGDORePK8gMaC0QOYAMyEEuzJnyUi', user_key: 'uQiRzpo4DXghDmr9QzzfQu27cmVRsG', priority: '2', retry: '30' },
    }))
  })

  it('Gotify: needs an http(s) server and a priority from 0 to 10', async () => {
    const dialog = await openNew('Gotify')
    await fireEvent.input(input(dialog, 'Server URL'), { target: { value: 'gotify.lan' } })
    await fireEvent.input(input(dialog, 'Application Token'), { target: { value: 'AppToken' } })
    expect(within(dialog).getByText('Server URL must start with http:// or https://.')).toBeTruthy()
    await fireEvent.input(input(dialog, 'Server URL'), { target: { value: 'https://push.example.de' } })
    // Letters are not dropped as if the field were blank (Firefox lets them in).
    expect(input(dialog, 'Priority').getAttribute('inputmode')).toBe('numeric')
    await fireEvent.input(input(dialog, 'Priority'), { target: { value: '6o' } })
    expect(within(dialog).getByText('Priority must be a whole number from 0 to 10.')).toBeTruthy()
    expect(within(dialog).getByRole('button', { name: 'Save Channel' }).hasAttribute('disabled')).toBe(true)
    await fireEvent.input(input(dialog, 'Priority'), { target: { value: '11' } })
    expect(within(dialog).getByText('Priority must be a whole number from 0 to 10.')).toBeTruthy()
    await fireEvent.input(input(dialog, 'Priority'), { target: { value: '0' } })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Send Test' }))
    expect(api.testNotificationDraft).toHaveBeenCalledWith(expect.objectContaining({ type: 'gotify', config: { server_url: 'https://push.example.de', token: 'AppToken', priority: '0' } }))
  })

  it('asks before it closes an edited channel, and not before an unchanged one', async () => {
    const { unmount } = render(NotificationChannels, { ontoast: () => {} })
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit n8n' }))
    await fireEvent.click(within(await screen.findByRole('dialog', { name: 'Edit n8n' })).getByRole('button', { name: 'Close' }))
    expect(screen.queryByRole('dialog')).toBeNull()
    unmount()

    const dialog = await openNew('Gotify')
    await fireEvent.input(input(dialog, 'Server URL'), { target: { value: 'https://push.example.de' } })
    await fireEvent(dialog, new Event('cancel', { cancelable: true })) // Escape
    await fireEvent.click(await screen.findByRole('button', { name: 'Keep editing' }))
    expect(input(dialog, 'Server URL').value).toBe('https://push.example.de')
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }))
    await fireEvent.click(await screen.findByRole('button', { name: 'Discard' }))
    expect(screen.queryByRole('dialog')).toBeNull()
  })

  it('Slack and Telegram: secret fields are masked inputs', async () => {
    const slack = await openNew('Slack')
    expect(input(slack, 'Webhook URL').getAttribute('type')).toBe('password')
    await fireEvent.click(within(slack).getByRole('button', { name: 'Cancel' }))
    document.body.innerHTML = ''
    const tg = await openNew('Telegram')
    expect(input(tg, 'Bot Token').getAttribute('type')).toBe('password')
    await fireEvent.input(input(tg, 'Bot Token'), { target: { value: '123:abc' } })
    await fireEvent.input(input(tg, 'Chat ID'), { target: { value: '-100123' } })
    await fireEvent.input(input(tg, 'Topic ID'), { target: { value: '0' } })
    expect(within(tg).getByText('Topic ID must be a whole number 1 or more.')).toBeTruthy()
    await fireEvent.input(input(tg, 'Topic ID'), { target: { value: '7' } })
    await fireEvent.click(within(tg).getByRole('button', { name: 'Send Test' }))
    expect(api.testNotificationDraft).toHaveBeenCalledWith(expect.objectContaining({ type: 'telegram', config: { token: '123:abc', chat_id: '-100123', message_thread_id: '7' } }))
  })

  it('Generic Webhook: keeps masked secrets, warns from the saved channel and checks the signing secret', async () => {
    render(NotificationChannels, { ontoast: () => {} })
    await screen.findByTestId('channel-4')
    await fireEvent.click(screen.getByRole('button', { name: 'Edit n8n' }))
    const dialog = await screen.findByRole('dialog', { name: 'Edit n8n' })
    expect(within(dialog).getByText(/Plain HTTP:/)).toBeTruthy()
    await fireEvent.input(input(dialog, 'Signing Secret'), { target: { value: 'too-short' } })
    expect(within(dialog).getByText('Signing Secret must be at least 16 characters.')).toBeTruthy()
    await fireEvent.input(input(dialog, 'Signing Secret'), { target: { value: '0123456789abcdef' } })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Send Test' }))
    expect(api.testNotificationDraft).toHaveBeenCalledWith(expect.objectContaining({
      id: 4, type: 'webhook', config: { webhook_url: MARKER, auth_header: MARKER, secret: '0123456789abcdef' },
    }))
    await fireEvent.input(input(dialog, 'URL'), { target: { value: 'https://n8n.example.com/webhook/x' } })
    expect(within(dialog).queryByText(/Plain HTTP:/)).toBeNull()
  })
})
