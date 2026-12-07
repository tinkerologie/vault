import { render, screen, fireEvent } from '@testing-library/svelte'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import InventoryStep from './InventoryStep.svelte'

const allStatesSession = {
  id: 42,
  source_kind: 'appdata.backup',
  config_path: '/boot/config/plugins/appdata.backup/config.json',
  status: 'needs_attention',
  needs_attention: true,
  warnings: [
    {
      code: 'hook_scripts_present',
      severity: 'info',
      message: 'Main schedule defines 1 custom hook script slot; scripts are not executed.',
    },
  ],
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
  schedules: [
    {
      id: 1,
      schedule_key: 'main',
      label: 'Main schedule',
      source_root: '/mnt/user/appdatabackups',
      settings_summary: {
        backup_method: 'oneAfterTheOther',
        compression: 'yesMulticore',
        frequency: 'weekly',
        configured_hook_slots: ['preRunScript'],
      },
    },
  ],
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

describe('InventoryStep (Step 2: Scan & Verify)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('renders schedules, warnings, all six integrity states, and zero per-artifact browse/restore buttons', () => {
    const { container } = render(InventoryStep, { props: { session: allStatesSession } })

    expect(screen.getByText('Main schedule')).toBeTruthy()
    expect(screen.getByText(/Discovery Warnings \(1\)/)).toBeTruthy()

    expect(screen.getByText('Unchecked')).toBeTruthy()
    expect(screen.getByText('Checking')).toBeTruthy()
    expect(screen.getByText('Verified')).toBeTruthy()
    expect(screen.getByText('Unverified')).toBeTruthy()
    expect(screen.getByText('Failed')).toBeTruthy()
    expect(screen.getByText('Unavailable')).toBeTruthy()

    expect(screen.getByText('SHA-256 checksum mismatch against checksums.sha256.')).toBeTruthy()
    expect(screen.getByText('Source file is missing from the backup set.')).toBeTruthy()

    // Per-artifact browse/restore buttons must be removed from Step 2.
    expect(screen.queryByRole('button', { name: /Browse Contents/i })).toBeNull()
    expect(screen.queryByRole('button', { name: /Restore to Alternate/i })).toBeNull()
    expect(screen.queryByRole('button', { name: /Export to Alternate/i })).toBeNull()
    expect(screen.queryByRole('button', { name: /In-Place Restore/i })).toBeNull()

    // Copy scrub: zero occurrences of "Legacy" or "Production Job".
    expect(container.textContent).not.toMatch(/\blegacy\b/i)
    expect(container.textContent).not.toMatch(/production job/i)
  })

  it('triggers Verify All, Verify Set, shows progress bar, and cancels verification', async () => {
    const onVerify = vi.fn()
    const onCancel = vi.fn()

    const { rerender, container } = render(InventoryStep, {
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
    expect(container.textContent).not.toMatch(/\blegacy\b/i)

    await fireEvent.click(screen.getByRole('button', { name: /Cancel Verification/i }))
    expect(onCancel).toHaveBeenCalledWith(42)
  })

  it('wires Back, Refresh Inventory, and Continue to Import callbacks', async () => {
    const onBack = vi.fn()
    const onRefresh = vi.fn()
    const onContinue = vi.fn()

    render(InventoryStep, {
      props: {
        session: allStatesSession,
        onBack,
        onRefresh,
        onContinue,
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: /Back/i }))
    expect(onBack).toHaveBeenCalledTimes(1)

    await fireEvent.click(screen.getByRole('button', { name: /Refresh Inventory/i }))
    expect(onRefresh).toHaveBeenCalledWith(42)

    await fireEvent.click(screen.getByRole('button', { name: /Continue to Import/i }))
    expect(onContinue).toHaveBeenCalledTimes(1)
  })
})
