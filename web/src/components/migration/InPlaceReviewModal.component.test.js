import { render, screen, fireEvent, waitFor } from '@testing-library/svelte'
import { describe, it, expect, vi, beforeEach } from 'vitest'

vi.mock('../../lib/api.js', () => ({
  api: {
    planInPlaceLegacyRestore: vi.fn(),
    approveInPlaceLegacyRestore: vi.fn(),
    executeInPlaceLegacyRestore: vi.fn(),
    cancelAppdataMigrationOperation: vi.fn(),
  },
}))

import { api } from '../../lib/api.js'
import InPlaceReviewModal from './InPlaceReviewModal.svelte'

const containerArtifact = {
  id: 21,
  artifact_name: 'mosquitto.tar.gz',
  artifact_type: 'container_archive',
  container_name: 'mosquitto',
  compression: 'gzip',
  integrity_status: 'verified',
  available: true,
  supported: true,
}

const vmArtifact = {
  id: 22,
  artifact_name: 'vm_meta.tgz',
  artifact_type: 'vm_metadata',
  compression: 'gzip',
  integrity_status: 'verified',
  available: true,
  supported: true,
}

const flashArtifact = {
  id: 23,
  artifact_name: 'tower-v7.4.1-boot-backup-20261206-1531.zip',
  artifact_type: 'flash_backup',
  compression: 'zip',
  integrity_status: 'unverified',
  available: true,
  supported: true,
}

const samplePlan = {
  session_id: 7,
  artifact_id: 21,
  artifact_name: 'mosquitto.tar.gz',
  artifact_type: 'container_archive',
  source_identity: 'src-123',
  legacy_source: 'appdata.backup',
  resolved_targets: ['/mnt/user/appdata/mosquitto'],
  containers_to_stop: [{ name: 'mosquitto', exists: true, running: true }],
  replaced_paths: ['/mnt/user/appdata/mosquitto/mosquitto.conf'],
  merged_paths: ['/mnt/user/appdata/mosquitto'],
  created_paths: ['/mnt/user/appdata/mosquitto/data/new.db'],
  unsupported_operations: ['Docker image will not be pulled or loaded.'],
  host_level_effects: ['Stops running Docker container "mosquitto" during extraction and restarts it afterward.'],
  warnings: [],
  plan_hash: 'abcdef0123456789abcdef0123456789',
}

describe('InPlaceReviewModal', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('displays exact write effects and enforces confirmation before approving and executing', async () => {
    api.planInPlaceLegacyRestore.mockResolvedValue(samplePlan)
    api.approveInPlaceLegacyRestore.mockResolvedValue({
      approval_id: 55,
      plan_hash: samplePlan.plan_hash,
    })
    api.executeInPlaceLegacyRestore.mockResolvedValue({
      job_run_id: 101,
      status: 'completed',
      files_restored: 2,
      bytes_restored: 4096,
      resolved_targets: ['/mnt/user/appdata/mosquitto'],
      container_outcomes: [
        { name: 'mosquitto', was_running: true, stopped: true, restarted: true },
      ],
      warnings: [],
    })

    const onRestored = vi.fn()
    render(InPlaceReviewModal, {
      sessionId: 7,
      artifact: containerArtifact,
      onClose: vi.fn(),
      onRestored,
    })

    await waitFor(() => {
      expect(api.planInPlaceLegacyRestore).toHaveBeenCalledWith(7, 21)
    })

    // Exact write effects rendered.
    expect(screen.getByText('/mnt/user/appdata/mosquitto/mosquitto.conf')).toBeTruthy()
    expect(screen.getByText('/mnt/user/appdata/mosquitto/data/new.db')).toBeTruthy()
    expect(screen.getByText(/Running — will stop & restart/i)).toBeTruthy()
    expect(screen.getByText(/Docker image will not be pulled or loaded/i)).toBeTruthy()
    expect(screen.getByText(/Stops running Docker container/i)).toBeTruthy()

    // Execute button disabled until confirmation checkbox is ticked.
    const submitBtn = screen.getByRole('button', { name: /Approve & Execute In-Place Restore/i })
    expect(submitBtn.disabled).toBe(true)

    const checkbox = screen.getByRole('checkbox')
    await fireEvent.click(checkbox)
    expect(submitBtn.disabled).toBe(false)

    await fireEvent.click(submitBtn)

    await waitFor(() => {
      expect(api.approveInPlaceLegacyRestore).toHaveBeenCalledWith(7, 21, {
        plan_hash: samplePlan.plan_hash,
        confirmed: true,
      })
      expect(api.executeInPlaceLegacyRestore).toHaveBeenCalledWith(7, 21, {
        approval_id: 55,
        plan_hash: samplePlan.plan_hash,
      })
    })

    expect(screen.getByText(/In-place restore completed/i)).toBeTruthy()
    expect(screen.getByText(/Stopped & restarted/i)).toBeTruthy()
    expect(onRestored).toHaveBeenCalledTimes(1)
  })

  it('prompts re-review when plan changes before execution (409 conflict)', async () => {
    api.planInPlaceLegacyRestore
      .mockResolvedValueOnce(samplePlan)
      .mockResolvedValueOnce({ ...samplePlan, plan_hash: '9999999999999999' })
    api.approveInPlaceLegacyRestore.mockResolvedValue({
      approval_id: 56,
      plan_hash: samplePlan.plan_hash,
    })
    const conflictErr = new Error('in-place restore plan changed since approval; a new review is required')
    conflictErr.status = 409
    api.executeInPlaceLegacyRestore.mockRejectedValue(conflictErr)

    render(InPlaceReviewModal, {
      sessionId: 7,
      artifact: containerArtifact,
      onClose: vi.fn(),
    })

    await waitFor(() => {
      expect(screen.getByRole('checkbox')).toBeTruthy()
    })

    await fireEvent.click(screen.getByRole('checkbox'))
    await fireEvent.click(screen.getByRole('button', { name: /Approve & Execute In-Place Restore/i }))

    await waitFor(() => {
      expect(screen.getByText(/Re-review the plan before approving again/i)).toBeTruthy()
    })

    const reReviewBtn = screen.getByRole('button', { name: /Re-review Plan/i })
    await fireEvent.click(reReviewBtn)

    await waitFor(() => {
      expect(api.planInPlaceLegacyRestore).toHaveBeenCalledTimes(2)
    })
  })

  it('surfaces partial container restart failures honestly', async () => {
    api.planInPlaceLegacyRestore.mockResolvedValue(samplePlan)
    api.approveInPlaceLegacyRestore.mockResolvedValue({
      approval_id: 57,
      plan_hash: samplePlan.plan_hash,
    })
    api.executeInPlaceLegacyRestore.mockResolvedValue({
      job_run_id: 102,
      status: 'partial',
      files_restored: 2,
      bytes_restored: 2048,
      resolved_targets: ['/mnt/user/appdata/mosquitto'],
      container_outcomes: [
        {
          name: 'mosquitto',
          was_running: true,
          stopped: true,
          restarted: false,
          restart_error: 'port 1883 already bound',
        },
      ],
      warnings: [],
    })

    render(InPlaceReviewModal, {
      sessionId: 7,
      artifact: containerArtifact,
      onClose: vi.fn(),
    })

    await waitFor(() => expect(screen.getByRole('checkbox')).toBeTruthy())
    await fireEvent.click(screen.getByRole('checkbox'))
    await fireEvent.click(screen.getByRole('button', { name: /Approve & Execute In-Place Restore/i }))

    await waitFor(() => {
      expect(screen.getByText(/completed with container restart warnings/i)).toBeTruthy()
      expect(screen.getByText(/Restart failed: port 1883 already bound/i)).toBeTruthy()
    })
  })

  it('refuses VM metadata and flash backups as export-only without calling plan API', () => {
    const { unmount } = render(InPlaceReviewModal, {
      sessionId: 7,
      artifact: vmArtifact,
      onClose: vi.fn(),
    })
    expect(screen.getByText(/In-place restoration is not allowed/i)).toBeTruthy()
    expect(screen.getByText(/alternate-location export-only/i)).toBeTruthy()
    expect(api.planInPlaceLegacyRestore).not.toHaveBeenCalled()
    unmount()

    render(InPlaceReviewModal, {
      sessionId: 7,
      artifact: flashArtifact,
      onClose: vi.fn(),
    })
    expect(screen.getByText(/Flash backup ZIP archives/i)).toBeTruthy()
    expect(api.planInPlaceLegacyRestore).not.toHaveBeenCalled()
  })

  it('uses Imported Backups terminology with zero occurrences of the word Legacy', async () => {
    api.planInPlaceLegacyRestore.mockResolvedValue(samplePlan)
    const { container } = render(InPlaceReviewModal, {
      sessionId: 7,
      artifact: containerArtifact,
      onClose: vi.fn(),
    })

    // While loading plan
    expect(container.textContent).not.toMatch(/\blegacy\b/i)

    // After plan loads
    await waitFor(() => expect(screen.getByRole('checkbox')).toBeTruthy())
    expect(container.textContent).not.toMatch(/\blegacy\b/i)
  })
})
