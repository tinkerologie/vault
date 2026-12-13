// Settings → Notification Channels and the Job Editor channel picker (#783).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import { api } from '../../lib/api.js'
import NotificationChannels from './NotificationChannels.svelte'
import JobChannelPicker from './JobChannelPicker.svelte'
import JobChannelPickerHarness from '../../test-support/JobChannelPickerHarness.svelte'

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
const unraid = { id: 1, name: 'Unraid', type: 'unraid', enabled: true, builtin: true, events: ['backup.failure', 'anomaly'], min_anomaly_severity: '', config: {}, credentials_locked: false, warnings: [], job_count: 0, last_sent_at: null, last_error: '', last_error_at: null }
const discord = { ...unraid, id: 2, name: 'Ops', type: 'discord', builtin: false, config: { webhook_url: MARKER, mention_on: 'never' }, job_count: 1, last_error: 'HTTP 404', last_error_at: '2026-12-01T10:00:00Z' }
const catalog = {
  events: [
    { key: 'backup.failure', label: 'Backup failed', group: 'Backups' },
    { key: 'anomaly', label: 'Anomaly detected', group: 'Anomalies' },
  ],
  providers: [{ type: 'discord', label: 'Discord' }, { type: 'unraid', label: 'Unraid' }],
}

beforeEach(() => {
  vi.mocked(api.listNotificationChannels).mockResolvedValue([unraid, discord])
  vi.mocked(api.getNotificationEvents).mockResolvedValue(catalog)
})

async function renderList(props = {}) {
  const toasts = []
  render(NotificationChannels, { ontoast: (m, t) => toasts.push([m, t]), ...props })
  await screen.findByTestId('channel-2')
  return toasts
}

describe('NotificationChannels', () => {
  it('shows each channel with its delivery error and no delete for Unraid', async () => {
    await renderList()
    const ops = screen.getByTestId('channel-2')
    expect(ops.textContent).toContain('HTTP 404')
    expect(ops.textContent).toContain('1 Job')
    expect(within(screen.getByTestId('channel-1')).queryByRole('button', { name: 'Delete Unraid' })).toBeNull()
    expect(screen.getByRole('button', { name: 'Add Channel' })).toBeTruthy()
    const options = within(screen.getByRole('combobox', { name: 'Provider for the new channel' })).getAllByRole('option').map((o) => o.textContent)
    expect(options).toEqual(['Discord'])
  })

  it('marks a Credentials Locked channel and blocks its test', async () => {
    vi.mocked(api.listNotificationChannels).mockResolvedValue([unraid, { ...discord, credentials_locked: true }])
    await renderList()
    expect(screen.getByText('Credentials Locked')).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Send a test to Ops' }).hasAttribute('disabled')).toBe(true)
  })

  it('toggles a channel', async () => {
    vi.mocked(api.updateNotificationChannel).mockResolvedValue({ ...unraid, enabled: false })
    await renderList()
    await fireEvent.click(screen.getByRole('switch', { name: 'Enable Unraid' }))
    expect(api.updateNotificationChannel).toHaveBeenCalledWith(1, { enabled: false })
    await waitFor(() => expect(screen.getByRole('switch', { name: 'Enable Unraid' }).getAttribute('aria-checked')).toBe('false'))
  })

  it('tests a saved channel and refreshes its status', async () => {
    vi.mocked(api.testNotificationChannel).mockRejectedValue(new Error('Test notification failed: HTTP 401'))
    vi.mocked(api.getNotificationChannel).mockResolvedValue({ ...discord, last_error: 'HTTP 401', last_error_at: '2026-12-02T10:00:00Z' })
    const toasts = await renderList()
    await fireEvent.click(screen.getByRole('button', { name: 'Send a test to Ops' }))
    await waitFor(() => expect(screen.getByTestId('channel-2').textContent).toContain('HTTP 401'))
    expect(toasts).toContainEqual(['Test notification failed: HTTP 401', 'error'])
  })

  it('warns before deleting a channel that Jobs select, then reports the revert', async () => {
    vi.mocked(api.getNotificationChannel).mockResolvedValue({ ...discord, jobs: [{ id: 9, name: 'Nightly' }] })
    vi.mocked(api.deleteNotificationChannel).mockResolvedValue({ deleted: true, jobs_reverted: 1 })
    const toasts = await renderList()
    await fireEvent.click(screen.getByRole('button', { name: 'Delete Ops' }))
    const dialog = await screen.findByRole('dialog', { name: 'Delete Ops?' })
    expect(dialog.textContent).toContain('Nightly')
    expect(dialog.textContent).toContain('every enabled channel')
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Delete Channel' }))
    await waitFor(() => expect(screen.queryByTestId('channel-2')).toBeNull())
    expect(toasts[0][0]).toContain('1 Job now notify every enabled channel')
  })

  it('groups the Restore Drill events and leaves drill.success off a new channel (#795)', async () => {
    vi.mocked(api.getNotificationEvents).mockResolvedValue({
      ...catalog,
      events: [
        ...catalog.events,
        { key: 'drill.failure', label: 'Restore Drill failed', group: 'Restore Drill' },
        { key: 'drill.success', label: 'Restore Drill passed', group: 'Restore Drill', opt_in: true },
      ],
    })
    vi.mocked(api.createNotificationChannel).mockImplementation(async (body) => ({ ...discord, ...body, id: 3, config: { webhook_url: MARKER } }))
    await renderList()
    await fireEvent.click(screen.getByRole('button', { name: 'Add Channel' }))
    const dialog = await screen.findByRole('dialog', { name: 'Add Discord Channel' })
    expect(within(dialog).getByText('Restore Drill')).toBeTruthy()
    expect(within(dialog).getByLabelText('Restore Drill failed').checked).toBe(true)
    const success = within(dialog).getByLabelText('Restore Drill passed')
    expect(success.checked).toBe(false)
    await fireEvent.click(success)
    await fireEvent.input(within(dialog).getByLabelText('Name'), { target: { value: 'Drills' } })
    await fireEvent.input(within(dialog).getByLabelText('Webhook URL (required)', { selector: 'input' }), { target: { value: 'https://discord.com/api/webhooks/1/t' } })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Save Channel' }))
    await waitFor(() => expect(api.createNotificationChannel).toHaveBeenCalled())
    expect(vi.mocked(api.createNotificationChannel).mock.calls.at(-1)[0].events).toEqual(['backup.failure', 'anomaly', 'drill.failure', 'drill.success'])
  })

  it('adds a Discord channel after a draft test', async () => {
    vi.mocked(api.testNotificationDraft).mockResolvedValue({ message: 'ok' })
    vi.mocked(api.createNotificationChannel).mockImplementation(async (body) => ({ ...discord, ...body, id: 3, config: { webhook_url: MARKER } }))
    await renderList()
    await fireEvent.click(screen.getByRole('button', { name: 'Add Channel' }))
    const dialog = await screen.findByRole('dialog', { name: 'Add Discord Channel' })
    const save = within(dialog).getByRole('button', { name: 'Save Channel' })
    expect(save.hasAttribute('disabled')).toBe(true)
    await fireEvent.input(within(dialog).getByLabelText('Name'), { target: { value: 'Alerts' } })
    await fireEvent.input(within(dialog).getByLabelText(/^Webhook URL/, { selector: 'input' }), { target: { value: 'https://discord.com/api/webhooks/1/t' } })
    await fireEvent.click(within(dialog).getByLabelText('Anomaly detected'))
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Send Test' }))
    expect(await within(dialog).findByText('Test notification sent.')).toBeTruthy()
    expect(api.testNotificationDraft).toHaveBeenCalledWith(expect.objectContaining({
      name: 'Alerts', type: 'discord', events: ['backup.failure'], config: { webhook_url: 'https://discord.com/api/webhooks/1/t', mention_on: 'never' },
    }))
    expect(vi.mocked(api.testNotificationDraft).mock.calls[0][0]).not.toHaveProperty('id')
    await fireEvent.click(save)
    await waitFor(() => expect(screen.getByTestId('channel-3')).toBeTruthy())
  })

  it('keeps the masked webhook when editing and shows a save error inline', async () => {
    vi.mocked(api.updateNotificationChannel).mockRejectedValue(new Error('a notification channel with this name already exists'))
    vi.mocked(api.testNotificationDraft).mockRejectedValue(new Error('Test notification failed: HTTP 404'))
    await renderList()
    await fireEvent.click(screen.getByRole('button', { name: 'Edit Ops' }))
    const dialog = await screen.findByRole('dialog', { name: 'Edit Ops' })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Send Test' }))
    expect(await within(dialog).findByText('Test notification failed: HTTP 404')).toBeTruthy()
    expect(api.testNotificationDraft).toHaveBeenCalledWith(expect.objectContaining({ id: 2, config: { webhook_url: MARKER, mention_on: 'never' } }))
    await fireEvent.change(within(dialog).getByLabelText('Anomaly alerts on this channel'), { target: { value: 'critical' } })
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Save Channel' }))
    expect((await within(dialog).findByRole('alert')).textContent).toContain('already exists')
    expect(api.updateNotificationChannel).toHaveBeenCalledWith(2, expect.objectContaining({ min_anomaly_severity: 'critical' }))
  })

  it('hides every change control on a read-only replica', async () => {
    await renderList({ readOnly: true })
    expect(screen.queryByRole('button', { name: 'Add Channel' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Edit Ops' })).toBeNull()
    expect(screen.getByRole('switch', { name: 'Enable Ops' }).hasAttribute('disabled')).toBe(true)
  })

  it('reports a load failure', async () => {
    vi.mocked(api.listNotificationChannels).mockRejectedValue(new Error('offline'))
    render(NotificationChannels)
    expect((await screen.findByRole('alert')).textContent).toContain('offline')
  })
})

describe('JobChannelPicker', () => {
  it('explains the all-channels default and narrows to the picked channels', async () => {
    const view = render(JobChannelPicker, { selected: [] })
    const ops = await screen.findByRole('checkbox', { name: /Ops/ })
    expect(screen.getByText(/every enabled channel/)).toBeTruthy()
    await fireEvent.click(ops)
    expect(await screen.findByText(/only to the channel picked/)).toBeTruthy()
    await fireEvent.click(ops)
    expect(await screen.findByText(/every enabled channel/)).toBeTruthy()
    view.unmount()
  })

  it('drops a channel deleted since the Job was saved, so the Job still saves', async () => {
    const values = []
    render(JobChannelPickerHarness, { initial: [99, 2], onvalue: (ids) => values.push(ids) })
    await screen.findByRole('checkbox', { name: /Ops/ })
    expect(screen.getByText(/only to the channel picked/)).toBeTruthy()
    await waitFor(() => expect(values.at(-1)).toEqual([2]))
  })

  it('reports a load failure', async () => {
    vi.mocked(api.listNotificationChannels).mockRejectedValue(new Error('offline'))
    render(JobChannelPicker)
    expect((await screen.findByRole('alert')).textContent).toContain('offline')
  })
})
