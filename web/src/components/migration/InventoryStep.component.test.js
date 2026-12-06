import { render, screen, fireEvent, waitFor } from '@testing-library/svelte'
import { describe, it, expect, vi, beforeEach } from 'vitest'

vi.mock('../../lib/api.js', () => ({
  api: {
    getMigrationArtifactContents: vi.fn(),
  },
}))

import { api } from '../../lib/api.js'
import InventoryStep from './InventoryStep.svelte'

const allStatesSession = {
  id: 42,
  source_kind: 'appdata.backup',
  config_path: '/boot/config/plugins/appdata.backup/config.json',
  status: 'needs_attention',
  needs_attention: true,
  warnings: [],
  summary: {
    schedule_count: 1,
    set_count: 1,
    sets_ok: 1,
    sets_failed: 0,
    sets_incomplete: 0,
    artifact_count: 6,
    container_archives: 5,
    templates: 0,
    flash_backups: 1,
    total_size_bytes: 6144,
    warning_count: 1,
  },
  schedules: [],
  sets: [
    {
      id: 10,
      schedule_key: 'main',
      set_name: 'ab_20261206_153052',
      set_path: '/mnt/user/appdatabackups/ab_20261206_153052',
      original_timestamp: '2026-12-06T15:30:52Z',
      set_state: 'ok',
      size_bytes: 6144,
      available: true,
      warnings: [],
      artifacts: [
        {
          id: 1,
          set_id: 10,
          artifact_name: 'unchecked.tar.gz',
          artifact_type: 'container_archive',
          container_name: 'unchecked',
          compression: 'gzip',
          size_bytes: 1024,
          integrity_status: 'unchecked',
          available: true,
          supported: true,
          warnings: [],
        },
        {
          id: 2,
          set_id: 10,
          artifact_name: 'checking.tar.gz',
          artifact_type: 'container_archive',
          container_name: 'checking',
          compression: 'gzip',
          size_bytes: 1024,
          integrity_status: 'checking',
          available: true,
          supported: true,
          warnings: [],
        },
        {
          id: 3,
          set_id: 10,
          artifact_name: 'verified.tar.zst',
          artifact_type: 'container_archive',
          container_name: 'verified',
          compression: 'zstd',
          size_bytes: 1024,
          integrity_status: 'verified',
          available: true,
          supported: true,
          warnings: [],
        },
        {
          id: 4,
          set_id: 10,
          artifact_name: 'unverified.tar',
          artifact_type: 'container_archive',
          container_name: 'unverified',
          compression: 'none',
          size_bytes: 1024,
          integrity_status: 'unverified',
          available: true,
          supported: true,
          warnings: [],
        },
        {
          id: 5,
          set_id: 10,
          artifact_name: 'corrupt.tar.gz',
          artifact_type: 'container_archive',
          container_name: 'corrupt',
          compression: 'gzip',
          size_bytes: 1024,
          integrity_status: 'failed',
          integrity_error: 'SHA-256 checksum mismatch against checksums.sha256.',
          available: true,
          supported: true,
          warnings: [],
        },
        {
          id: 6,
          set_id: 10,
          artifact_name: 'tower-flash-backup-20261206.zip',
          artifact_type: 'flash_backup',
          compression: 'zip',
          size_bytes: 1024,
          integrity_status: 'unavailable',
          integrity_error: 'Source file is missing from the backup set.',
          available: false,
          supported: true,
          warnings: [],
        },
      ],
    },
  ],
}

describe('InventoryStep verification & archive browsing', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('renders all six artifact integrity states with explicit text labels and errors', () => {
    render(InventoryStep, { props: { session: allStatesSession } })

    expect(screen.getByText('Unchecked')).toBeTruthy()
    expect(screen.getByText('Checking')).toBeTruthy()
    expect(screen.getByText('Verified')).toBeTruthy()
    expect(screen.getByText('Unverified')).toBeTruthy()
    expect(screen.getByText('Failed')).toBeTruthy()
    expect(screen.getByText('Unavailable')).toBeTruthy()

    expect(screen.getByText('SHA-256 checksum mismatch against checksums.sha256.')).toBeTruthy()
    expect(screen.getByText('Source file is missing from the backup set.')).toBeTruthy()
  })

  it('triggers Verify All, Verify Set, shows progress bar, and cancels verification', async () => {
    const onVerify = vi.fn()
    const onCancel = vi.fn()

    const { rerender } = render(InventoryStep, {
      props: {
        session: allStatesSession,
        verifying: false,
        verifyProgress: null,
        onVerify,
        onCancel,
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: /Verify All/i }))
    expect(onVerify).toHaveBeenCalledWith(42, { background: true })

    await fireEvent.click(screen.getByRole('button', { name: /Verify set ab_20261206_153052/i }))
    expect(onVerify).toHaveBeenCalledWith(42, { set_ids: [10], background: true })

    await rerender({
      session: allStatesSession,
      verifying: true,
      verifyProgress: {
        status: 'running',
        total: 6,
        completed: 3,
        verified: 2,
        unverified: 1,
        failed: 0,
        unavailable: 0,
        current_item: 'verified.tar.zst',
        percent: 50,
      },
      onVerify,
      onCancel,
    })

    const bar = screen.getByRole('progressbar', { name: /Archive verification progress/i })
    expect(bar.getAttribute('aria-valuenow')).toBe('50')
    expect(screen.getByText(/3 \/ 6 \(50%\)/)).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: /Cancel Verification/i }))
    expect(onCancel).toHaveBeenCalledWith(42)
  })

  it('opens ArchiveBrowserModal, filters entries, shows hostile archive error, and closes on Escape', async () => {
    api.getMigrationArtifactContents
      .mockResolvedValueOnce({
        session_id: 42,
        artifact_id: 3,
        artifact_name: 'verified.tar.zst',
        artifact_type: 'container_archive',
        compression: 'zstd',
        total_entries: 2,
        offset: 0,
        limit: 100,
        truncated: false,
        entries: [
          {
            path: 'mnt/user/appdata/verified/config.yml',
            original_path: '/mnt/user/appdata/verified/config.yml',
            had_leading_slash: true,
            type: 'file',
            size: 512,
            mode: '-rw-r--r--',
            mod_time: '2026-12-06T15:30:52Z',
          },
        ],
      })
      .mockRejectedValueOnce(new Error('archive failed safety validation: path traversal segment'))

    render(InventoryStep, { props: { session: allStatesSession } })

    const browseBtn = screen.getByRole('button', { name: /Browse contents of verified\.tar\.zst/i })
    await fireEvent.click(browseBtn)

    await waitFor(() => {
      expect(screen.getByRole('dialog')).toBeTruthy()
      expect(screen.getByText('mnt/user/appdata/verified/config.yml')).toBeTruthy()
      expect(screen.getByText('leading / normalized')).toBeTruthy()
    })

    // Trigger filter -> returns hostile error banner.
    const filterInput = screen.getByLabelText(/Filter by path prefix/i)
    await fireEvent.input(filterInput, { target: { value: 'mnt/user' } })
    await fireEvent.click(screen.getByRole('button', { name: /^Filter$/i }))

    await waitFor(() => {
      expect(screen.getByRole('alert').textContent).toContain('path traversal segment')
    })

    // Pressing Escape (native dialog cancel event) closes the modal.
    const dialog = screen.getByRole('dialog')
    dialog.dispatchEvent(new Event('cancel', { cancelable: true }))
    await waitFor(() => {
      expect(screen.queryByRole('dialog')).toBeNull()
    })
  })
})
