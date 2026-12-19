// Settings: every section says how it saves (#935). A section is either
// explicitly saved (a Save or Apply button plus the unsaved-changes note the
// leave guard reads) or labelled "Saved automatically" beside its heading.
// Read-only sections hold no settings.
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import Settings from './Settings.svelte'
import { navigate, getRoute } from '../lib/router.svelte.js'
import { api } from '../lib/api.js'
import AssistantKeys from '../components/AssistantKeys.svelte'
import NotificationChannels from '../components/notifications/NotificationChannels.svelte'

vi.mock('../lib/api.js', () => ({
  isReplicaMode: () => false,
  api: {
    health: vi.fn(async () => ({ status: 'ok', version: 'test' })),
    getSettings: vi.fn(async () => ({ replication_enabled: 'false', retry_max_default: '2' })),
    updateSettings: vi.fn(async (patch) => ({ replication_enabled: 'false', retry_max_default: '2', ...patch })),
    getEncryptionStatus: vi.fn(async () => ({ enabled: false })),
    getStagingInfo: vi.fn(async () => ({
      resolved_path: '/mnt/cache/.vault-stage', source: 'cache', override: '',
      disk_free_bytes: 0, disk_total_bytes: 0, cascade: [],
    })),
    getDatabaseInfo: vi.fn(async () => ({
      mode: 'hybrid',
      working_path: '/var/local/vault/vault.db',
      snapshot_path: '/mnt/cache/.vault/vault.db',
      usb_backup_enabled: true,
    })),
    setUSBBackupEnabled: vi.fn(async (enabled) => ({
      mode: 'hybrid',
      working_path: '/var/local/vault/vault.db',
      snapshot_path: '/mnt/cache/.vault/vault.db',
      usb_backup_enabled: enabled,
    })),
    getAPIKeyStatus: vi.fn(async () => ({ has_key: false })),
    getChangelog: vi.fn(async () => []),
    getLatestRelease: vi.fn(async () => null),
    getAppdataPath: vi.fn(async () => ({ path: '/mnt/user/appdata', default: '/mnt/user/appdata' })),
    getRuntime: vi.fn(async () => null),
    listIgnoredItems: vi.fn(async () => [{ item_type: 'container', item_name: 'plex' }]),
    removeIgnoredItem: vi.fn(async () => null),
    listContainers: vi.fn(async () => ({ items: [], available: false })),
    listVMs: vi.fn(async () => ({ items: [], available: false })),
    listAssistantKeys: vi.fn(async () => [{ id: 1, name: 'Claude', created_at: '2026-12-01T00:00:00Z', restore_request: false }]),
    listNotificationChannels: vi.fn(async () => [{ id: 1, name: 'Unraid', type: 'unraid', enabled: true, builtin: true }]),
    getNotificationEvents: vi.fn(async () => ({ events: [], providers: [{ type: 'unraid', label: 'Unraid' }] })),
    getDeadMansSwitch: vi.fn(async () => ({
      job_id: 0, configured: false, enabled: false, mode: 'healthchecks', push_url: '', interval: '15m',
      treat_partial_unhealthy: false, withhold_unhealthy: false, partial_healthy: false, credentials_locked: false,
      plaintext_http: false, last_ping_at: null, last_status: '', last_error: '', last_error_at: null,
      modes: ['healthchecks', 'uptime_kuma', 'generic'], intervals: ['5m', '15m', '30m', '1h', '6h', '24h'],
    })),
  },
}))

const TABS = ['general', 'engine', 'notifications', 'security', 'system', 'reference']
const CONTROLS = 'input, select, textarea, [role="switch"], button[aria-pressed]'

async function openTab(tab) {
  await navigate(`/settings/${tab}`)
  render(Settings)
  const panel = await screen.findByRole('tabpanel')
  // Let every section's loader settle.
  await waitFor(() => expect(panel.querySelector('[data-save-model]')).toBeTruthy())
  await new Promise((r) => setTimeout(r, 0))
  return panel
}

describe('Settings save models (#935)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it.each(TABS)('labels every section on the %s tab with how it saves', async (tab) => {
    const panel = await openTab(tab)

    const sections = [...panel.querySelectorAll('[data-save-model]')]
    expect(sections.length).toBeGreaterThan(0)
    // Every card on the page declares a save model.
    for (const card of panel.children) {
      if (card.matches('[data-save-model]')) continue
      expect(card.querySelector('[data-save-model]'), `section without a save model: ${card.textContent?.slice(0, 60)}`).toBeTruthy()
    }

    for (const section of sections) {
      const model = section.getAttribute('data-save-model')
      const name = section.querySelector('h2, [data-save-model-title]')?.textContent?.trim()
      expect(['auto', 'explicit', 'none'], `${name}: ${model}`).toContain(model)
      const label = section.querySelector('[data-saved-automatically]')
      const unsavedNote = section.querySelector('[role="status"][id^="unsaved-"]')
      if (model === 'auto') {
        expect(label?.textContent?.trim(), `${name} is labelled`).toBe('Saved automatically')
        expect(unsavedNote, `${name} has no unsaved note`).toBeNull()
      } else if (model === 'explicit') {
        expect(label, `${name} isn't labelled automatic`).toBeNull()
        expect(unsavedNote, `${name} reports unsaved edits`).toBeTruthy()
        const save = [...section.querySelectorAll('button')].find((b) => /^(Save|Apply|Set Passphrase)\b/.test(b.textContent?.trim() ?? ''))
        expect(save, `${name} has a Save or Apply button`).toBeTruthy()
      } else {
        expect(label, `${name} isn't labelled`).toBeNull()
        expect(section.querySelectorAll(CONTROLS).length, `${name} holds no settings`).toBe(0)
      }
    }

    // Every setting sits in a section that says how it saves.
    for (const control of panel.querySelectorAll(CONTROLS)) {
      const owner = control.closest('[data-save-model]')
      expect(owner, `control without a save model: ${control.outerHTML.slice(0, 80)}`).toBeTruthy()
      expect(owner.getAttribute('data-save-model')).not.toBe('none')
    }
  })

  it('does not call Ignored Items saved automatically: it holds no setting, only Un-ignore actions', async () => {
    const panel = await openTab('general')
    const section = panel.querySelector('#set-ignored-items')
    expect(section.getAttribute('data-save-model')).toBe('none')
    expect(section.querySelector('[data-saved-automatically]')).toBeNull()
  })

  it('places the label beside the section heading', async () => {
    const panel = await openTab('general')
    const heading = within(panel).getByRole('heading', { name: 'Protection Tracking' })
    const label = heading.parentElement.querySelector('[data-saved-automatically]')
    expect(label).toBeTruthy()
    // The label is not part of the heading's name.
    expect(heading.textContent).not.toContain('Saved automatically')
  })

  it('an instant switch saves at once and never asks before leaving', async () => {
    await openTab('general')
    const toggle = await screen.findByRole('switch', { name: 'Toggle container backup tracking' })
    await fireEvent.click(toggle)
    await waitFor(() => expect(api.updateSettings).toHaveBeenCalledWith(expect.objectContaining({ container_backup_enabled: expect.any(String) })))
    expect(screen.queryByText('Unsaved changes')).toBeNull()
    await navigate('/logs')
    expect(screen.queryByRole('dialog', { name: 'Discard changes?' })).toBeNull()
    expect(getRoute()).toBe('/logs')
  })

  it('says the drill settings link opens Disaster Recovery', async () => {
    await openTab('general')
    const link = screen.getByRole('link', { name: /Open Drill settings/ })
    expect(link.textContent).toContain('Disaster Recovery')
    expect(link.getAttribute('href')).toBe('#/recovery/drill-settings')
  })

  it('drops the label where nothing can be changed', async () => {
    const { container: remote } = render(AssistantKeys, { remote: true, notify: () => {} })
    await waitFor(() => expect(api.listAssistantKeys).toHaveBeenCalled())
    expect(remote.querySelector('section').getAttribute('data-save-model')).toBe('none')
    expect(remote.querySelector('[data-saved-automatically]')).toBeNull()

    const { container: replica } = render(NotificationChannels, { readOnly: true })
    await within(replica).findByTestId('channel-1')
    expect(replica.querySelector('[data-save-model="auto"] [data-saved-automatically]')).toBeNull()
  })
})
