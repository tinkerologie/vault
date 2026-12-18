// Settings Global Dead Man's Switch card and Job Editor section (#788).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import { api } from '../../lib/api.js'
import GlobalDeadMansSwitch from './GlobalDeadMansSwitch.svelte'
import JobDeadMansSwitch from './JobDeadMansSwitch.svelte'

vi.mock('../../lib/api.js', () => ({
  api: {
    getDeadMansSwitch: vi.fn(),
    updateDeadMansSwitch: vi.fn(),
    testDeadMansSwitch: vi.fn(),
    getJobDeadMansSwitch: vi.fn(),
    updateJobDeadMansSwitch: vi.fn(),
    deleteJobDeadMansSwitch: vi.fn(),
    testJobDeadMansSwitch: vi.fn(),
  },
}))

const MARKER = '••••••••'
const off = {
  job_id: 0, configured: false, enabled: false, mode: 'healthchecks', push_url: '', interval: '15m',
  treat_partial_unhealthy: false, withhold_unhealthy: false, partial_healthy: false, credentials_locked: false,
  plaintext_http: false, last_ping_at: null, last_status: '', last_error: '', last_error_at: null,
  modes: ['healthchecks', 'uptime_kuma', 'generic'], intervals: ['5m', '15m', '30m', '1h', '6h', '24h'],
}
const on = { ...off, configured: true, enabled: true, push_url: MARKER, last_status: 'ok', last_ping_at: '2026-12-13T01:00:00Z' }

beforeEach(() => {
  vi.resetAllMocks()
})

describe('GlobalDeadMansSwitch', () => {
  it('stays quiet when unconfigured', async () => {
    vi.mocked(api.getDeadMansSwitch).mockResolvedValue(off)
    render(GlobalDeadMansSwitch)
    expect((await screen.findByTestId('dms-status')).textContent).toBe('Off')
    expect(screen.queryByText(/Last ping/)).toBeNull()
    expect(screen.getByRole('button', { name: 'Send Test Ping' }).hasAttribute('disabled')).toBe(true)
  })

  it('shows Last ping OK and Delivery Error in words', async () => {
    vi.mocked(api.getDeadMansSwitch).mockResolvedValue(on)
    const { unmount } = render(GlobalDeadMansSwitch)
    expect((await screen.findByTestId('dms-status')).textContent).toContain('Last ping: OK')
    unmount()
    vi.mocked(api.getDeadMansSwitch).mockResolvedValue({ ...on, last_status: 'delivery_error', last_error: 'endpoint returned HTTP 500', last_error_at: '2026-12-13T02:00:00Z' })
    render(GlobalDeadMansSwitch)
    const status = await screen.findByTestId('dms-status')
    expect(status.textContent).toContain('Last ping: Delivery Error')
    expect(status.textContent).toContain('endpoint returned HTTP 500')
  })

  it('auto-detects the mode from a pasted URL and saves the settings', async () => {
    vi.mocked(api.getDeadMansSwitch).mockResolvedValue(off)
    vi.mocked(api.updateDeadMansSwitch).mockResolvedValue({ ...on, mode: 'uptime_kuma', interval: '1h' })
    const toasts = []
    render(GlobalDeadMansSwitch, { ontoast: (m, t) => toasts.push([m, t]) })
    const url = await screen.findByLabelText('Push URL')
    await fireEvent.input(url, { target: { value: 'http://192.168.1.20:3001/api/push/AbC?status=up&msg=OK&ping=' } })
    expect(screen.getByText(/^Looks like Uptime Kuma/).getAttribute('role')).toBe('status')
    expect(screen.getByLabelText('Monitor').value).toBe('uptime_kuma')
    expect(screen.getByText(/Plain HTTP is allowed only/)).toBeTruthy()
    await fireEvent.change(screen.getByLabelText('Check-in interval'), { target: { value: '1h' } })
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Treat Partial Backups as unhealthy' }))
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Check in with an external monitor' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(api.updateDeadMansSwitch).toHaveBeenCalled())
    expect(vi.mocked(api.updateDeadMansSwitch).mock.calls[0][0]).toEqual({
      enabled: true, mode: 'uptime_kuma', push_url: 'http://192.168.1.20:3001/api/push/AbC?status=up&msg=OK&ping=',
      interval: '1h', treat_partial_unhealthy: true, withhold_unhealthy: false,
    })
    await waitFor(() => expect(toasts).toContainEqual(['Dead Man’s Switch saved', 'success']))
  })

  it('sends a Test Ping with the masked URL and reports status and latency', async () => {
    vi.mocked(api.getDeadMansSwitch).mockResolvedValue(on)
    vi.mocked(api.testDeadMansSwitch).mockResolvedValue({ ok: true, sent: true, status_code: 200, latency_ms: 84 })
    render(GlobalDeadMansSwitch)
    await fireEvent.click(await screen.findByRole('button', { name: 'Send Test Ping' }))
    expect(api.testDeadMansSwitch).toHaveBeenCalledWith({ mode: 'healthchecks', push_url: MARKER })
    expect((await screen.findByText(/Test ping delivered/)).textContent).toContain('HTTP 200 in 84 ms')
  })

  it('reports a failed Test Ping with what the monitor answered', async () => {
    vi.mocked(api.getDeadMansSwitch).mockResolvedValue(on)
    const err = Object.assign(new Error('Test ping failed: endpoint returned HTTP 404'), { ping: { status_code: 404, latency_ms: 31 } })
    vi.mocked(api.testDeadMansSwitch).mockRejectedValue(err)
    render(GlobalDeadMansSwitch)
    await fireEvent.click(await screen.findByRole('button', { name: 'Send Test Ping' }))
    expect((await screen.findByText(/Test ping failed/)).textContent).toContain('(HTTP 404 in 31 ms)')
  })

  it('shows a save error inline and marks Credentials Locked', async () => {
    vi.mocked(api.getDeadMansSwitch).mockResolvedValue({ ...on, credentials_locked: true })
    vi.mocked(api.updateDeadMansSwitch).mockRejectedValue(new Error('push URL: URL scheme is not allowed'))
    render(GlobalDeadMansSwitch)
    expect(await screen.findByText(/Credentials Locked:/)).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Send Test Ping' }).hasAttribute('disabled')).toBe(true)
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect((await screen.findByRole('alert')).textContent).toContain('scheme is not allowed')
  })

  it('hides actions on a read-only replica', async () => {
    vi.mocked(api.getDeadMansSwitch).mockResolvedValue(on)
    render(GlobalDeadMansSwitch, { readOnly: true })
    await screen.findByTestId('dms-status')
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull()
  })

  it('reports each adopted server state, shows unsaved edits and keeps a draft it is handed (#719)', async () => {
    vi.mocked(api.getDeadMansSwitch).mockResolvedValue(on)
    const onadopt = vi.fn()
    const draft = { enabled: true, mode: 'generic', push_url: 'https://example.com/ping', interval: '1h', treat_partial_unhealthy: false, withhold_unhealthy: false }
    const view = render(GlobalDeadMansSwitch, { draft, dirty: true, onadopt })
    expect(await screen.findByText('Unsaved changes')).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Save' }).getAttribute('aria-describedby')).toBe('unsaved-dead-mans')
    await waitFor(() => expect(screen.getAllByText(/Last ping/).length).toBeGreaterThan(0))
    expect(screen.getByLabelText('Check-in interval').value).toBe('1h')
    expect(onadopt).not.toHaveBeenCalled()
    view.unmount()

    render(GlobalDeadMansSwitch, { onadopt })
    await waitFor(() => expect(onadopt).toHaveBeenCalledTimes(1))
    expect(screen.queryByText('Unsaved changes')).toBeNull()
  })

  it('reports a load failure', async () => {
    vi.mocked(api.getDeadMansSwitch).mockRejectedValue(new Error('offline'))
    render(GlobalDeadMansSwitch)
    expect((await screen.findByRole('alert')).textContent).toContain('offline')
  })
})

describe('JobDeadMansSwitch', () => {
  /** The value its collapsed summary row shows and describes itself with (#886). */
  const summaryValue = () => {
    const summary = screen.getByTestId('job-dms').querySelector('summary')
    return document.getElementById(summary.getAttribute('aria-describedby'))?.textContent.trim()
  }

  it('summarises the switch on its collapsed row (#886)', async () => {
    const first = render(JobDeadMansSwitch, { jobId: null })
    expect(summaryValue()).toBe('Not set')
    first.unmount()
    vi.mocked(api.getJobDeadMansSwitch).mockResolvedValue({ ...on, job_id: 7 })
    render(JobDeadMansSwitch, { jobId: 7 })
    await waitFor(() => expect(summaryValue()).toBe('On'))
    expect(screen.getByTestId('job-dms').open).toBe(false)
  })

  it('asks for the Job to be saved first', () => {
    render(JobDeadMansSwitch, { jobId: null })
    expect(screen.getByText(/Save the Job first/)).toBeTruthy()
    expect(api.getJobDeadMansSwitch).not.toHaveBeenCalled()
  })

  it('creates, tests and removes a Job switch', async () => {
    vi.mocked(api.getJobDeadMansSwitch).mockResolvedValue({ ...off, job_id: 7 })
    vi.mocked(api.updateJobDeadMansSwitch).mockResolvedValue({ ...on, job_id: 7, partial_healthy: true, last_status: '' })
    vi.mocked(api.testJobDeadMansSwitch).mockResolvedValue({ ok: true, sent: true, status_code: 200, latency_ms: 12 })
    vi.mocked(api.deleteJobDeadMansSwitch).mockResolvedValue({ deleted: true })
    render(JobDeadMansSwitch, { jobId: 7 })
    const url = await screen.findByLabelText('Push URL')
    await fireEvent.input(url, { target: { value: 'https://hc-ping.com/5bf66975-d4c7-4bf5-bcc8-b8d8a82ea278' } })
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Treat Partial Backup as healthy' }))
    await fireEvent.click(screen.getByRole('button', { name: 'Save Dead Man’s Switch' }))
    await waitFor(() => expect(api.updateJobDeadMansSwitch).toHaveBeenCalledWith(7, {
      enabled: true, mode: 'healthchecks', push_url: 'https://hc-ping.com/5bf66975-d4c7-4bf5-bcc8-b8d8a82ea278', partial_healthy: true,
    }))
    expect(await screen.findByText('Dead Man’s Switch saved.')).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: 'Send Test Ping' }))
    expect(api.testJobDeadMansSwitch).toHaveBeenCalledWith(7, { mode: 'healthchecks', push_url: MARKER })
    expect((await screen.findByText(/Test ping delivered/)).textContent).toContain('HTTP 200 in 12 ms')
    await fireEvent.click(screen.getByRole('button', { name: 'Remove' }))
    await waitFor(() => expect(api.deleteJobDeadMansSwitch).toHaveBeenCalledWith(7))
    expect(await screen.findByText('Dead Man’s Switch removed.')).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Remove' })).toBeNull()
  })

  it('reports save, test and load errors', async () => {
    vi.mocked(api.getJobDeadMansSwitch).mockResolvedValue({ ...on, job_id: 7 })
    vi.mocked(api.updateJobDeadMansSwitch).mockRejectedValue(new Error('push URL is required'))
    vi.mocked(api.testJobDeadMansSwitch).mockRejectedValue(Object.assign(new Error('Test ping failed: timeout'), { ping: { status_code: 0, latency_ms: 10000 } }))
    vi.mocked(api.deleteJobDeadMansSwitch).mockRejectedValue(new Error('gone'))
    render(JobDeadMansSwitch, { jobId: 7 })
    await fireEvent.click(await screen.findByRole('button', { name: 'Save Dead Man’s Switch' }))
    expect((await screen.findByRole('alert')).textContent).toContain('push URL is required')
    await fireEvent.click(screen.getByRole('button', { name: 'Send Test Ping' }))
    expect((await screen.findByRole('alert')).textContent).toContain('No HTTP answer after 10000 ms')
    await fireEvent.click(screen.getByRole('button', { name: 'Remove' }))
    expect((await screen.findByRole('alert')).textContent).toContain('gone')
  })

  it('reports a load failure', async () => {
    vi.mocked(api.getJobDeadMansSwitch).mockRejectedValue(new Error('job not found'))
    render(JobDeadMansSwitch, { jobId: 9 })
    expect((await screen.findByRole('alert')).textContent).toContain('job not found')
  })
})
