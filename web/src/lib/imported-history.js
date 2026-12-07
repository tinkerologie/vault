/**
 * Helpers for Imported History Jobs and their AppData Backup Restore Points
 * on Vault's main Restore page (#808).
 */

export const BROWSABLE_ARTIFACT_TYPES = new Set([
  'container_archive',
  'extra_files',
  'vm_metadata',
  'flash_backup',
])

export const RESTORABLE_ARTIFACT_TYPES = new Set([
  'container_archive',
  'extra_files',
  'template',
  'vm_metadata',
  'flash_backup',
])

export const INPLACE_ARTIFACT_TYPES = new Set([
  'container_archive',
  'extra_files',
  'template',
])

export const EXPORT_ONLY_ARTIFACT_TYPES = new Set([
  'vm_metadata',
  'flash_backup',
])

const ARTIFACT_TYPE_LABELS = {
  container_archive: 'Container archive',
  template: 'XML template',
  extra_files: 'Extra files',
  vm_metadata: 'VM metadata',
  flash_backup: 'Flash backup',
  config: 'Config snapshot',
  log: 'Backup log',
  debug_log: 'Debug log',
  checksums: 'Checksums manifest',
  flash_only_marker: 'Flash-only marker',
  unknown: 'Unknown / unsupported',
}

/**
 * Returns true when a Vault Job is an Imported History Job.
 * @param {any} job
 * @returns {boolean}
 */
export function isImportedHistoryJob(job) {
  return job?.job_kind === 'legacy_history'
}

/**
 * Returns true when a Destination is a read-only legacy migration source
 * that cannot be assigned to standard Vault Jobs (#814).
 * @param {any} dest
 * @returns {boolean}
 */
export function isReadOnlyLegacyDestination(dest) {
  return Boolean(dest?.read_only || dest?.migration_source)
}

/**
 * Normalizes a metadata artifact entry (from restore_points.metadata) into the
 * shape expected by ArchiveBrowserModal, LegacyRestoreModal, and InPlaceReviewModal.
 * @param {any} raw
 */
export function normalizeImportedArtifact(raw) {
  return {
    id: raw?.id ?? raw?.artifact_id ?? 0,
    artifact_name: raw?.artifact_name ?? raw?.name ?? '',
    artifact_type: raw?.artifact_type ?? raw?.type ?? 'unknown',
    container_name: raw?.container_name || '',
    compression: raw?.compression || '',
    size_bytes: raw?.size_bytes ?? 0,
    integrity_status: raw?.integrity_status || 'unchecked',
    integrity_error: raw?.integrity_error || '',
    available: Boolean(raw?.available),
    supported: Boolean(raw?.supported),
    valid: raw?.valid ?? true,
    warnings: Array.isArray(raw?.warnings) ? raw.warnings : [],
  }
}

/**
 * Parses an imported Restore Point and its metadata JSON.
 * @param {any} rp
 * @param {number} [fallbackSessionId=0]
 */
export function parseImportedRestorePoint(rp, fallbackSessionId = 0) {
  let meta = {}
  if (rp?.metadata) {
    if (typeof rp.metadata === 'string') {
      try {
        meta = JSON.parse(rp.metadata) || {}
      } catch {
        meta = {}
      }
    } else if (typeof rp.metadata === 'object') {
      meta = rp.metadata
    }
  }

  const rawArtifacts = Array.isArray(meta.artifacts) ? meta.artifacts : []
  const artifacts = rawArtifacts.map(normalizeImportedArtifact)

  return {
    id: rp?.id ?? 0,
    jobId: rp?.job_id ?? 0,
    createdAt: rp?.created_at || '',
    sizeBytes: rp?.size_bytes ?? 0,
    available: rp?.legacy_available !== false,
    sessionId: meta.migration_session_id || fallbackSessionId || 0,
    scheduleKey: meta.schedule_key || '',
    setId: meta.set_id || rp?.legacy_set_id || 0,
    setName: meta.set_name || rp?.storage_path || `Restore Point #${rp?.id ?? ''}`,
    setState: meta.set_state || (meta.flash_only ? 'flash_only' : 'ok'),
    flashOnly: Boolean(meta.flash_only),
    validArtifactCount: meta.valid_artifact_count ?? artifacts.filter((a) => a.valid).length,
    warningArtifactCount: meta.warning_artifact_count ?? artifacts.filter((a) => !a.valid).length,
    warnings: Array.isArray(meta.warnings) ? meta.warnings : [],
    artifacts,
  }
}

export function normalizeIntegrityStatus(art) {
  if (!art?.available || art.integrity_status === 'missing' || art.integrity_status === 'unavailable') {
    return 'unavailable'
  }
  switch (art.integrity_status) {
    case 'checking':
    case 'verified':
    case 'unverified':
    case 'failed':
    case 'unchecked':
      return art.integrity_status
    default:
      return 'unchecked'
  }
}

export function isExportOnlyArtifact(art) {
  return EXPORT_ONLY_ARTIFACT_TYPES.has(art?.artifact_type)
}

export function canBrowseArtifact(art) {
  return Boolean(art?.available && art?.supported && BROWSABLE_ARTIFACT_TYPES.has(art?.artifact_type))
}

export function canRestoreArtifactAlternate(art) {
  return Boolean(
    art?.available &&
      art?.supported &&
      art?.integrity_status !== 'failed' &&
      RESTORABLE_ARTIFACT_TYPES.has(art?.artifact_type),
  )
}

export function canRestoreArtifactInPlace(art) {
  return Boolean(
    art?.available &&
      art?.supported &&
      art?.integrity_status !== 'failed' &&
      INPLACE_ARTIFACT_TYPES.has(art?.artifact_type),
  )
}

export function formatArtifactType(type) {
  return ARTIFACT_TYPE_LABELS[type] || type
}
