import { describe, it, expect } from 'vitest'
import {
  supportsSecondaryDestinations,
  emptySecondaryDestination,
  hydrateSecondaryDestinations,
  isSecondaryLtrActive,
  toggleSecondaryInheritRetention,
  reconcilePrimaryChange,
  availableSecondaryDestinations,
  normalizeSecondaryDestinations,
  jobUsesStorageDest,
  secondaryDestinationNames,
  hasMultiDestRunDetails,
  runDestinationLabel,
  resolveRestorePointDestId,
  resolveRestorePointDestName,
  isPrimaryRestorePoint,
  sortRestorePointsForDisplay,
  collectRestorePointDestinations,
  restorePointsLeftBehind,
} from './multi-dest.js'

describe('multi-dest helpers (#803)', () => {
  it('detects jobs eligible for Secondary Destinations', () => {
    expect(supportsSecondaryDestinations(null)).toBe(true)
    expect(supportsSecondaryDestinations({ id: 1, job_kind: 'standard', source_id: 0 })).toBe(true)
    expect(supportsSecondaryDestinations({ id: 2, job_kind: 'standard', source_id: 4 })).toBe(false)
    expect(supportsSecondaryDestinations({ id: 3, job_kind: 'legacy_history', source_id: 0 })).toBe(false)
  })

  it('hydrates and normalizes Secondary Destinations with retention defaults and overrides', () => {
    const hydrated = hydrateSecondaryDestinations({
      secondary_destinations: [
        { storage_dest_id: 2, storage_dest_name: 'Offsite S3' },
        {
          storage_dest_id: 3,
          storage_dest_name: 'NAS',
          inherit_retention: false,
          retention_count: 14,
          retention_days: 90,
          keep_weekly: 4,
        },
      ],
    })
    expect(hydrated).toHaveLength(2)
    expect(hydrated[0].inherit_retention).toBe(true)
    expect(hydrated[0].retention_count).toBe(0)
    expect(hydrated[1].inherit_retention).toBe(false)
    expect(hydrated[1].retention_count).toBe(14)
    expect(isSecondaryLtrActive(hydrated[1])).toBe(true)
    expect(isSecondaryLtrActive(hydrated[0])).toBe(false)

    const payload = normalizeSecondaryDestinations(
      [
        { storage_dest_id: 1, inherit_retention: true }, // collides with primary
        { storage_dest_id: 2, inherit_retention: true, retention_count: 99 }, // inherit zeroes overrides
        { storage_dest_id: 2, inherit_retention: false, retention_count: 5 }, // duplicate
        { storage_dest_id: 3, inherit_retention: false, retention_count: '14', retention_days: '90', keep_weekly: '4' },
      ],
      1,
    )
    expect(payload).toEqual([
      {
        storage_dest_id: 2,
        inherit_retention: true,
        retention_count: 0,
        retention_days: 0,
        keep_latest: 0,
        keep_daily: 0,
        keep_weekly: 0,
        keep_monthly: 0,
        keep_yearly: 0,
        sort_order: 0,
      },
      {
        storage_dest_id: 3,
        inherit_retention: false,
        retention_count: 14,
        retention_days: 90,
        keep_latest: 0,
        keep_daily: 0,
        keep_weekly: 4,
        keep_monthly: 0,
        keep_yearly: 0,
        sort_order: 1,
      },
    ])
  })

  it('toggles inherit_retention cleanly between job defaults and zeroed inherited state', () => {
    const base = emptySecondaryDestination(2)
    const custom = toggleSecondaryInheritRetention(base, false, { retention_count: 7, retention_days: 60 })
    expect(custom.inherit_retention).toBe(false)
    expect(custom.retention_count).toBe(7)
    expect(custom.retention_days).toBe(60)

    const backToInherit = toggleSecondaryInheritRetention({ ...custom, keep_monthly: 6 }, true)
    expect(backToInherit.inherit_retention).toBe(true)
    expect(backToInherit.retention_count).toBe(0)
    expect(backToInherit.keep_monthly).toBe(0)
  })

  // A Job's 0 is no limit, and an emptied field saves as 0 (#899): seed the
  // custom override with that, and use 5 / 30 only when the Job sent nothing.
  it.each([
    ['a no-limit Job (0/0)', { retention_count: 0, retention_days: 0 }, [0, 0]],
    ['emptied Job fields', { retention_count: null, retention_days: '' }, [0, 0]],
    // Svelte 5 sets a cleared number input to undefined; the key is still there.
    ['Job fields Svelte cleared to undefined', { retention_count: undefined, retention_days: undefined }, [0, 0]],
    ['a count-only Job', { retention_count: 7, retention_days: 0 }, [7, 0]],
    ['no Job values', {}, [5, 30]],
  ])('seeds a custom override from %s', (_name, jobDefaults, [count, days]) => {
    const custom = toggleSecondaryInheritRetention(emptySecondaryDestination(2), false, jobDefaults)
    expect([custom.retention_count, custom.retention_days]).toEqual([count, days])
  })

  it('excludes Primary and already-attached Secondaries and reconciles Primary changes', () => {
    const writable = [
      { id: 1, name: 'Local' },
      { id: 2, name: 'Offsite S3' },
      { id: 3, name: 'NAS' },
    ]
    const secondaries = [emptySecondaryDestination(2)]
    expect(availableSecondaryDestinations(writable, 1, secondaries).map((d) => d.id)).toEqual([3])

    const reconciled = reconcilePrimaryChange([emptySecondaryDestination(2), emptySecondaryDestination(3)], 2)
    expect(reconciled.map((d) => d.storage_dest_id)).toEqual([3])
  })

  it('checks job storage usage and resolves secondary names', () => {
    const job = {
      storage_dest_id: 1,
      secondary_destinations: [
        { storage_dest_id: 2, storage_dest_name: 'Offsite S3' },
        { storage_dest_id: 3 },
      ],
    }
    expect(jobUsesStorageDest(job, 1)).toBe(true)
    expect(jobUsesStorageDest(job, 2)).toBe(true)
    expect(jobUsesStorageDest(job, 99)).toBe(false)
    expect(secondaryDestinationNames(job, [{ id: 3, name: 'SMB Share' }])).toEqual(['Offsite S3', 'SMB Share'])
  })

  it('identifies multi-destination run details and resolves destination labels', () => {
    expect(hasMultiDestRunDetails({ destinations: [] })).toBe(false)
    expect(hasMultiDestRunDetails({ destinations: [{ storage_dest_id: 1, role: 'primary' }] })).toBe(false)
    expect(hasMultiDestRunDetails({ destinations: [{ storage_dest_id: 2, role: 'secondary' }] })).toBe(true)
    expect(
      hasMultiDestRunDetails({
        destinations: [
          { storage_dest_id: 1, role: 'primary' },
          { storage_dest_id: 2, role: 'secondary' },
        ],
      }),
    ).toBe(true)
    expect(runDestinationLabel({ storage_dest_id: 2, storage_dest_name: 'S3' })).toBe('S3')
    expect(runDestinationLabel({ storage_dest_id: 2 }, [{ id: 2, name: 'NAS' }])).toBe('NAS')
    expect(runDestinationLabel({ storage_dest_id: 9 })).toBe('Destination #9')
  })

  it('resolves Restore Point destination labels and prefers Primary copies for the same run', () => {
    const jobs = [
      {
        id: 10,
        name: 'Docker',
        storage_dest_id: 1,
        secondary_destinations: [{ storage_dest_id: 2, storage_dest_name: 'Offsite S3' }],
      },
    ]
    const storageList = [
      { id: 1, name: 'Local Pool' },
      { id: 2, name: 'Offsite S3' },
    ]
    const rpSecondary = {
      id: 202,
      job_id: 10,
      job_run_id: 50,
      storage_dest_id: 2,
      storage_dest_name: 'Offsite S3',
      created_at: '2026-12-10T02:00:05Z',
    }
    const rpPrimary = {
      id: 201,
      job_id: 10,
      job_run_id: 50,
      storage_dest_id: 1,
      storage_dest_name: 'Local Pool',
      created_at: '2026-12-10T02:00:01Z',
    }
    const rpOlderPrimary = {
      id: 199,
      job_id: 10,
      job_run_id: 49,
      storage_dest_id: 0,
      created_at: '2026-12-09T02:00:00Z',
    }

    expect(resolveRestorePointDestId(rpOlderPrimary, jobs)).toBe(1)
    expect(resolveRestorePointDestName(rpOlderPrimary, storageList, jobs)).toBe('Local Pool')
    expect(isPrimaryRestorePoint(rpPrimary, jobs[0])).toBe(true)
    expect(isPrimaryRestorePoint(rpSecondary, jobs[0])).toBe(false)

    // Even though rpSecondary completed 4 seconds after rpPrimary in the same run,
    // Primary copy sorts first so it is the default/recommended copy.
    const sorted = sortRestorePointsForDisplay([rpOlderPrimary, rpSecondary, rpPrimary], jobs)
    expect(sorted.map((p) => p.id)).toEqual([201, 202, 199])

    const dests = collectRestorePointDestinations(sorted, storageList, jobs)
    expect(dests).toEqual([
      { id: 1, name: 'Local Pool', isPrimary: true },
      { id: 2, name: 'Offsite S3', isPrimary: false },
    ])
  })

  it('keeps sortRestorePointsForDisplay strictly transitive across interleaved runs and jobs', () => {
    const jobs = [
      { id: 10, name: 'Job A', storage_dest_id: 1 },
      { id: 20, name: 'Job B', storage_dest_id: 1 },
    ]
    // Run 50 on Job 10 has Primary at T+01s and Secondary at T+10s.
    // Job 20 has a single RP at T+05s (strictly between T+01s and T+10s).
    // A naive pairwise comparator produces a cycle (P < S via sameRun, S < B via time, B < P via time).
    // Grouping by (jobId, job_run_id) max timestamp (T+10s) yields a strict total order: P, S, B.
    const rpPrimary = {
      id: 301,
      job_id: 10,
      job_run_id: 50,
      storage_dest_id: 1,
      storage_dest_name: 'Primary',
      created_at: '2026-12-10T02:00:01Z',
    }
    const rpOtherJob = {
      id: 302,
      job_id: 20,
      job_run_id: 60,
      storage_dest_id: 1,
      storage_dest_name: 'Primary',
      created_at: '2026-12-10T02:00:05Z',
    }
    const rpSecondary = {
      id: 303,
      job_id: 10,
      job_run_id: 50,
      storage_dest_id: 2,
      storage_dest_name: 'Secondary',
      created_at: '2026-12-10T02:00:10Z',
    }

    const perms = [
      [rpPrimary, rpOtherJob, rpSecondary],
      [rpPrimary, rpSecondary, rpOtherJob],
      [rpOtherJob, rpPrimary, rpSecondary],
      [rpOtherJob, rpSecondary, rpPrimary],
      [rpSecondary, rpPrimary, rpOtherJob],
      [rpSecondary, rpOtherJob, rpPrimary],
    ]
    for (const input of perms) {
      expect(sortRestorePointsForDisplay(input, jobs).map((p) => p.id)).toEqual([301, 303, 302])
    }
  })

  it('lists Destinations that would keep Restore Points after a Destination change (#857)', () => {
    const held = [
      { storage_dest_id: 10, storage_dest_name: 'Local Pool', restore_point_count: 4 },
      { storage_dest_id: 20, storage_dest_name: 'Offsite S3', restore_point_count: 1 },
      { storage_dest_id: 99, storage_dest_name: '', restore_point_count: 2 },
    ]
    const storage = [{ id: 10, name: 'Local Pool' }, { id: 20, name: 'Offsite S3' }]
    // Nothing changed: Primary 10 and Secondary 20 still hold theirs; 99 is
    // already a former Destination and is not news to this edit.
    expect(restorePointsLeftBehind(held, 10, [{ storage_dest_id: 20 }], storage, [10, 20])).toEqual([])
    // Primary moved to 30 and the Secondary detached.
    expect(restorePointsLeftBehind(held, 30, [], storage, [10, 20])).toEqual([
      { id: 10, name: 'Local Pool', count: 4 },
      { id: 20, name: 'Offsite S3', count: 1 },
    ])
    // Promoting the Secondary to Primary keeps its points in use.
    expect(restorePointsLeftBehind(held, 20, [], storage, [10, 20])).toEqual([
      { id: 10, name: 'Local Pool', count: 4 },
    ])
    // Name falls back to the storage list, then to the id.
    expect(restorePointsLeftBehind([{ storage_dest_id: 20, restore_point_count: 3 }, { storage_dest_id: 77, restore_point_count: 1 }], 10, [], storage, [20, 77])).toEqual([
      { id: 20, name: 'Offsite S3', count: 3 },
      { id: 77, name: 'Destination 77', count: 1 },
    ])
    expect(restorePointsLeftBehind(undefined, 10, undefined, storage, [10])).toEqual([])
    expect(restorePointsLeftBehind(held, 30, [], storage, undefined)).toEqual([])
  })
})
