// Settings → Security: Server Key and encryption warnings show an icon as well
// as colour, so they never rely on colour alone (Status Speaks Twice, #930).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
import Settings from './Settings.svelte'
import { navigate } from '../lib/router.svelte.js'
import { api, isReplicaMode } from '../lib/api.js'

vi.mock('../lib/api.js', () => ({
  isReplicaMode: vi.fn(() => false),
  api: {
    health: vi.fn(async () => ({ version: 'test' })),
    getSettings: vi.fn(async () => ({ replication_enabled: 'false', retry_max_default: '2' })),
    updateSettings: vi.fn(async (patch) => ({ ...patch })),
    getEncryptionStatus: vi.fn(async () => ({ encryption_enabled: false })),
    getStagingInfo: vi.fn(async () => null),
    getDatabaseInfo: vi.fn(async () => null),
    getAPIKeyStatus: vi.fn(async () => null),
    getChangelog: vi.fn(async () => []),
    getLatestRelease: vi.fn(async () => null),
    getAppdataPath: vi.fn(async () => null),
    getRuntime: vi.fn(async () => null),
    listAssistantKeys: vi.fn(async () => []),
  },
}))

/** The notice element that holds `text`, with its decorative icon. */
function noticeFor(text) {
  const el = screen.getByText(text).closest('[data-inline-notice]')
  expect(el, `notice for "${text}"`).toBeTruthy()
  return el
}

function expectDecorativeIcon(el) {
  const svg = el.querySelector('svg')
  expect(svg).toBeTruthy()
  expect(svg.getAttribute('aria-hidden')).toBe('true')
}

const STORAGE_WARNING = 'Anyone with this file and access to your backup storage can read your deduplicated backups.'
const ONLY_WAY_WARNING = 'No Backup Passphrase is set, so this file is the only way to open your deduplicated backups if this server is lost.'
const OLD_PASSPHRASE_NOTE = 'Existing encrypted backups will still require the old passphrase to restore.'

describe('Settings Server Key and encryption warnings', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    vi.mocked(isReplicaMode).mockReturnValue(false)
  })

  it('shows both Server Key warnings with an aria-hidden icon and their tone', async () => {
    vi.mocked(api.getEncryptionStatus).mockResolvedValue({ encryption_enabled: false })
    await navigate('/settings/security')
    render(Settings)
    await screen.findByText(STORAGE_WARNING)

    const storage = noticeFor(STORAGE_WARNING)
    expectDecorativeIcon(storage)
    expect(storage.className).toMatch(/\btext-warning\b/)

    const onlyWay = noticeFor(ONLY_WAY_WARNING)
    expectDecorativeIcon(onlyWay)
    expect(onlyWay.className).toMatch(/\btext-danger\b/)
  })

  it('drops the only-way warning once a Backup Passphrase is set', async () => {
    vi.mocked(api.getEncryptionStatus).mockResolvedValue({ encryption_enabled: true })
    await navigate('/settings/security')
    render(Settings)
    await screen.findByText(STORAGE_WARNING)
    expectDecorativeIcon(noticeFor(STORAGE_WARNING))
    expect(screen.queryByText(ONLY_WAY_WARNING)).toBeNull()
  })

  it('shows the old-passphrase note with an aria-hidden icon when changing the passphrase', async () => {
    vi.mocked(api.getEncryptionStatus).mockResolvedValue({ encryption_enabled: true })
    await navigate('/settings/security')
    render(Settings)
    await fireEvent.click(await screen.findByRole('button', { name: 'Change' }))

    const note = noticeFor(OLD_PASSPHRASE_NOTE)
    expectDecorativeIcon(note)
    expect(note.className).toMatch(/\btext-warning\b/)
  })

  it('offers the diagnostics bundle on a server but not on a replica (#1057)', async () => {
    for (const replica of [false, true]) {
      vi.mocked(isReplicaMode).mockReturnValue(replica)
      await navigate('/settings/system')
      const { unmount } = render(Settings)
      await screen.findByRole('heading', { name: /About/ })
      expect(screen.queryAllByRole('button', { name: /Download diagnostics/i })).toHaveLength(replica ? 0 : 1)
      unmount()
    }
  })
})
