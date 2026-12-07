import { describe, it, expect } from 'vitest'
import {
  isImportedHistoryJob,
  isReadOnlyLegacyDestination,
  normalizeImportedArtifact,
  parseImportedRestorePoint,
  canBrowseArtifact,
  canRestoreArtifactAlternate,
  canRestoreArtifactInPlace,
  isExportOnlyArtifact,
  formatArtifactType,
  normalizeIntegrityStatus,
} from './imported-history.js'

describe('imported-history helpers', () => {
  it('identifies Imported History Jobs by job_kind', () => {
    expect(isImportedHistoryJob({ id: 1, job_kind: 'legacy_history' })).toBe(true)
    expect(isImportedHistoryJob({ id: 2, job_kind: 'standard' })).toBe(false)
    expect(isImportedHistoryJob({ id: 3 })).toBe(false)
    expect(isImportedHistoryJob(null)).toBe(false)
  })

  it('identifies read-only legacy Destinations by read_only or migration_source', () => {
    expect(isReadOnlyLegacyDestination({ id: 1, read_only: true, migration_source: '' })).toBe(true)
    expect(isReadOnlyLegacyDestination({ id: 2, read_only: false, migration_source: 'appdata.backup' })).toBe(true)
    expect(isReadOnlyLegacyDestination({ id: 3, read_only: true, migration_source: 'appdata.backup' })).toBe(true)
    expect(isReadOnlyLegacyDestination({ id: 4, read_only: false, migration_source: '' })).toBe(false)
    expect(isReadOnlyLegacyDestination({ id: 5 })).toBe(false)
    expect(isReadOnlyLegacyDestination(null)).toBe(false)
  })

  it('normalizes LegacyArtifactMetadata into modal-compatible artifact shape', () => {
    const normalized = normalizeImportedArtifact({
      artifact_id: 42,
      name: 'plex.tar.gz',
      type: 'container_archive',
      container_name: 'plex',
      compression: 'gzip',
      size_bytes: 102400,
      integrity_status: 'verified',
      integrity_error: '',
      available: true,
      supported: true,
      valid: true,
      warnings: [{ code: 'w1', message: 'note' }],
    })

    expect(normalized).toEqual({
      id: 42,
      artifact_name: 'plex.tar.gz',
      artifact_type: 'container_archive',
      container_name: 'plex',
      compression: 'gzip',
      size_bytes: 102400,
      integrity_status: 'verified',
      integrity_error: '',
      available: true,
      supported: true,
      valid: true,
      warnings: [{ code: 'w1', message: 'note' }],
    })
  })

  it('preserves already-normalized artifact objects', () => {
    const art = normalizeImportedArtifact({
      id: 9,
      artifact_name: 'vm_meta.tgz',
      artifact_type: 'vm_metadata',
      available: true,
      supported: true,
      integrity_status: 'unverified',
    })
    expect(art.id).toBe(9)
    expect(art.artifact_name).toBe('vm_meta.tgz')
    expect(art.artifact_type).toBe('vm_metadata')
  })

  it('parses RestorePoint metadata JSON and falls back cleanly on missing/malformed metadata', () => {
    const rp = {
      id: 101,
      job_id: 7,
      storage_path: 'ab_20260401_030000',
      size_bytes: 512000,
      created_at: '2026-04-01T03:00:00Z',
      legacy_available: true,
      metadata: JSON.stringify({
        source: 'appdata.backup',
        migration_session_id: 12,
        schedule_key: 'main',
        set_id: 33,
        set_name: 'ab_20260401_030000',
        set_state: 'ok',
        flash_only: false,
        valid_artifact_count: 1,
        warning_artifact_count: 0,
        warnings: [],
        artifacts: [
          {
            artifact_id: 501,
            name: 'mosquitto.tar.gz',
            type: 'container_archive',
            container_name: 'mosquitto',
            compression: 'gzip',
            size_bytes: 512000,
            integrity_status: 'verified',
            available: true,
            supported: true,
            valid: true,
            warnings: [],
          },
        ],
      }),
    }

    const parsed = parseImportedRestorePoint(rp, 99)
    expect(parsed.sessionId).toBe(12)
    expect(parsed.setName).toBe('ab_20260401_030000')
    expect(parsed.setState).toBe('ok')
    expect(parsed.available).toBe(true)
    expect(parsed.artifacts).toHaveLength(1)
    expect(parsed.artifacts[0].id).toBe(501)
    expect(parsed.artifacts[0].artifact_name).toBe('mosquitto.tar.gz')

    const broken = parseImportedRestorePoint(
      { id: 102, storage_path: 'ab_bad', metadata: '{not-json', legacy_available: false },
      55,
    )
    expect(broken.sessionId).toBe(55)
    expect(broken.setName).toBe('ab_bad')
    expect(broken.available).toBe(false)
    expect(broken.artifacts).toEqual([])
  })

  it('evaluates browse, alternate-restore, and in-place eligibility accurately', () => {
    const container = { artifact_type: 'container_archive', available: true, supported: true, integrity_status: 'verified' }
    const template = { artifact_type: 'template', available: true, supported: true, integrity_status: 'verified' }
    const vmMeta = { artifact_type: 'vm_metadata', available: true, supported: true, integrity_status: 'unverified' }
    const flashZip = { artifact_type: 'flash_backup', available: true, supported: true, integrity_status: 'verified' }
    const failed = { artifact_type: 'container_archive', available: true, supported: true, integrity_status: 'failed' }
    const missing = { artifact_type: 'container_archive', available: false, supported: true, integrity_status: 'missing' }
    const log = { artifact_type: 'log', available: true, supported: true, integrity_status: 'verified' }

    expect(canBrowseArtifact(container)).toBe(true)
    expect(canRestoreArtifactAlternate(container)).toBe(true)
    expect(canRestoreArtifactInPlace(container)).toBe(true)
    expect(isExportOnlyArtifact(container)).toBe(false)

    expect(canBrowseArtifact(template)).toBe(false)
    expect(canRestoreArtifactAlternate(template)).toBe(true)
    expect(canRestoreArtifactInPlace(template)).toBe(true)

    expect(canBrowseArtifact(vmMeta)).toBe(true)
    expect(canRestoreArtifactAlternate(vmMeta)).toBe(true)
    expect(canRestoreArtifactInPlace(vmMeta)).toBe(false)
    expect(isExportOnlyArtifact(vmMeta)).toBe(true)

    expect(canBrowseArtifact(flashZip)).toBe(true)
    expect(canRestoreArtifactAlternate(flashZip)).toBe(true)
    expect(canRestoreArtifactInPlace(flashZip)).toBe(false)
    expect(isExportOnlyArtifact(flashZip)).toBe(true)

    expect(canBrowseArtifact(failed)).toBe(true)
    expect(canRestoreArtifactAlternate(failed)).toBe(false)
    expect(canRestoreArtifactInPlace(failed)).toBe(false)

    expect(canBrowseArtifact(missing)).toBe(false)
    expect(canRestoreArtifactAlternate(missing)).toBe(false)
    expect(canRestoreArtifactInPlace(missing)).toBe(false)

    expect(canBrowseArtifact(log)).toBe(false)
    expect(canRestoreArtifactAlternate(log)).toBe(false)
    expect(canRestoreArtifactInPlace(log)).toBe(false)
  })

  it('formats artifact types and normalizes integrity statuses', () => {
    expect(formatArtifactType('container_archive')).toBe('Container archive')
    expect(formatArtifactType('vm_metadata')).toBe('VM metadata')
    expect(formatArtifactType('flash_backup')).toBe('Flash backup')
    expect(formatArtifactType('custom_type')).toBe('custom_type')

    expect(normalizeIntegrityStatus({ available: false, integrity_status: 'verified' })).toBe('unavailable')
    expect(normalizeIntegrityStatus({ available: true, integrity_status: 'missing' })).toBe('unavailable')
    expect(normalizeIntegrityStatus({ available: true, integrity_status: 'verified' })).toBe('verified')
    expect(normalizeIntegrityStatus({ available: true, integrity_status: 'failed' })).toBe('failed')
    expect(normalizeIntegrityStatus({ available: true, integrity_status: '' })).toBe('unchecked')
  })
})
