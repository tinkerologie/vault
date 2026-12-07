import { render, screen, fireEvent, waitFor, within } from '@testing-library/svelte'
import { describe, it, expect, vi, beforeEach } from 'vitest'

vi.mock('../../lib/api.js', () => ({
  api: {
    browse: vi.fn(),
    browseFiles: vi.fn(),
  },
}))

import { api } from '../../lib/api.js'
import DiscoveryStep from './DiscoveryStep.svelte'

const detectedResult = {
  detected: true,
  sources: [
    {
      source_kind: 'appdata.backup',
      config_path: '/boot/config/plugins/appdata.backup/config.json',
      readable: true,
      schedules: [
        {
          schedule_key: 'main',
          label: 'Main schedule',
          source_root: '/mnt/user/appdatabackups',
          accessible: true,
        },
      ],
      warnings: [{ code: 'info', severity: 'warning', message: 'Extra folder outside array' }],
    },
  ],
}

const unfinishedSession = {
  id: 12,
  source_kind: 'appdata.backup',
  config_path: '/boot/config/plugins/appdata.backup/config.json',
  status: 'needs_attention',
  needs_attention: true,
  summary: { schedule_count: 1, set_count: 3, artifact_count: 9 },
}

const completedSession = {
  id: 5,
  source_kind: 'appdata.backup',
  config_path: '/boot/config/plugins/appdata.backup/config.json',
  status: 'completed',
  needs_attention: false,
  summary: { schedule_count: 1, set_count: 2, artifact_count: 6 },
}

describe('DiscoveryStep', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('highlights auto-detected source with one primary Scan button and collapses custom location by default', async () => {
    const onDiscoverAuto = vi.fn()
    const { container } = render(DiscoveryStep, {
      props: {
        detectResult: detectedResult,
        sessions: [],
        busy: false,
        onDiscoverAuto,
      },
    })

    expect(screen.getByText('appdata.backup')).toBeTruthy()
    expect(screen.getByText('/boot/config/plugins/appdata.backup/config.json')).toBeTruthy()
    expect(screen.getByText('Main schedule:')).toBeTruthy()
    expect(screen.getByText('Extra folder outside array')).toBeTruthy()

    const scanBtn = screen.getByRole('button', { name: /^Scan$/i })
    await fireEvent.click(scanBtn)
    expect(onDiscoverAuto).toHaveBeenCalledTimes(1)

    // Custom location disclosure is collapsed by default when auto-detected
    const customToggle = screen.getByRole('button', { name: /Use a different location/i })
    expect(customToggle.getAttribute('aria-expanded')).toBe('false')
    expect(screen.queryByRole('button', { name: /Scan Custom Location/i })).toBeNull()

    // No resume banner or past migrations when sessions is empty
    expect(screen.queryByRole('button', { name: /^Resume$/i })).toBeNull()
    expect(screen.queryByRole('button', { name: /Past migrations/i })).toBeNull()

    // Zero occurrences of "Legacy" or "Production Job"
    expect(container.textContent).not.toMatch(/legacy/i)
    expect(container.textContent).not.toMatch(/production job/i)
  })

  it('expands custom location automatically when nothing is detected and supports preset dropdowns', async () => {
    const onDiscoverManual = vi.fn()
    const { container } = render(DiscoveryStep, {
      props: {
        detectResult: { detected: false, sources: [] },
        sessions: [],
        busy: false,
        onDiscoverManual,
      },
    })

    const customToggle = screen.getByRole('button', { name: /Use a different location/i })
    expect(customToggle.getAttribute('aria-expanded')).toBe('true')

    // Validation when both are empty
    await fireEvent.click(screen.getByRole('button', { name: /Scan Custom Location/i }))
    expect(screen.getByRole('alert').textContent).toMatch(/config\.json/i)
    expect(onDiscoverManual).not.toHaveBeenCalled()

    // Pick preset from config dropdown and backup folder dropdown
    const configSelect = screen.getByLabelText(/Config file preset/i)
    await fireEvent.change(configSelect, {
      target: { value: '/boot/config/plugins/appdata.backup.beta/config.json' },
    })

    const folderSelect = screen.getByLabelText(/Backup folder preset/i)
    await fireEvent.change(folderSelect, {
      target: { value: '/mnt/user/backups/appdata' },
    })

    await fireEvent.click(screen.getByRole('button', { name: /Scan Custom Location/i }))
    expect(onDiscoverManual).toHaveBeenCalledWith({
      config_path: '/boot/config/plugins/appdata.backup.beta/config.json',
      source_path: '/mnt/user/backups/appdata',
    })

    expect(container.textContent).not.toMatch(/legacy/i)
  })

  it('supports native FileBrowser and PathBrowser modals inside Use a different location', async () => {
    api.browseFiles
      .mockResolvedValueOnce({
        path: '',
        entries: [{ name: 'boot', path: '/boot', is_dir: true }],
      })
      .mockResolvedValueOnce({
        path: '/boot/recovered',
        entries: [{ name: 'config.json', path: '/boot/recovered/config.json', is_dir: false }],
      })
    api.browse
      .mockResolvedValueOnce({
        path: '',
        entries: [{ name: 'mnt', path: '/mnt', is_dir: true }],
      })
      .mockResolvedValueOnce({
        path: '/mnt/user/custom-ab',
        entries: [],
      })

    const onDiscoverManual = vi.fn()
    render(DiscoveryStep, {
      props: {
        detectResult: detectedResult,
        sessions: [],
        busy: false,
        onDiscoverManual,
      },
    })

    // Expand "Use a different location"
    await fireEvent.click(screen.getByRole('button', { name: /Use a different location/i }))

    // Browse for config.json via FileBrowser
    await fireEvent.click(screen.getByRole('button', { name: /Browse config file/i }))
    const fileDialog = await screen.findByRole('dialog')
    await waitFor(() => expect(within(fileDialog).getByText('boot')).toBeTruthy())
    await fireEvent.click(within(fileDialog).getByText('boot'))
    await waitFor(() => expect(within(fileDialog).getByText('config.json')).toBeTruthy())
    await fireEvent.click(within(fileDialog).getByText('config.json'))

    await waitFor(() => {
      expect(screen.getByLabelText(/Config file path/i).value).toBe('/boot/recovered/config.json')
    })
    // Non-preset path selects "Custom path…" in preset dropdown
    expect(screen.getByLabelText(/Config file preset/i).value).toBe('__custom__')

    // Browse for backup folder via PathBrowser
    await fireEvent.click(screen.getByRole('button', { name: /Browse directories/i }))
    await waitFor(() => expect(screen.getByText('mnt')).toBeTruthy())
    await fireEvent.click(screen.getByText('mnt'))
    await waitFor(() => expect(screen.getByText('/mnt/user/custom-ab')).toBeTruthy())
    await fireEvent.click(screen.getByRole('button', { name: /Select This Path/i }))

    await waitFor(() => {
      expect(screen.getByLabelText(/Backup folder path/i).value).toBe('/mnt/user/custom-ab')
    })
    expect(screen.getByLabelText(/Backup folder preset/i).value).toBe('__custom__')

    await fireEvent.click(screen.getByRole('button', { name: /Scan Custom Location/i }))
    expect(onDiscoverManual).toHaveBeenCalledWith({
      config_path: '/boot/recovered/config.json',
      source_path: '/mnt/user/custom-ab',
    })
  })

  it('shows compact resume banner only for unfinished sessions with Resume and Start Fresh actions', async () => {
    const onResumeSession = vi.fn()
    const { container } = render(DiscoveryStep, {
      props: {
        detectResult: detectedResult,
        sessions: [unfinishedSession, completedSession],
        busy: false,
        onResumeSession,
      },
    })

    // Compact banner is visible for unfinished session #12
    expect(screen.getByText(/Session #12/)).toBeTruthy()
    expect(screen.getByText(/Needs attention/)).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: /^Resume$/i }))
    expect(onResumeSession).toHaveBeenCalledWith(12)

    // Start Fresh dismisses the compact banner
    await fireEvent.click(screen.getByRole('button', { name: /Start Fresh/i }))
    expect(screen.queryByRole('button', { name: /^Resume$/i })).toBeNull()

    // Completed session is tucked behind "Past migrations" disclosure
    const pastToggle = screen.getByRole('button', { name: /Past migrations \(1\)/i })
    expect(pastToggle.getAttribute('aria-expanded')).toBe('false')
    expect(screen.queryByText(/Session #5/)).toBeNull()

    await fireEvent.click(pastToggle)
    expect(pastToggle.getAttribute('aria-expanded')).toBe('true')
    expect(screen.getByText(/Session #5/)).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: /Open/i }))
    expect(onResumeSession).toHaveBeenCalledWith(5)

    expect(container.textContent).not.toMatch(/legacy/i)
  })

  it('hides the compact resume banner when all sessions are completed', () => {
    render(DiscoveryStep, {
      props: {
        detectResult: detectedResult,
        sessions: [completedSession],
        busy: false,
      },
    })

    expect(screen.queryByRole('button', { name: /^Resume$/i })).toBeNull()
    expect(screen.queryByRole('button', { name: /Start Fresh/i })).toBeNull()
    expect(screen.getByRole('button', { name: /Past migrations \(1\)/i })).toBeTruthy()
  })

  it('allows switching between multiple unfinished sessions and selecting Custom path in dropdowns', async () => {
    const onResumeSession = vi.fn()
    const secondUnfinished = {
      id: 19,
      source_kind: 'manual',
      status: 'discovered',
      needs_attention: false,
      summary: { schedule_count: 1, set_count: 1, artifact_count: 1 },
    }

    render(DiscoveryStep, {
      props: {
        detectResult: { detected: false, sources: [] },
        sessions: [unfinishedSession, secondUnfinished],
        busy: false,
        onResumeSession,
      },
    })

    const switcher = screen.getByLabelText(/Select unfinished migration session/i)
    await fireEvent.change(switcher, { target: { value: '19' } })
    await fireEvent.click(screen.getByRole('button', { name: /^Resume$/i }))
    expect(onResumeSession).toHaveBeenCalledWith(19)

    // Selecting "Custom path…" in both dropdowns keeps them on custom mode
    const configSelect = screen.getByLabelText(/Config file preset/i)
    await fireEvent.change(configSelect, { target: { value: '__custom__' } })
    expect(configSelect.value).toBe('__custom__')

    const folderSelect = screen.getByLabelText(/Backup folder preset/i)
    await fireEvent.change(folderSelect, { target: { value: '__custom__' } })
    expect(folderSelect.value).toBe('__custom__')
  })
})
