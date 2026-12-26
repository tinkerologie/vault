import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import Settings from './Settings.svelte'
import { navigate, getRoute } from '../lib/router.svelte.js'
import { api } from '../lib/api.js'

// Every Settings section with its own Save reports unsaved edits against its
// last saved value, and leaving the page asks first (#719).

vi.mock('../lib/api.js', () => ({
  isReplicaMode: () => false,
  api: {
    health: vi.fn(async () => ({ version: 'test' })),
    getSettings: vi.fn(async () => ({ replication_enabled: 'false', retry_max_default: '2' })),
    updateSettings: vi.fn(async (patch) => ({ replication_enabled: 'false', retry_max_default: '2', ...patch })),
    getEncryptionStatus: vi.fn(async () => null),
    getStagingInfo: vi.fn(async () => null),
    getDatabaseInfo: vi.fn(async () => null),
    getAPIKeyStatus: vi.fn(async () => null),
    getChangelog: vi.fn(async () => []),
    getLatestRelease: vi.fn(async () => null),
    getAppdataPath: vi.fn(async () => null),
    setAppdataPath: vi.fn(async (path) => ({ path: path || '/mnt/user/appdata' })),
    getRuntime: vi.fn(async () => null),
    listAssistantKeys: vi.fn(async () => []),
    listNotificationChannels: vi.fn(async () => []),
    getNotificationEvents: vi.fn(async () => ({ events: [], providers: [] })),
  },
}))

async function openSettings() {
  await navigate('/settings/engine')
  render(Settings)
  return screen.findByRole('spinbutton', { name: 'Max retries' })
}

describe('Settings unsaved changes', () => {
  it('is clean after loading, even once the retry delays editor fills its default', async () => {
    await openSettings()
    await new Promise((r) => setTimeout(r, 0))
    expect(screen.queryByText('Unsaved changes')).toBeNull()
    await navigate('/logs')
    expect(getRoute()).toBe('/logs')
  })

  it('asks before leaving with an unsaved Retry Policy and stays on Keep editing', async () => {
    const max = await openSettings()
    await fireEvent.input(max, { target: { value: '5' } })
    expect(await screen.findByText('Unsaved changes')).toBeTruthy()

    const leaving = navigate('/logs')
    const dialog = await screen.findByRole('dialog', { name: 'Discard changes?' })
    expect(dialog.textContent).toContain('Unsaved changes in Retry Policy will be lost.')
    await fireEvent.click(screen.getByRole('button', { name: 'Keep editing' }))
    await leaving
    expect(getRoute()).toBe('/settings')

    // Switching Settings tabs keeps the edit, so it doesn't ask.
    await navigate('/settings/notifications')
    expect(screen.queryByRole('dialog', { name: 'Discard changes?' })).toBeNull()
    expect(await screen.findByRole('heading', { name: 'Notification Channels' })).toBeTruthy()
    const again = navigate('/logs')
    const dialog2 = await screen.findByRole('dialog', { name: 'Discard changes?' })
    expect(dialog2.textContent).toContain('Retry Policy')
    await fireEvent.click(screen.getByRole('button', { name: 'Discard' }))
    await again
    expect(getRoute()).toBe('/logs')
  })

  it('asks before leaving with an edited Notification Channel', async () => {
    const channel = { id: 2, name: 'Ops', type: 'discord', enabled: true, builtin: false, events: [], min_anomaly_severity: '', config: {}, credentials_locked: false, warnings: [], job_count: 0, last_sent_at: null, last_error: '', last_error_at: null }
    api.listNotificationChannels.mockResolvedValueOnce([channel])
    await navigate('/settings/notifications')
    render(Settings)
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit Ops' }))
    const editor = await screen.findByRole('dialog', { name: 'Edit Ops' })
    await fireEvent.input(within(editor).getByLabelText('Name'), { target: { value: 'Renamed' } })
    const leaving = navigate('/logs')
    const dialog = await screen.findByRole('dialog', { name: 'Discard changes?' })
    expect(dialog.textContent).toContain('Unsaved changes in Notification Channel will be lost.')
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Discard' }))
    await leaving
    expect(getRoute()).toBe('/logs')
  })

  it('clears a section once it saves', async () => {
    const max = await openSettings()
    await fireEvent.input(max, { target: { value: '4' } })
    expect(await screen.findByText('Unsaved changes')).toBeTruthy()
    await fireEvent.click(screen.getByRole('button', { name: 'Save Retry Policy' }))
    await waitFor(() => expect(screen.queryByText('Unsaved changes')).toBeNull())
    expect(api.updateSettings).toHaveBeenCalledWith(expect.objectContaining({ retry_max_default: '4' }))
    await navigate('/logs')
    expect(getRoute()).toBe('/logs')
  })

  describe('edits made while a save is in flight (#718)', () => {
    /** Holds the next updateSettings reply until the returned function is called. */
    function holdNextSave() {
      let release = () => {}
      vi.mocked(api.updateSettings).mockImplementationOnce((patch) => new Promise((resolve) => {
        release = () => resolve({ replication_enabled: 'false', retry_max_default: '2', ...patch })
      }))
      return () => release()
    }

    it('keeps History Retention unsaved when changed while it saves', async () => {
      await openSettings()
      await navigate('/settings/general')
      const retention = /** @type {HTMLSelectElement} */ (await screen.findByRole('combobox', { name: 'History Retention' }))
      await fireEvent.change(retention, { target: { value: '30' } })
      const release = holdNextSave()
      const save = /** @type {HTMLButtonElement} */ (retention.parentElement?.querySelector('button'))
      await fireEvent.click(save)
      await fireEvent.change(retention, { target: { value: '90' } })
      release()
      await waitFor(() => expect(save.disabled).toBe(false))
      expect(api.updateSettings).toHaveBeenLastCalledWith({ history_retention_days: '30' })
      expect(retention.value).toBe('90')
      expect(screen.getByText('Unsaved changes')).toBeTruthy()
    })

    it('records the default as saved when Appdata Path is reset while the user types', async () => {
      await openSettings()
      await navigate('/settings/general')
      const path = /** @type {HTMLInputElement} */ (await screen.findByRole('textbox', { name: 'Path' }))
      await fireEvent.input(path, { target: { value: '/mnt/user/old' } })
      const section = /** @type {HTMLElement} */ (screen.getByRole('heading', { name: /Docker Appdata Path/ }).closest('section, .bg-surface-2, div[class*="rounded"]'))
      await fireEvent.click(within(section).getByRole('button', { name: 'Apply' }))
      await waitFor(() => expect(api.setAppdataPath).toHaveBeenLastCalledWith('/mnt/user/old'))
      await waitFor(() => expect(screen.queryByText('Unsaved changes')).toBeNull())

      let release = () => {}
      vi.mocked(api.setAppdataPath).mockImplementationOnce(() => new Promise((resolve) => { release = () => resolve({ path: '/mnt/user/appdata' }) }))
      await fireEvent.click(screen.getByRole('button', { name: /Reset to default/ }))
      await fireEvent.input(path, { target: { value: '/mnt/user/new' } })
      release()
      await waitFor(() => expect(api.setAppdataPath).toHaveBeenLastCalledWith(''))
      await waitFor(() => expect(screen.getByText('Unsaved changes')).toBeTruthy())
      // The server now holds the default, not the old path.
      await fireEvent.input(path, { target: { value: '/mnt/user/old' } })
      await waitFor(() => expect(screen.getByText('Unsaved changes')).toBeTruthy())
      await fireEvent.input(path, { target: { value: '/mnt/user/appdata' } })
      await waitFor(() => expect(screen.queryByText('Unsaved changes')).toBeNull())
    })

    it('keeps a Retry Policy edit made while it saves instead of the server value', async () => {
      const max = /** @type {HTMLInputElement} */ (await openSettings())
      await fireEvent.input(max, { target: { value: '4' } })
      const release = holdNextSave()
      await fireEvent.click(screen.getByRole('button', { name: 'Save Retry Policy' }))
      await fireEvent.input(max, { target: { value: '6' } })
      release()
      await waitFor(() => expect(api.updateSettings).toHaveBeenLastCalledWith(expect.objectContaining({ retry_max_default: '4' })))
      await new Promise((r) => setTimeout(r, 0))
      expect(max.value).toBe('6')
      expect(screen.getByText('Unsaved changes')).toBeTruthy()
    })

    it('marks the General tab with an unsaved indicator when a General section is edited', async () => {
      await openSettings()
      await navigate('/settings/general')
      const generalTab = screen.getByRole('tab', { name: /General/ })
      const path = await screen.findByRole('textbox', { name: 'Path' })
      await fireEvent.input(path, { target: { value: '/mnt/user/custom-appdata' } })
      await waitFor(() => {
        expect(within(generalTab).getByLabelText('Unsaved changes')).toBeTruthy()
      })
    })
  })
})
