// Daemon-shaped records for the Playwright mock API (#963). The mock's
// fixtures keep only what a spec cares about; these helpers send them in the
// exact field set the daemon sends, with its defaults for the rest and none
// of the fields it never sends. Pinned by tests/contracts/daemon-endpoints.json,
// which tests/endpoint-contract.spec.ts checks.

/** Every field of a Job (db.Job) as a fresh daemon writes it. */
const JOB_DEFAULTS = {
  id: 0,
  name: '',
  description: '',
  enabled: true,
  schedule: '',
  backup_type_chain: 'full',
  retention_count: 0,
  retention_days: 0,
  keep_latest: 0,
  keep_daily: 0,
  keep_weekly: 0,
  keep_monthly: 0,
  keep_yearly: 0,
  compression: 'zstd',
  compression_level: '',
  encryption: 'none',
  container_mode: 'one_by_one',
  container_order: '',
  vm_mode: 'snapshot',
  vm_shutdown_timeout_seconds: 0,
  vm_shutdown_failure_policy: '',
  default_stop_timeout_seconds: 0,
  respect_autostart_delays: false,
  pre_script: '',
  post_script: '',
  notify_on: 'failure',
  verify_backup: false,
  verify_mode: '',
  verify_schedule: '',
  full_backup_schedule: '',
  drill_schedule: '',
  storage_dest_id: 0,
  max_parallel_uploads: 0,
  adaptive_enabled: false,
  anomaly_sensitivity: '',
  auto_include_containers: false,
  auto_update_containers: false,
  auto_update_observe_seconds: 0,
  container_image_digest_only: false,
  snapshot_resume: false,
  schedule_locked: false,
  job_kind: '',
  source_id: 0,
  migration_session_id: 0,
  retry_max_override: null as number | null,
  retry_delays_override: null as string | null,
  created_at: '2026-09-01T00:00:00Z',
  updated_at: '2026-09-01T00:00:00Z',
};

/** Fields of db.Job the daemon sends only when set (omitempty). */
const JOB_OMITEMPTY = ['notification_channel_ids', 'secondary_destinations'];

/** Every field of a job item (db.JobItem). */
const ITEM_DEFAULTS = { id: 0, job_id: 0, item_type: '', item_name: '', item_id: '', settings: '{}', sort_order: 0 };

/** A job's anomaly baseline (db.JobBaseline) before any sample. */
const BASELINE_DEFAULTS = {
  job_id: 0, sample_count: 0, bytes_median: 0, bytes_mad: 0, duration_median: 0, duration_mad: 0, failure_rate: 0,
  updated_at: '2026-09-01T00:00:00Z',
};

type Rec = Record<string, unknown>;

/** Copies the keys of `defaults`, taking each from `value` when it has it. */
function pick(defaults: Rec, value: Rec, optional: string[] = []): Rec {
  const out: Rec = {};
  for (const key of Object.keys(defaults)) out[key] = key in value && value[key] !== undefined ? value[key] : defaults[key];
  for (const key of optional) if (value[key] !== undefined) out[key] = value[key];
  return out;
}

/**
 * How a job is listed. GET /jobs sends the job alone; ?details=true adds its
 * items (with has_icon) and baseline; ?history=true adds each item's newest
 * Restore Point and the items only retained Restore Points hold.
 */
export type JobView = 'list' | 'details' | 'history';

/** One job item as GET /jobs?details=true (and ?history=true) lists it. */
export function daemonJobItem(item: Rec, view: JobView | 'single'): Rec {
  const out = pick(ITEM_DEFAULTS, item, ['missing_since']);
  if (view === 'details' || view === 'history') out.has_icon = Boolean(item.has_icon);
  if (view === 'history' && item.latest_restore_point) out.latest_restore_point = item.latest_restore_point;
  return out;
}

/** A job as GET /jobs lists it in `view`. */
export function daemonJob(job: Rec, view: JobView): Rec {
  const out = pick(JOB_DEFAULTS, job, JOB_OMITEMPTY);
  if (view === 'list') return out;
  out.items = ((job.items as Rec[] | undefined) ?? []).map((i) => daemonJobItem(i, view));
  out.baseline = pick(BASELINE_DEFAULTS, { job_id: job.id, ...(job.baseline as Rec | undefined) });
  if (view === 'history' && Array.isArray(job.historical_items) && job.historical_items.length) {
    out.historical_items = job.historical_items;
  }
  return out;
}

/**
 * GET /jobs/{id}: the job and its items, without the list's extras, plus the
 * Destinations holding its Restore Points and its advisories, each sent only
 * when there are some (#857).
 */
export function daemonJobDetail(job: Rec, extras: { restore_point_destinations?: Rec[]; advisories?: Rec[] } = {}): Rec {
  const out: Rec = {
    job: pick(JOB_DEFAULTS, job, JOB_OMITEMPTY),
    items: ((job.items as Rec[] | undefined) ?? []).map((i) => daemonJobItem(i, 'single')),
  };
  if (extras.restore_point_destinations?.length) out.restore_point_destinations = extras.restore_point_destinations;
  if (extras.advisories?.length) out.advisories = extras.advisories;
  return out;
}

/** Every field of a Storage Destination as GET /storage lists it. */
const STORAGE_DEFAULTS = {
  id: 0,
  name: '',
  type: 'local',
  config: '{}',
  dedup_enabled: false,
  backup_database_enabled: false,
  stage_beside_destination: false,
  counts_as_offsite: null as boolean | null,
  health_check_on_demand: false,
  offsite: false,
  read_only: false,
  credentials_locked: false,
  migration_source: '',
  breaker_state: 'closed',
  breaker_opened_at: null as string | null,
  consecutive_failures: 0,
  last_health_check_at: null as string | null,
  last_health_check_status: '',
  last_health_check_error: '',
  capacity: null as Rec | null,
  supports: {} as Record<string, boolean>,
  created_at: '2026-09-01T00:00:00Z',
  updated_at: '2026-09-01T00:00:00Z',
};

/** Every action of internal/destsupport, in the order of the package. */
const SUPPORT_ACTIONS = [
  'backup_container', 'backup_vm', 'backup_folder', 'backup_plugin', 'backup_flash', 'backup_zfs',
  'primary', 'secondary', 'incremental', 'streaming', 'encryption', 'keyfile_encryption',
  'restore', 'browse', 'verification', 'restore_drills', 'mount', 'import',
  'delete_backups', 'delete_all_files', 'orphan_cleanup',
  'database_backup', 'replication', 'recover', 'deduplication', 'stage_beside', 'file_storage',
];

/** What a Destination supports, as the table in internal/destsupport says it. */
function daemonSupports(type: string, dedup: boolean): Record<string, boolean> {
  if (type === 'pbs') { // #1093 adds the rest one by one
    const has = ['primary', 'secondary', 'backup_folder', 'backup_container', 'backup_plugin', 'backup_flash', 'restore', 'browse', 'import', 'delete_backups', 'keyfile_encryption'];
    return Object.fromEntries(SUPPORT_ACTIONS.map((a) => [a, has.includes(a)]));
  }
  const missing = dedup ? ['orphan_cleanup'] : ['deduplication', 'streaming', 'mount'];
  missing.push('keyfile_encryption');
  if (type !== 'local') missing.push('stage_beside');
  return Object.fromEntries(SUPPORT_ACTIONS.map((a) => [a, !missing.includes(a)]));
}

/** Backends that count as offsite by default (offsiteBackendTypes in internal/db/models.go). */
const OFFSITE_TYPES = ['s3', 'sftp', 'webdav', 'smb', 'nfs', 'gdrive', 'pbs'];

/** Secrets that reads replace with a marker (maskedKeys in internal/credentials). */
const MASKED_KEYS = ['password', 'secret_key', 'client_secret', 'refresh_token', 'token_secret', 'encryption_key', 'encryption_key_passphrase'];

function maskConfig(config: unknown): string {
  const cfg = JSON.parse(String(config || '{}')) as Rec;
  for (const key of MASKED_KEYS) if (cfg[key]) cfg[key] = '••••••••';
  return JSON.stringify(cfg);
}

export function daemonStorage(dest: Rec): Rec {
  const offsite = dest.counts_as_offsite ?? OFFSITE_TYPES.includes(String(dest.type));
  const supports = daemonSupports(String(dest.type), !!dest.dedup_enabled);
  return pick(STORAGE_DEFAULTS, { offsite, supports, ...dest, config: maskConfig(dest.config) });
}

/** Every field of a Backup Run (db.JobRun) as GET /history and GET /runs/{id} send it. */
const RUN_DEFAULTS = {
  id: 0,
  job_id: 0,
  run_type: 'backup',
  status: '',
  backup_type: 'full',
  items_total: 0,
  items_done: 0,
  items_failed: 0,
  size_bytes: 0,
  duration_seconds: 0,
  log: '',
  started_at: '',
  completed_at: '',
  retry_attempt: 0,
  retry_of_run_id: null as number | null,
  retry_next_at: null as string | null,
  stalled_at: null as string | null,
  stall_reason: '',
  acknowledged_at: null as string | null,
  acknowledged_by: null as string | null,
  acknowledge_reason: null as string | null,
};

/** Fields a Backup Run carries only when set (omitempty). */
const RUN_OMITEMPTY = ['destinations', 'stop_requested_at', 'stopped_by'];

export function daemonRun(run: Rec): Rec {
  return pick(RUN_DEFAULTS, run, RUN_OMITEMPTY);
}

/** Every field of a Restore Point as GET /jobs/{id}/restore-points lists it. */
const RESTORE_POINT_DEFAULTS = {
  id: 0,
  job_run_id: 0,
  job_id: 0,
  storage_dest_id: 0,
  storage_dest_name: '',
  backup_type: 'full',
  storage_path: '',
  metadata: '{}',
  size_bytes: 0,
  parent_restore_point_id: 0,
  source_id: 0,
  legacy_available: false,
  created_at: '',
  chain_depth: 1,
  chain_status: 'standalone',
};

/** Fields of a Restore Point the daemon sends only when set (omitempty). */
const RESTORE_POINT_OMITEMPTY = [
  'manifest_id', 'legacy_source', 'legacy_set_id', 'chain_warning', 'missing_parent_restore_point_id', 'retention_preserved',
  'retention_preserved_for', 'unavailable_reason',
];

/**
 * A Restore Point as GET /jobs/{id}/restore-points lists it: a full point is
 * its own Backup Chain's base.
 */
export function daemonRestorePoint(rp: Rec): Rec {
  const out = pick(RESTORE_POINT_DEFAULTS, rp, RESTORE_POINT_OMITEMPTY);
  out.base_full_restore_point_id = rp.base_full_restore_point_id ?? rp.id;
  out.base_full_created_at = rp.base_full_created_at ?? rp.created_at;
  out.base_full_size_bytes = rp.base_full_size_bytes ?? rp.size_bytes ?? 0;
  return out;
}

/** Every field of an anomaly (db.Anomaly) as GET /anomalies lists it. */
const ANOMALY_DEFAULTS = {
  id: 0,
  fingerprint: '',
  detector: 'size_spike',
  severity: 'warning',
  scope_kind: 'job',
  scope_id: 0,
  metric: '',
  observed: 0,
  summary: '',
  details: '{}',
  state: 'open',
  first_seen_at: '',
  last_seen_at: '',
};

/** Fields of an anomaly the daemon sends only when set (omitempty). */
const ANOMALY_OMITEMPTY = [
  'expected', 'deviation', 'job_run_id', 'resolved_at', 'acknowledged_at', 'ack_action', 'ack_by', 'ack_reason', 'notified_at',
];

export function daemonAnomaly(a: Rec): Rec {
  return pick(ANOMALY_DEFAULTS, a, ANOMALY_OMITEMPTY);
}

/** A Mount session (db.MountSession) for setupVaultMockApi({ mounts }). */
export function mockMountSession(overrides: Rec = {}): Rec {
  return {
    id: 1, job_id: 1, job_name: 'Docker & Appdata', restore_point_id: 1001, storage_dest_id: 1, storage_name: 'Local Array Backup',
    mount_path: '/mnt/vault-mounts/1', status: 'active', started_at: '2026-10-05T10:00:00Z', last_activity_at: '2026-10-05T10:05:00Z',
    ...overrides,
  };
}

/** A finished Restore Drill run (db.RestoreDrillRun) with its items, for setupVaultMockApi({ drills }). */
export function mockDrillRun(overrides: Rec = {}): Rec {
  return {
    id: 1, job_id: 1, restore_point_id: 1001, restore_point_created_at: '2026-10-01T02:00:00Z', trigger: 'manual', status: 'passed',
    started_at: '2026-10-05T09:00:00Z', completed_at: '2026-10-05T09:01:00Z', duration_ms: 60000, summary: '1 passed',
    items_total: 1, items_passed: 1, items_failed: 0, items_skipped: 0,
    items: [{
      id: 1, drill_run_id: 1, item_name: 'postgres', db_engine: 'postgres', status: 'passed', image_ref: 'postgres:16',
      used_tag_fallback: false, custom_image: false, oom_killed: false, duration_ms: 55000, probe_detail: 'PostgreSQL: dump replayed',
      error_summary: '', designated_container: '', target_changed: false,
    }],
    ...overrides,
  };
}

/** A replication source as GET /replication lists it, for setupVaultMockApi({ replicationSources }). */
export function mockReplicationSource(overrides: Rec = {}): Rec {
  return {
    id: 1, name: 'Primary server', type: 'vault', url: 'http://vault-primary.example:24085', config: '{}', storage_dest_id: 1,
    schedule: '0 4 * * *', enabled: true, credentials_locked: false, warning: '',
    last_sync_at: null, last_sync_status: '', last_sync_error: '', last_sync_jobs_synced: 0, last_sync_jobs_failed: 0,
    last_sync_restore_points: 0, last_sync_bytes: 0, last_sync_success_at: null,
    created_at: '2026-09-01T00:00:00Z', updated_at: '2026-09-01T00:00:00Z',
    ...overrides,
  };
}
