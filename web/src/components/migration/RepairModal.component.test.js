import { render, screen, fireEvent, waitFor } from '@testing-library/svelte'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import RepairModal from './RepairModal.svelte'

vi.mock('../../lib/api.js', () => ({
  api: {
    scanPreviousAppdataImports: vi.fn(),
    applyPreviousAppdataImportRepair: vi.fn(),
  },
}))

import { api } from '../../lib/api.js'

const mixedScanResult = {
  eligible_count: 1,
  already_repaired_count: 1,
  ambiguous_count: 1,
  records: [
    {
      restore_point_id: 10,
      job_id: 2,
      job_name: 'plex',
      storage_path: 'ab_20260304_040001/plex.tar.gz',
      status: 'eligible',
      set_name: 'ab_20260304_040001',
      artifact_count: 3,
      proposed_legacy_job_name: 'AppData Backup (Legacy)',
      warnings: [],
    },
    {
      restore_point_id: 11,
      job_id: 3,
      job_name: 'mixed-job',
      storage_path: 'ab_20260304_040001/sonarr.tar.gz',
      status: 'ambiguous',
      reason: 'Job contains native Vault backups alongside old AppData Backup records; left untouched.',
      warnings: [
        { code: 'mixed_production_job', severity: 'warning', message: 'Mixed job' },
      ],
    },
    {
      restore_point_id: 12,
      job_id: 4,
      job_name: 'AppData Backup (Legacy)',
      storage_path: 'ab_20260301_040001',
      set_name: 'ab_20260301_040001',
      status: 'already_repaired',
      warnings: [],
    },
  ],
  warnings: [],
}

describe('RepairModal', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('displays eligible, already-repaired, and ambiguous records with warnings, and executes repair', async () => {
    const afterRepairScan = {
      eligible_count: 0,
      already_repaired_count: 2,
      ambiguous_count: 1,
      records: [
        mixedScanResult.records[1],
        mixedScanResult.records[2],
        {
          ...mixedScanResult.records[0],
          status: 'already_repaired',
          job_name: 'AppData Backup (Legacy)',
          storage_path: 'ab_20260304_040001',
        },
      ],
      warnings: [],
    }
    api.scanPreviousAppdataImports
      .mockResolvedValueOnce(mixedScanResult)
      .mockResolvedValueOnce(afterRepairScan)
    api.applyPreviousAppdataImportRepair.mockResolvedValue({
      repaired_sets: 1,
      repaired_records: 1,
      already_repaired: 1,
      skipped_ambiguous: 1,
      retired_old_job_ids: [2],
      outcomes: [],
      warnings: [],
    })
    const onrepaired = vi.fn()

    render(RepairModal, {
      props: { show: true, onrepaired },
    })

    await waitFor(() => {
      expect(screen.getByText('ab_20260304_040001/plex.tar.gz')).toBeTruthy()
    })
    expect(screen.getByText(/Job contains native Vault backups/)).toBeTruthy()
    expect(screen.getByText('ab_20260301_040001')).toBeTruthy()

    const repairBtn = screen.getByRole('button', { name: /Repair Eligible Records \(1\)/i })
    await fireEvent.click(repairBtn)

    await waitFor(() => {
      expect(api.applyPreviousAppdataImportRepair).toHaveBeenCalledWith({ confirm_conflicts: false })
      expect(screen.getByText(/Repaired 1 backup set/)).toBeTruthy()
      expect(screen.getByText(/1 ambiguous record was left untouched/)).toBeTruthy()
      expect(onrepaired).toHaveBeenCalledTimes(1)
    })
  })

  it('surfaces 409 naming conflicts and retries with confirm_conflicts when confirmed', async () => {
    api.scanPreviousAppdataImports.mockResolvedValue(mixedScanResult)
    api.applyPreviousAppdataImportRepair
      .mockResolvedValueOnce({
        conflicts: [
          {
            schedule_key: 'main',
            resource_type: 'job',
            proposed_name: 'AppData Backup (Legacy)',
            suggested_name: 'AppData Backup (Legacy) (Migration #1)',
            reason: 'A Vault Job named "AppData Backup (Legacy)" already exists and will not be modified.',
          },
        ],
      })
      .mockResolvedValueOnce({
        repaired_sets: 1,
        repaired_records: 1,
        already_repaired: 0,
        skipped_ambiguous: 0,
      })

    render(RepairModal, { props: { show: true } })

    await waitFor(() => {
      expect(screen.getByRole('button', { name: /Repair Eligible Records \(1\)/i })).toBeTruthy()
    })
    await fireEvent.click(screen.getByRole('button', { name: /Repair Eligible Records \(1\)/i }))

    await waitFor(() => {
      expect(screen.getByText(/Naming conflict detected/i)).toBeTruthy()
      expect(screen.getByText(/AppData Backup \(Legacy\) \(Migration #1\)/)).toBeTruthy()
    })

    await fireEvent.click(screen.getByRole('button', { name: /Confirm Suggested Names & Repair/i }))

    await waitFor(() => {
      expect(api.applyPreviousAppdataImportRepair).toHaveBeenLastCalledWith({ confirm_conflicts: true })
      expect(screen.getByText(/Repaired 1 backup set/)).toBeTruthy()
    })
  })

  it('disables repair button when all records are already repaired (idempotent state)', async () => {
    api.scanPreviousAppdataImports.mockResolvedValue({
      eligible_count: 0,
      already_repaired_count: 1,
      ambiguous_count: 0,
      records: [mixedScanResult.records[2]],
      warnings: [],
    })

    render(RepairModal, { props: { show: true } })

    await waitFor(() => {
      expect(screen.getByText('ab_20260301_040001')).toBeTruthy()
    })
    const btn = screen.getByRole('button', { name: /Repair Eligible Records \(0\)/i })
    expect(btn.disabled).toBe(true)
  })
})
