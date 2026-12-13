// Settings → Notification Channels: the Email (SMTP) provider form (#787).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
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
const mail = {
  ...unraid, id: 4, name: 'Mail', type: 'email', builtin: false,
  config: { host: 'smtp.example.com', port: 587, tls_mode: 'starttls', username: 'vault@example.com', password: MARKER, from: 'vault@example.com', to: 'ops@example.com' },
}
const relay = { ...mail, id: 5, name: 'Relay', config: { host: '192.168.1.25', tls_mode: 'none', from: 'vault@example.com', to: 'ops@example.com' }, warnings: ['plaintext_lan'] }
const catalog = {
  events: [{ key: 'backup.failure', label: 'Backup failed', group: 'Backups' }],
  providers: [{ type: 'email', label: 'Email (SMTP)' }, { type: 'unraid', label: 'Unraid' }],
}

beforeEach(() => {
  vi.clearAllMocks()
  vi.mocked(api.listNotificationChannels).mockResolvedValue([unraid, mail, relay])
  vi.mocked(api.getNotificationEvents).mockResolvedValue(catalog)
})

async function renderList() {
  render(NotificationChannels, { ontoast: () => {} })
  await screen.findByTestId('channel-4')
}

// Settings adds a channel by picking its provider, then Add Channel (#786).
async function addEmail() {
  await fireEvent.change(screen.getByRole('combobox', { name: 'Provider for the new channel' }), { target: { value: 'email' } })
  await fireEvent.click(screen.getByRole('button', { name: 'Add Channel' }))
}

const field = (dialog, label) => within(dialog).getByLabelText(new RegExp(`^${label}`), { selector: 'input, select' })

describe('Email (SMTP) channel', () => {
  it('marks an unencrypted relay in the list, in words', async () => {
    await renderList()
    expect(within(screen.getByTestId('channel-5')).getByText('Unencrypted SMTP')).toBeTruthy()
    expect(within(screen.getByTestId('channel-4')).queryByText('Unencrypted SMTP')).toBeNull()
  })

  it('adds a channel, warns about None and sends a draft test', async () => {
    vi.mocked(api.testNotificationDraft).mockResolvedValue({ message: 'ok' })
    await renderList()
    await addEmail()
    const dialog = await screen.findByRole('dialog', { name: 'Add Email (SMTP) Channel' })
    expect(field(dialog, 'Encryption').value).toBe('starttls')
    expect(within(dialog).queryByRole('note')).toBeNull()

    await fireEvent.input(within(dialog).getByLabelText('Name'), { target: { value: 'Home relay' } })
    await fireEvent.input(field(dialog, 'SMTP Server'), { target: { value: '192.168.1.25' } })
    await fireEvent.change(field(dialog, 'Encryption'), { target: { value: 'none' } })
    const warning = within(dialog).getByRole('note')
    expect(warning.textContent).toContain('Warning:')
    expect(warning.textContent).toContain('unencrypted')
    await fireEvent.input(field(dialog, 'From'), { target: { value: 'vault@example.com' } })
    await fireEvent.input(field(dialog, 'To'), { target: { value: 'ops@example.com, me@example.com' } })

    await fireEvent.click(within(dialog).getByRole('button', { name: 'Send Test' }))
    expect(await within(dialog).findByText('Test notification sent.')).toBeTruthy()
    expect(api.testNotificationDraft).toHaveBeenCalledWith(expect.objectContaining({
      name: 'Home relay', type: 'email',
      config: { host: '192.168.1.25', tls_mode: 'none', from: 'vault@example.com', to: 'ops@example.com, me@example.com' },
    }))
  })

  it('requires the server, sender and recipients before saving', async () => {
    await renderList()
    await addEmail()
    const dialog = await screen.findByRole('dialog', { name: 'Add Email (SMTP) Channel' })
    await fireEvent.input(within(dialog).getByLabelText('Name'), { target: { value: 'Mail' } })
    expect(within(dialog).getByText('Enter SMTP Server to continue.')).toBeTruthy()
    expect(within(dialog).getByRole('button', { name: 'Save Channel' }).hasAttribute('disabled')).toBe(true)
  })

  it('keeps the masked password when testing an edited channel', async () => {
    vi.mocked(api.testNotificationDraft).mockRejectedValue(new Error('Test notification failed: email: send: 550 No such user'))
    await renderList()
    await fireEvent.click(screen.getByRole('button', { name: 'Edit Mail' }))
    const dialog = await screen.findByRole('dialog', { name: 'Edit Mail' })
    expect(field(dialog, 'Port').value).toBe('587')
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Send Test' }))
    expect(await within(dialog).findByText(/550 No such user/)).toBeTruthy()
    await waitFor(() => expect(api.testNotificationDraft).toHaveBeenCalledWith(expect.objectContaining({
      id: 4, type: 'email',
      config: expect.objectContaining({ host: 'smtp.example.com', port: '587', password: MARKER }),
    })))
  })
})
