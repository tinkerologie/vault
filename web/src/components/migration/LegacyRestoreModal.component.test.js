import { render, screen, fireEvent, waitFor } from '@testing-library/svelte'
import { describe, it, expect, vi, beforeEach } from 'vitest'

vi.mock('../../lib/api.js', () => ({
  api: {
    restoreMigrationArtifact: vi.fn(),
    cancelAppdataMigrationOperation: vi.fn(),
  },
}))

import { api } from '../../lib/api.js'
import LegacyRestoreModal from './LegacyRestoreModal.svelte'

const containerArtifact = {
  id: 11,
  artifact_name: 'mosquitto.tar.gz',
  artifact_type: 'container_archive',
  container_name: 'mosquitto',
  compression: 'gzip',
  integrity_status: 'verified',
  available: true,
  supported: true,
}

const vmArtifact = {
  id: 12,
  artifact_name: 'vm_meta.tgz',
  artifact_type: 'vm_metadata',
  compression: 'gzip',
  integrity_status: 'verified',
  available: true,
  supported: true,
}

const flashArtifact = {
  id: 13,
  artifact_name: 'tower-v7.4.1-boot-backup-20261206-1531.zip',
  artifact_type: 'flash_backup',
  compression: 'zip',
  integrity_status: 'unverified',
  available: true,
  supported: true,
}

const failedArtifact = {
  id: 14,
  artifact_name: 'corrupt.tar.zst',
  artifact_type: 'container_archive',
  container_name: 'corrupt',
  compression: 'zstd',
  integrity_status: 'failed',
  integrity_error: 'SHA-256 mismatch',
  available: true,
  supported: true,
}

describe('LegacyRestoreModal', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('shows container-volumes-only scope disclaimers and restores to alternate destination', async () => {
    api.restoreMigrationArtifact.mockResolvedValue({
      job_run_id: 99,
      artifact_id: 11,
      artifact_type: 'container_archive',
      destination_path: '/mnt/user/restore-staging/mosquitto',
      files_restored: 4,
      bytes_restored: 2048,
      export_only: false,
      warnings: [],
      what_was_not_restored: ['Docker container was not recreated, started, or modified.'],
    })

    const onRestored = vi.fn()
    render(LegacyRestoreModal, {
      sessionId: 7,
      artifact: containerArtifact,
      onClose: vi.fn(),
      onRestored,
    })

    expect(screen.getByText(/Container volumes only/i)).toBeTruthy()
    expect(screen.getByText(/does not recreate the Docker image/i)).toBeTruthy()

    const submitBtn = screen.getByRole('button', { name: /Restore to Alternate Location/i })
    await fireEvent.click(submitBtn)

    await waitFor(() => {
      expect(api.restoreMigrationArtifact).toHaveBeenCalledWith(7, 11, {
        destination_path: '/mnt/user/restore-staging/mosquitto',
        overwrite: false,
      })
    })

    expect(await screen.findByText(/Alternate restore completed/i)).toBeTruthy()
    expect(screen.getByText(/Restored 4 file\(s\)/i)).toBeTruthy()
    expect(screen.getByText(/History Run #99/i)).toBeTruthy()
    expect(onRestored).toHaveBeenCalledTimes(1)
  })

  it('marks VM metadata as export-only and explicitly states VMs and disks are not recovered', () => {
    render(LegacyRestoreModal, {
      sessionId: 7,
      artifact: vmArtifact,
      onClose: vi.fn(),
    })

    expect(screen.getByText('Export Only')).toBeTruthy()
    expect(screen.getByText(/VM metadata export only/i)).toBeTruthy()
    expect(screen.getByText(/Does not recover VM virtual disks/i)).toBeTruthy()
    expect(screen.getByRole('button', { name: /Export to Alternate Location/i })).toBeTruthy()
  })

  it('marks flash backup as export-only with unverified warning and no /boot replacement', async () => {
    api.restoreMigrationArtifact.mockResolvedValue({
      job_run_id: 0,
      artifact_id: 13,
      artifact_type: 'flash_backup',
      destination_path: '/mnt/user/restore-staging/flash',
      files_restored: 12,
      bytes_restored: 8192,
      export_only: true,
      unverified_warning: 'Restored without SHA-256 verification.',
      warnings: [],
      what_was_not_restored: ['Unraid USB flash drive (/boot) was not modified or replaced.'],
    })

    render(LegacyRestoreModal, {
      sessionId: 7,
      artifact: flashArtifact,
      onClose: vi.fn(),
    })

    expect(screen.getByText('Export Only')).toBeTruthy()
    expect(screen.getByText(/Flash ZIP export only/i)).toBeTruthy()
    expect(screen.getByText(/Unverified artifact/i)).toBeTruthy()

    await fireEvent.click(screen.getByRole('button', { name: /Export to Alternate Location/i }))

    expect(await screen.findByText(/Export completed/i)).toBeTruthy()
    expect(screen.getByText(/Restored without SHA-256 verification/i)).toBeTruthy()
  })

  it('validates destination paths and blocks invalid or protected paths before calling API', async () => {
    render(LegacyRestoreModal, {
      sessionId: 7,
      artifact: containerArtifact,
      onClose: vi.fn(),
    })

    const input = screen.getByLabelText(/Alternate destination path/i)
    const submitBtn = screen.getByRole('button', { name: /Restore to Alternate Location/i })

    for (const badPath of ['', 'relative/dir', '/', '/etc/vault', '/boot']) {
      await fireEvent.input(input, { target: { value: badPath } })
      await fireEvent.click(submitBtn)
      expect(api.restoreMigrationArtifact).not.toHaveBeenCalled()
    }
    expect(screen.getByRole('alert')).toBeTruthy()
  })

  it('refuses restore in UI when integrity status is failed', () => {
    render(LegacyRestoreModal, {
      sessionId: 7,
      artifact: failedArtifact,
      onClose: vi.fn(),
    })

    expect(screen.getByText(/Integrity verification failed/i)).toBeTruthy()
    expect(screen.getByText(/SHA-256 mismatch/i)).toBeTruthy()
    const submitBtn = screen.getByRole('button', { name: /Restore to Alternate Location/i })
    expect(submitBtn.disabled).toBe(true)
  })

  it('displays API error message when restore request fails', async () => {
    api.restoreMigrationArtifact.mockRejectedValue(new Error('destination already contains conflicting files'))

    render(LegacyRestoreModal, {
      sessionId: 7,
      artifact: containerArtifact,
      onClose: vi.fn(),
    })

    await fireEvent.click(screen.getByRole('button', { name: /Restore to Alternate Location/i }))

    expect(await screen.findByText(/destination already contains conflicting files/i)).toBeTruthy()
  })

  it('uses Imported Backups terminology with zero occurrences of the word Legacy', () => {
    const { container } = render(LegacyRestoreModal, {
      sessionId: 7,
      artifact: { ...containerArtifact, artifact_type: 'custom_unknown' },
      onClose: vi.fn(),
    })

    expect(container.textContent).not.toMatch(/\blegacy\b/i)
    const closeBtn = screen.getByRole('button', { name: /Close/i })
    expect(closeBtn.getAttribute('aria-label') || '').not.toMatch(/\blegacy\b/i)
  })
})
