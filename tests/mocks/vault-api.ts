import type { Page, Route, Request } from '@playwright/test';
import {
  createMockLogs, serveActivity, serveActivityCount, serveRunLogs, serveRunLogsBatch,
  type MockActivityEntry, type MockActivityHistory, type MockLogs, type MockRunLogEntry,
} from './logs';
import {
  daemonAnomaly, daemonJob, daemonJobDetail, daemonJobItem, daemonRestorePoint, daemonRun, daemonStorage, mockMountSession, type JobView,
} from './daemon-records';
import { MOCK_ROUTES } from './mock-routes';
import { matchRoute } from '../helpers/route-contract';

export * from './logs';
export { mockDrillRun, mockMountSession, mockReplicationSource } from './daemon-records';
export { MOCK_ROUTES } from './mock-routes';

export interface MockJobItem {
  id: number;
  job_id: number;
  item_type: string;
  type?: string;
  item_name: string;
  name?: string;
  settings?: string;
  sort_order?: number;
  missing_since?: string;
  /** Whether GET /icons serves an icon for the item (#939). */
  has_icon?: boolean;
  /** The item's newest Restore Point (GET /jobs?history=true, #927). */
  latest_restore_point?: MockLatestRestorePoint;
}

export interface MockLatestRestorePoint {
  created_at: string;
  /** Passed Verification during the backup; never Proven Restorable. */
  verified: boolean;
  /** Older than its schedule allows in every job covering it. */
  out_of_date: boolean;
}

export interface MockJob {
  id: number;
  name: string;
  description?: string;
  target_type?: string;
  storage_target_id?: number;
  storage_dest_id?: number;
  schedule?: string;
  status?: string;
  enabled?: boolean;
  item_count?: number;
  retention_count?: number;
  retention_days?: number;
  keep_latest?: number;
  keep_daily?: number;
  keep_weekly?: number;
  keep_monthly?: number;
  keep_yearly?: number;
  verify_schedule?: string;
  full_backup_schedule?: string;
  verify_mode?: string;
  compression?: string;
  compression_level?: string;
  container_mode?: string;
  vm_mode?: string;
  pre_script?: string;
  post_script?: string;
  notify_on?: string;
  verify_backup?: boolean;
  adaptive_enabled?: boolean;
  auto_include_containers?: boolean;
  container_image_digest_only?: boolean;
  encryption?: string;
  retry_max_override?: string | number | null;
  retry_delays_override?: string | null;
  anomaly_sensitivity?: string;
  max_parallel_uploads?: number;
  backup_type_chain?: string;
  created_at?: string;
  items: MockJobItem[];
  baseline?: { job_id: number; sample_count: number };
  /** Items only retained restore points still hold (GET /jobs?history=true, #669). */
  historical_items?: { item_name: string; item_type: string; last_backup_at?: string; restore_points?: number; has_icon?: boolean }[];
  /** The job's explicit Notification Channel selection; absent when it notifies every enabled channel. */
  notification_channel_ids?: number[];
  /** GET /jobs/{id}: Destinations holding the job's Restore Points; defaults to its mock Restore Points' (#857). */
  restore_point_destinations?: { storage_dest_id: number; storage_dest_name: string; restore_point_count: number }[];
  /** GET /jobs/{id}: non-blocking advisories, such as restore_points_on_former_destination (#857). */
  advisories?: { code: string; severity: string; message: string }[];
  /** Secondary Destinations of a fan-out job (#803). */
  secondary_destinations?: { storage_dest_id: number; [key: string]: unknown }[];
}

export interface MockStorageDestination {
  id: number;
  name: string;
  type: string;
  path?: string;
  config: string;
  free_space_bytes: number;
  total_space_bytes: number;
  is_connected: boolean;
  dedup_enabled?: boolean;
  backup_database_enabled?: boolean;
  stage_beside_destination?: boolean;
  counts_as_offsite?: boolean | null;
  health_check_on_demand?: boolean;
  offsite?: boolean;
  last_health_check_at?: string;
  last_health_check_status?: string;
  last_health_check_error?: string;
  breaker_state?: string;
  breaker_opened_at?: string;
  consecutive_failures?: number;
  capacity?: MockCapacity | null;
  /** What the type supports (#1123); defaults to the daemon's answer for it. */
  supports?: Record<string, boolean>;
}

/**
 * A Destination's capacity as GET /storage serves it: every field is always
 * present (0 or '' when unknown, internal/api/handlers/storage.go). Pinned by
 * tests/contracts/daemon-shapes.json (#890).
 */
export interface MockCapacity {
  total_bytes: number;
  used_bytes: number;
  free_bytes: number;
  probed_at: string;
  source: string;
  error: string;
}

/** Build a capacity payload; `used` defaults to total minus free, like statfs. */
export function mockCapacity(total: number, free: number, overrides: Partial<MockCapacity> = {}): MockCapacity {
  return {
    total_bytes: total,
    used_bytes: Math.max(0, total - free),
    free_bytes: free,
    probed_at: '2026-11-10T12:00:00Z',
    source: 'statfs',
    error: '',
    ...overrides,
  };
}

/**
 * Factory creating initial test backup jobs for isolated test sessions.
 */
export const createInitialMockJobs = (): MockJob[] => [
  {
    id: 1,
    name: 'Docker & Appdata',
    description: 'Production container backup',
    target_type: 'container',
    storage_target_id: 1,
    storage_dest_id: 1,
    schedule: '0 2 * * *',
    status: 'idle',
    enabled: true,
    item_count: 2,
    retention_count: 5,
    retention_days: 30,
    keep_daily: 7,
    keep_weekly: 4,
    keep_monthly: 12,
    compression: 'zstd',
    container_mode: 'one_by_one',
    vm_mode: 'snapshot',
    notify_on: 'failure',
    verify_backup: true,
    encryption: 'none',
    backup_type_chain: 'full',
    created_at: '2026-09-01T00:00:00Z',
    items: [
      // latest_restore_point matches mockJob1Points (#927).
      { id: 101, job_id: 1, item_type: 'container', type: 'container', item_name: 'plex', name: 'plex', settings: '{}', has_icon: true,
        latest_restore_point: { created_at: '2026-10-01T02:00:00Z', verified: false, out_of_date: true } },
      { id: 102, job_id: 1, item_type: 'container', type: 'container', item_name: 'nextcloud', name: 'nextcloud', settings: '{}', has_icon: false,
        latest_restore_point: { created_at: '2026-10-01T02:00:00Z', verified: false, out_of_date: true } },
    ],
    baseline: { job_id: 1, sample_count: 5 },
  },
  {
    id: 2,
    name: 'VM Backups',
    description: 'Virtual machines backup',
    target_type: 'vm',
    storage_target_id: 1,
    storage_dest_id: 1,
    schedule: '0 3 * * 0',
    status: 'idle',
    enabled: true,
    item_count: 1,
    retention_count: 3,
    retention_days: 14,
    compression: 'zstd',
    container_mode: 'one_by_one',
    vm_mode: 'snapshot',
    notify_on: 'failure',
    verify_backup: true,
    encryption: 'none',
    backup_type_chain: 'full',
    created_at: '2026-09-05T00:00:00Z',
    items: [
      { id: 201, job_id: 2, item_type: 'vm', type: 'vm', item_name: 'home-assistant', name: 'home-assistant', settings: '{}', has_icon: true,
        latest_restore_point: { created_at: '2026-10-01T03:00:00Z', verified: false, out_of_date: true } },
    ],
    baseline: { job_id: 2, sample_count: 3 },
  },
];

export const mockJob1Points = [
  {
    id: 1001,
    job_id: 1,
    job_name: 'Docker & Appdata',
    backup_type: 'full',
    created_at: '2026-10-01T02:00:00Z',
    size_bytes: 10737418240,
    chain_depth: 1,
    metadata: JSON.stringify({
      encryption: 'none',
      item_sizes: { plex: 5368709120, nextcloud: 5368709120 },
    }),
  },
];

export const mockJob2Points = [
  {
    id: 2001,
    job_id: 2,
    job_name: 'VM Backups',
    backup_type: 'full',
    created_at: '2026-10-01T03:00:00Z',
    size_bytes: 21474836480,
    chain_depth: 1,
    metadata: JSON.stringify({
      encryption: 'none',
      item_sizes: { 'home-assistant': 21474836480 },
    }),
  },
];

/**
 * Tar-index listing returned for an item's restore-point contents.
 */
// The per-item write targets (#716) for the mock containers and
// VM. A custom destination remaps each data path under it, as the server does.
export const mockWriteTargets = (name: string, destination: string) => {
  const under = (path: string) => destination ? `${destination.replace(/\/+$/, '')}/${path.split('/').pop()}` : path;
  const containers: Record<string, string> = { plex: '/mnt/user/appdata/plex', nextcloud: '/mnt/user/appdata/nextcloud' };
  if (containers[name]) {
    return { name, type: 'container', status: 'resolved', write_targets: [
      { kind: 'volume', path: under(containers[name]), mount: '/config', clearable: true },
      { kind: 'template', path: `/boot/config/plugins/dockerMan/templates-user/my-${name}.xml` },
    ] };
  }
  if (name === 'home-assistant') {
    return { name, type: 'vm', status: 'resolved', write_targets: [
      { kind: 'disk', path: under('/mnt/user/domains/home-assistant/vdisk1.img'), mount: 'vda' },
      { kind: 'nvram', path: under('/etc/libvirt/qemu/nvram/home-assistant_VARS-pure-efi.fd') },
      { kind: 'domain', name },
    ] };
  }
  return null;
};

export const mockRestorePointContents = (item: string) => ({
  version: 1,
  archive: `${item}.tar.zst`,
  files: [
    { path: 'config/settings.xml', size: 2048, mode: '0644', modtime: '2026-10-01T02:00:00Z', is_dir: false },
    { path: 'config/database.db', size: 1048576, mode: '0644', modtime: '2026-10-01T02:00:00Z', is_dir: false },
    { path: 'config/current.log', size: 0, mode: '0777', modtime: '2026-10-01T02:00:00Z', is_symlink: true },
  ],
});

/** A PBS keyfile without a passphrase, and the fingerprint of its key. */
export const MOCK_KEY_FINGERPRINT = Array(32).fill('b2').join(':');
export const MOCK_KEYFILE = JSON.stringify({ kdf: null, data: 'bW9jaw==', fingerprint: MOCK_KEY_FINGERPRINT });

/** The one backup that another Vault server left on the mock Proxmox Backup Server. */
export const MOCK_PBS_BACKUP = {
  storage_path: 'host/tower-1a2b3c4d-job-7/2026-10-01T02:00:00Z',
  job_name: 'Documents',
  job_id: 7,
  server_id: 'tower-1a2b3c4d',
  server_name: 'Tower',
  this_server: false,
  signed: false,
  unsigned: false,
  backup_type: 'full',
  encryption: 'none',
  created_at: '2026-10-01T02:00:00Z',
  size_bytes: 1048576,
  items: [{ name: 'docs', type: 'folder' }],
  items_total: 1,
  items_missing: 0,
};

/** The daemon works out the fingerprint of a keyfile, and drops what is empty. */
function mockPBSConfig(config: Record<string, unknown>): string {
  const { encryption_key: key, encryption_key_passphrase: passphrase, encryption_key_fingerprint: _, ...rest } = config;
  delete rest[rest.username ? 'token_secret' : 'password']; // the login that is not used
  if (!key) return JSON.stringify(rest);
  return JSON.stringify({
    ...rest, encryption_key: key, ...(passphrase ? { encryption_key_passphrase: passphrase } : {}),
    encryption_key_fingerprint: JSON.parse(String(key)).fingerprint,
  });
}

/** Restore Points belong to the login that made them, as in pbsdest.OwnerChange (#1130). */
function ownerWarnings(before: Record<string, unknown>, after: Record<string, unknown>): string[] {
  const [from, to] = [before, after].map((c) => String(c.username || c.token_id || ''));
  if (!from || !to || from === to || (!to.includes('!') && from.startsWith(`${to}!`))) return [];
  return [`The Restore Points of this Destination were made with the login ${from}. Proxmox Backup Server keeps it as the owner of the backup groups, so ${to} cannot use them. Select Change Owner for these groups in Proxmox Backup Server (Datastore, Content), or the next backup fails and the Restore Points cannot be restored.`];
}

const keyfileInUse = (names: string[]) =>
  `the PBS keyfile cannot be removed or replaced, because these encrypted Jobs use the Destination: ${names.map((n) => JSON.stringify(n)).join(', ')}. To use another keyfile, add a second Proxmox Backup Server Destination`;

export const MOCK_PBS_FINGERPRINT = Array(32).fill('a1').join(':');
const MOCK_PBS_UNTRUSTED = `The certificate of the server is not trusted, and no fingerprint is set. The server presented ${MOCK_PBS_FINGERPRINT}. Enter this fingerprint only if Proxmox Backup Server shows the same one under Dashboard, Show Fingerprint.`;

/**
 * Factory creating initial test storage targets for isolated test sessions.
 */
export const createInitialMockStorage = (): MockStorageDestination[] => [
  {
    id: 1,
    name: 'Local Array Backup',
    type: 'local',
    path: '/mnt/user/backups',
    config: JSON.stringify({ path: '/mnt/user/backups', bandwidth_limit_mbps: 0 }),
    free_space_bytes: 1000000000000,
    total_space_bytes: 4000000000000,
    is_connected: true,
    dedup_enabled: true,
    backup_database_enabled: true,
    stage_beside_destination: false,
    capacity: mockCapacity(4000000000000, 1000000000000),
  },
  {
    id: 2,
    name: 'Offsite S3',
    type: 's3',
    path: 'vault-backups',
    config: JSON.stringify({ bucket: 'vault-backups', region: 'us-east-1', endpoint: 'https://s3.example.com' }),
    free_space_bytes: 0,
    total_space_bytes: 0,
    is_connected: true,
    dedup_enabled: true,
    backup_database_enabled: false,
    stage_beside_destination: false,
    // Object storage has no quota: total and free are 0 and used is the prefix's object total.
    capacity: mockCapacity(0, 0, { used_bytes: 250000000000, source: 's3-list-sum' }),
  },
  {
    id: 3,
    name: 'Backup NAS',
    type: 'sftp',
    path: '/backups',
    config: JSON.stringify({ host: 'nas.example.com', port: 22, path: '/backups' }),
    free_space_bytes: 0,
    total_space_bytes: 0,
    is_connected: true,
    dedup_enabled: false,
    backup_database_enabled: false,
    stage_beside_destination: false,
    capacity: mockCapacity(0, 0, { source: '', error: 'statvfs not supported by server' }),
  },
];

/**
 * `count` completed backup runs of job 1, newest first like GET /history:
 * run `count` started most recently and run 1 first, one hour apart.
 */
export function createMockHistoryRuns(count: number, from = Date.UTC(2026, 9, 30, 12)): Record<string, unknown>[] {
  return Array.from({ length: count }, (_, i) => {
    const id = count - i;
    const started = new Date(from - i * 3_600_000);
    return {
      id,
      job_id: 1,
      run_type: 'backup',
      status: 'completed',
      backup_type: 'full',
      items_total: 1,
      items_done: 1,
      items_failed: 0,
      size_bytes: 1024 ** 3,
      log: JSON.stringify([{ name: `item-${id}`, type: 'container', status: 'completed' }]),
      started_at: started.toISOString(),
      completed_at: new Date(started.getTime() + 60_000).toISOString(),
    };
  });
}

/** The daemon's check of a repository this server's key does not open (dedup.UnlockHint). */
function mockRepositoryKeyCheck(passphrase: string | undefined, supplied: string) {
  const check = { id: 'decryptable', label: 'Decryptable' };
  const sealed = 'This Deduplicated Destination was made with a different Server Key';
  if (passphrase === undefined) {
    return { ...check, status: 'fail', code: 'no_recovery_copy', detail: `${sealed} and has no recovery copy of its key, so a Backup Passphrase cannot open it. Restore the original vault.key.` };
  }
  if (!supplied) {
    return { ...check, status: 'fail', code: 'passphrase_required', detail: `${sealed}. Enter the Backup Passphrase that was set when its backups ran, or restore the original vault.key.` };
  }
  if (supplied !== passphrase) {
    return { ...check, status: 'fail', code: 'passphrase_wrong', detail: `${sealed}, and the Backup Passphrase is wrong. Enter the one that was set when its backups ran, or restore the original vault.key.` };
  }
  return { ...check, status: 'ok', detail: 'the Backup Passphrase opens the deduplicated storage' };
}

export interface VaultMockOptions {
  restoreRequestFixtures?: boolean;
  restoreRequestRun?: () => Record<string, unknown>;
  /** Body served for GET /runner/status; defaults to an idle runner. */
  runnerStatus?: Record<string, unknown> | (() => Record<string, unknown>);
  /** Serve a persisted run or an HTTP error from GET /runs/:id. */
  runResult?: (id: number) => Record<string, unknown> | number | Promise<Record<string, unknown> | number>;
  /** Report replica mode from GET /health, so the UI runs read-only. */
  replica?: boolean;
  /** Body served for GET /replication; defaults to no targets. */
  replicationSources?: Record<string, unknown>[];
  /** Body served for GET /health/summary; defaults to one with no backup counters. */
  healthSummary?: Record<string, unknown>;
  /** Jobs to start from; defaults to createInitialMockJobs(). */
  jobs?: MockJob[];
  /** Storage destinations to start from; defaults to createInitialMockStorage(). */
  storage?: MockStorageDestination[];
  /** Runs served by the history endpoints; defaults to one success, one failure and a restore. */
  historyRuns?: Record<string, unknown>[];
  /** Anomalies served by GET /anomalies; defaults to one open size spike. */
  anomalies?: Record<string, unknown>[];
  /** Notification Channels to start from; defaults to the built-in Unraid channel only. */
  notificationChannels?: Record<string, unknown>[];
  /**
   * Body served for GET /history/trend; defaults to mockHistoryTrend(). Opt in
   * to serve a malformed payload the daemon never sends (#882).
   */
  historyTrend?: (period: string, metric: string) => Record<string, unknown>;
  /**
   * Rows served by the Logs endpoints instead of createMockActivity()'s
   * (GET /activity honours limit, before_id and category, newest first).
   * Build them with mockActivityEntry() and mockRunDetails() (#914).
   */
  activity?: MockActivityEntry[];
  /** Run-log lines by run id for GET /runs/{id}/logs; pairs with `activity`. */
  runLogs?: Record<number, MockRunLogEntry[]>;
  /**
   * Serve every Restore Point from a Deduplicated Destination that another
   * server made. Pre-flight, write targets and the import of an encrypted
   * backup then pass only with `passphrase`; without one the Destination has
   * no recovery copy, so no passphrase opens it (#1013).
   */
  lockedRepository?: { passphrase?: string };
  /** Mount sessions served by GET /mounts and GET /mounts/{id}; defaults to none. */
  mounts?: Record<string, unknown>[];
  /** Restore Drill runs served by GET /jobs/{id}/drills and GET /jobs/{id}/drills/{drid}; defaults to none. */
  drills?: Record<string, unknown>[];
  /** More container names for GET /containers to discover, after the default three (#947). */
  extraContainers?: string[];
  /**
   * Serve a generated history instead of the default Logs fixture, built on
   * first request: `{ runs: 250, linesPerRun: 120 }` is about 2,000 activity
   * rows and 30,000 run-log lines, the size of a busy server's (#914).
   * See createMockActivityHistory().
   */
  activityHistory?: MockActivityHistory;
  /** Drill Targets served in GET /recovery/drills (#856); defaults to none. */
  drillTargets?: MockDrillTarget[];
  /** Items served in GET /recovery/drills; defaults to none. */
  recoveryDrillItems?: Record<string, unknown>[];
  /**
   * Drill Targets a running Restore Drill holds, by container name: DELETE
   * answers 409 like internal/drill.ErrDrillTargetInUse (#856).
   */
  drillTargetsInUse?: string[];
  /**
   * Drill Targets an interrupted Restore Drill has not yet put back, by
   * container name: DELETE answers 409 like
   * internal/drill.ErrDrillTargetRecoveryPending (#856).
   */
  drillTargetsRecoveryPending?: string[];
}

/** A Drill Target as the daemon serves it (internal/db/drill_target_repo.go, #856). */
export interface MockDrillTarget {
  id: number;
  container_name: string;
  container_id: string;
  db_kind: string;
  confirmed_at: string;
  created_at: string;
}

export function mockDrillTarget(overrides: Partial<MockDrillTarget> = {}): MockDrillTarget {
  return {
    id: 1, container_name: 'pg-drill', container_id: 'c0ffee9001', db_kind: 'postgres',
    confirmed_at: '2026-12-20T01:00:00Z', created_at: '2026-12-20T01:00:00Z', ...overrides,
  };
}

/**
 * An item of GET /recovery/drills drilled into a Drill Target (#856), as
 * internal/db.DrillItemStatus serves it. Pinned by
 * tests/contracts/daemon-shapes.json.
 */
export function mockRecoveryDrillItem(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  const outcome = {
    drill_run_id: 4, restore_point_id: 9, restore_point_created_at: '2026-12-12T02:00:00Z', drilled_at: '2026-12-13T09:00:00Z',
    status: 'passed', db_engine: 'postgres', probe_detail: 'PostgreSQL: dump replayed; 2 databases listed', error_summary: '',
    image_ref: 'postgres:16 (image 0123456789ab)', designated_container: 'pg-drill', target_changed: true,
  };
  return { job_id: 1, job_name: 'Docker & Appdata', item_name: 'postgres', dump_kind: 'postgres', latest: outcome, last_passed: outcome, ...overrides };
}

const DRILL_KINDS = ['postgres', 'mysql', 'mariadb', 'mongodb', 'redis', 'valkey'];
const DRILL_KIND_LABELS: Record<string, string> = {
  postgres: 'PostgreSQL', mysql: 'MySQL', mariadb: 'MariaDB', mongodb: 'MongoDB', redis: 'Redis', valkey: 'Valkey',
};
const drillFamily = (k: string) => ({ mariadb: 'mysql', valkey: 'redis' } as Record<string, string>)[k] ?? k;

/** validContainerName in internal/api/handlers/drill_targets.go. */
function validDrillContainerName(name: string): boolean {
  return name.length > 0 && name.length <= 255 && /^[A-Za-z0-9][A-Za-z0-9_.-]*$/.test(name);
}

/** DetectDatabaseByImage's image rule, enough for the mock's fixtures. */
function mockImageKind(image: string): string {
  const repo = image.split('@')[0].replace(/:[^/:]*$/, '').split('/').pop() ?? '';
  return DRILL_KINDS.find((k) => repo === k || repo === `${k}ql` || (k === 'postgres' && repo === 'postgresql')) ?? '';
}

/**
 * jobs.Intake.checkDrillTargets (internal/jobs/validate.go, #856): a Drill
 * Target is never a Job's container item, and an item's drill_target names a
 * designated container of its database family. Returns the 400 message.
 */
export function checkMockDrillTargets(items: { item_type?: string; type?: string; item_name?: string; name?: string; settings?: unknown }[], targets: MockDrillTarget[]): string | null {
  for (const item of items) {
    const type = item.item_type ?? item.type ?? '';
    const name = item.item_name ?? item.name ?? '';
    if (type === 'container' && targets.some((t) => t.container_name === name)) {
      return `${name} is a drill target: Restore Drills replace its data, so a Job cannot back it up; remove it as a drill target in Disaster Recovery first`;
    }
    let settings: Record<string, unknown> = {};
    try {
      settings = typeof item.settings === 'string' ? JSON.parse(item.settings || '{}') : (item.settings as Record<string, unknown>) ?? {};
    } catch {
      continue;
    }
    const v = settings?.drill_target;
    if (v === undefined || v === null) continue;
    if (typeof v !== 'string') return `drill_target for ${name} must be a container name`;
    if (v === '') continue;
    if (type !== 'container') return `drill_target for ${name}: only a container item has a drill target`;
    if (v.length > 255 || !validDrillContainerName(v)) return `drill_target for ${name} must be a container name`;
    if (typeof settings.drill_image === 'string' && settings.drill_image !== '') return `${name} has a drill image and a drill target; choose one`;
    if (v === name) return `${name} cannot be its own drill target`;
    const target = targets.find((t) => t.container_name === v);
    if (!target) return `drill_target for ${name}: ${v} is not a drill target; add it in Disaster Recovery first`;
    const kind = (typeof settings.database_kind === 'string' && settings.database_kind) || mockImageKind(String(settings.image ?? ''));
    if (kind && drillFamily(kind) !== drillFamily(target.db_kind)) {
      return `drill_target for ${name}: ${v} is a drill target for ${target.db_kind} dumps, not ${kind}`;
    }
  }
  return null;
}

type MockStoredItem = { item_type?: string; item_name?: string };

/**
 * The daemon's refusal of two items stored in one backup folder, or null:
 * jobs.checkSharedStorageFolders (internal/jobs/intake.go, #1045). A clash the
 * saved Job already has is let through.
 */
export function checkMockSharedFolders(items: MockStoredItem[], saved: MockStoredItem[] = []): string | null {
  const known = saved.map((i) => i.item_name).filter((name, n, all) => all.indexOf(name) !== n);
  const owners = new Map<string | undefined, MockStoredItem>();
  for (const item of items) {
    const owner = owners.get(item.item_name);
    if (!owner) {
      owners.set(item.item_name, item);
    } else if (known.includes(item.item_name)) {
      known.splice(known.indexOf(item.item_name), 1);
    } else {
      return `${owner.item_type} "${owner.item_name}" and ${item.item_type} "${item.item_name}" would be stored in the same backup folder, and one would replace the other; give one of them another name or remove it`;
    }
  }
  return null;
}

const TREND_PERIOD_BUCKET: Record<string, string> = { '7d': 'run', '5w': 'day', '30d': 'day', '90d': 'day', '6m': 'week', '1y': 'week' };

/**
 * GET /history/trend as the daemon serves it (internal/api/handlers/history.go):
 * size buckets carry total_bytes and per-category bytes; duration buckets carry
 * the average run duration and run count; metric=runs has one point per Backup
 * Run that made a backup. Pinned by
 * tests/contracts/daemon-shapes.json (#890).
 */
export function mockHistoryTrend(period = '30d', metric = 'size'): Record<string, unknown> {
  const GB = 1024 ** 3;
  const days = ['2026-10-01', '2026-10-02', '2026-10-03', '2026-10-04'];
  if (metric === 'runs') {
    return { period, bucket: 'run', metric, points: days.map((day, i) => ({ start: `${day}T02:00:00Z`, job_id: 1, status: 'success', total_bytes: (i + 3) * GB })) };
  }
  const points = days.map((day, i) => (metric === 'duration'
    ? { start: `${day}T00:00:00Z`, avg_duration_seconds: 180 + i * 15, run_count: 2 }
    : { start: `${day}T00:00:00Z`, total_bytes: (i + 3) * GB, categories: { containers: GB, vms: (i + 2) * GB } }));
  return { period, bucket: TREND_PERIOD_BUCKET[period] ?? 'day', metric, points };
}

/**
 * GET /health/summary as the daemon serves it (internal/api/handlers/health.go):
 * every counter, key list and nested object is always present. By default every
 * mocked job item is protected by a recent Restore Point and setup is complete.
 * Pinned by tests/contracts/daemon-shapes.json (#890).
 */
export function mockHealthSummary(jobs: MockJob[], ignoredKeys: string[] = []): Record<string, unknown> {
  const ignored = new Set(ignoredKeys);
  const keys = [...new Set(jobs.flatMap((j) => (j.items ?? []).map((i) => `${i.item_type}:${i.item_name}`)))]
    .filter((k) => !ignored.has(k))
    .sort();
  const lastBackup = '2026-11-10T12:00:00Z';
  // The daemon's step list (internal/health/checklist.go), all complete.
  const steps = [
    { id: 'first_clean_backup', title: 'First clean Backup Run', href: '/jobs', action: 'Go to Jobs' },
    { id: 'offsite_copy', title: 'Offsite copy configured', href: '/storage', action: 'Go to Storage' },
    { id: 'alerts', title: 'Alerts configured', href: '/settings/notifications', action: 'Set up alerts' },
    { id: 'recovery_key', title: 'Recovery key protected', href: '/settings/security', action: 'Protect the key' },
    { id: 'dr_kit', title: 'Disaster Recovery Kit exported', href: '/recovery/dr-kit', action: 'Export the kit' },
  ].map((step) => ({ ...step, description: `${step.title}.`, complete: true }));
  return {
    health_score: 100,
    success_rate: 100,
    last_success_at: lastBackup,
    recent_success: 5,
    recent_failed: 0,
    recent_partial: 0,
    recent_skipped: 0,
    recent_cancelled: 0,
    outstanding_failed: 0,
    outstanding_partial: 0,
    outstanding_skipped: 0,
    outstanding_cancelled: 0,
    total_items: keys.length,
    protected_items: keys.length,
    up_to_date_items: keys.length,
    out_of_date_items: 0,
    pending_items: 0,
    protection_pct: keys.length ? 100 : 0,
    protected_keys: keys,
    out_of_date_keys: [],
    pending_keys: [],
    ignored_keys: ignoredKeys,
    item_last_backup_at: Object.fromEntries(keys.map((k) => [k, lastBackup])),
    stale_jobs: [],
    server_key_at_risk: false,
    no_offsite_copy: false,
    offsite_copy: { acknowledged: false, no_offsite_copy: false, offsite_restore_points: 2, read_only: false, retained_restore_points: 4 },
    dead_mans_switch: { delivery_errors: 0, enabled_jobs: 0, global_enabled: false, global_status: '' },
    dead_mans_switch_delivery_error: false,
    drills_passing: 0,
    drills_failing: 0,
    last_drill_at: null,
    setup_checklist: {
      all_complete: true,
      collapsed: true,
      completed_at: lastBackup,
      completed_steps: steps.length,
      dismissed: false,
      steps,
      total_steps: steps.length,
    },
  };
}

/** The masked-secret marker the API returns in place of a stored secret. */
export const MASKED_SECRET = '••••••••';

/** The Notification Channel event catalog, as GET /notifications/events serves it. */
export const NOTIFICATION_EVENTS = [
  { key: 'backup.success', label: 'Backup succeeded', group: 'Backups' },
  { key: 'backup.partial', label: 'Backup partly failed', group: 'Backups' },
  { key: 'backup.failure', label: 'Backup failed', group: 'Backups' },
  { key: 'backup.items_missing', label: 'Backup items missing', group: 'Backups' },
  { key: 'restore.failure', label: 'Restore failed', group: 'Restores' },
  { key: 'anomaly', label: 'Anomaly detected', group: 'Anomalies' },
];

/** The built-in Unraid channel as a fresh install has it. */
export function mockUnraidChannel(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    id: 1, name: 'Unraid', type: 'unraid', enabled: true, builtin: true,
    events: ['backup.partial', 'backup.failure', 'restore.failure', 'anomaly'],
    min_anomaly_severity: '', config: {}, credentials_locked: false, warnings: [], job_count: 0,
    last_sent_at: null, last_error: '', last_error_at: null,
    created_at: '2026-09-01T00:00:00Z', updated_at: '2026-09-01T00:00:00Z', ...overrides,
  };
}

/** Items the mock serves an icon for; discovery and job items say has_icon: true for these (#939). */
export const MOCK_ITEMS_WITH_ICONS = new Set(['container:plex', 'vm:home-assistant']);

// A 1×1 transparent PNG.
const MOCK_ICON_PNG = Buffer.from(
  'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=',
  'base64',
);

/**
 * Intercepts Vault API endpoints to provide deterministic, hermetic responses for Playwright tests.
 */
export async function setupVaultMockApi(page: Page, options: VaultMockOptions = {}) {
  // Local state per page session
  let jobsList = options.jobs ?? createInitialMockJobs();
  const importedPaths = new Set<string>();
  let drillTargets: MockDrillTarget[] = (options.drillTargets ?? []).map((t) => ({ ...t }));
  let nextDrillTargetId = drillTargets.reduce((max, t) => Math.max(max, t.id), 0) + 1;
  // The containers GET /containers discovers, as Docker would describe them
  // to the Drill Target checks (#856).
  const mockDrillContainers = (): Record<string, { id: string; kind: string; image: string }> => ({
    postgres: { id: 'c0ffee0003', kind: 'postgres', image: 'postgres:15' },
    ...Object.fromEntries((options.extraContainers ?? []).map((n, i) => [n, { id: `c0ffee1${String(i).padStart(3, '0')}`, kind: mockImageKind(`${n}:latest`), image: `${n}:latest` }])),
  });
  let storageList = options.storage ?? createInitialMockStorage();
  let nextJobId = 3;
  let nextStorageId = 4;

  const logStore = createMockLogs(options);

  let healthSummary = options.healthSummary;
  let historyRuns: Record<string, unknown>[] = options.historyRuns ?? [
    {
      id: 901,
      job_id: 1,
      run_type: 'backup',
      status: 'completed',
      backup_type: 'full',
      started_at: '2026-10-01T02:00:00Z',
      completed_at: '2026-10-01T02:15:00Z',
      items_total: 2,
      items_done: 2,
      size_bytes: 10737418240,
      duration_seconds: 900,
      log: '[INFO] Backup completed successfully\n[INFO] 120 files scanned\n[INFO] Deduplication savings 53%',
    },
    {
      id: 902,
      job_id: 2,
      run_type: 'backup',
      status: 'failed',
      backup_type: 'full',
      started_at: '2026-10-02T03:00:00Z',
      completed_at: '2026-10-02T03:05:00Z',
      items_total: 1,
      items_failed: 1,
      size_bytes: 0,
      duration_seconds: 300,
    },
    {
      id: 903,
      job_id: 1,
      run_type: 'restore',
      status: 'completed',
      backup_type: 'full',
      // An item that needs a missing Docker network is restored with a warning (#1004).
      log: JSON.stringify([{
        name: 'plex', type: 'container', status: 'ok',
        warnings: ['Docker network "media" does not exist on this server. Create it, or plex cannot start.'],
      }]),
      started_at: '2026-09-30T04:00:00Z',
      completed_at: '2026-09-30T04:02:00Z',
      items_total: 1,
      items_done: 1,
      size_bytes: 1048576,
      duration_seconds: 120,
    },
  ];

  let anomaliesList: Record<string, unknown>[] = options.anomalies ?? [
    {
      id: 1,
      fingerprint: 'size_spike:job:1',
      detector: 'size_spike',
      scope_kind: 'job',
      scope_id: 1,
      summary: 'Backup size spike above baseline',
      details: '{}',
      severity: 'warning',
      state: 'open',
      metric: 'size_bytes',
      expected: 5368709120,
      observed: 10737418240,
      deviation: 4.2,
      first_seen_at: '2026-10-05T02:00:00Z',
      last_seen_at: '2026-10-05T02:00:00Z',
    },
  ];

  let ignoredItems: { item_type: string; item_name: string; created_at: string }[] = [];

  // Notification Channels and the Global Dead Man's Switch (#783, #788).
  // Secret config values are masked on the way out; the masked marker on the
  // way in keeps the stored value, as the API does.
  const channelSecrets = ['webhook_url', 'token', 'password', 'user_key', 'auth_header', 'secret'];
  let notificationChannels: Record<string, any>[] = (options.notificationChannels ?? [mockUnraidChannel()]).map((c) => ({ ...c }));
  let nextChannelId = Math.max(1, ...notificationChannels.map((c) => Number(c.id))) + 1;
  const maskChannel = (c: Record<string, any>) => ({
    ...c,
    config: Object.fromEntries(Object.entries(c.config ?? {}).map(([k, v]) => [k, channelSecrets.includes(k) && v ? MASKED_SECRET : v])),
  });
  const mergeChannelConfig = (stored: Record<string, any>, incoming: Record<string, any> = {}) =>
    Object.fromEntries(Object.entries(incoming).map(([k, v]) => [k, v === MASKED_SECRET ? stored[k] : v]));
  let deadMansSwitch: Record<string, any> = {
    job_id: 0, configured: false, enabled: false, mode: 'healthchecks', push_url: '', interval: '15m',
    treat_partial_unhealthy: false, withhold_unhealthy: false, partial_healthy: false, credentials_locked: false,
    plaintext_http: false, last_ping_at: null, last_status: '', last_error: '', last_error_at: null,
    modes: ['healthchecks', 'uptime_kuma', 'generic'], intervals: ['5m', '15m', '30m', '1h', '6h', '24h'],
  };
  // Per-job switches carry no interval: they ping when the job's run finishes.
  const jobSwitches = new Map<number, Record<string, any>>();
  const jobSwitch = (jobId: number): Record<string, any> => jobSwitches.get(jobId) ?? {
    job_id: jobId, configured: false, enabled: false, mode: 'healthchecks', push_url: '',
    treat_partial_unhealthy: false, withhold_unhealthy: false, partial_healthy: false, credentials_locked: false,
    plaintext_http: false, last_ping_at: null, last_status: '', last_error: '', last_error_at: null,
    modes: deadMansSwitch.modes,
  };

  let apiKeySet = true;
  let settingsState: Record<string, string> = {
    retention_days: '30',
    theme: 'dark',
    style: 'default',
    backup_targets: '1',
    notification_discord: 'false',
    log_level: 'info',
    max_parallel_uploads: '3',
    upload_throttle_mbps: '0',
    anomalies_enabled: 'true',
    replication_enabled: 'true',
  };

  try {
    await page.routeWebSocket('**/api/v1/ws', () => {
      // Keep WebSocket mock open without throwing
    });
  } catch {
    // Graceful fallback if routeWebSocket is not supported
  }

  const review = {
    id: 'review-replace', status: 'pending', requester_name: 'Recovery assistant', job_name: 'Folder backups',
    item: { item_name: 'replace fixture', item_type: 'folder' },
    restore_point: { id: 42, job_id: 5, created_at: '2026-11-10T12:00:00Z', backup_type: 'full' },
    review_link: '/plugins/vault/include/app.php#/restore?request=review-replace',
    created_at: '2026-11-11T12:00:00Z', expires_at: '2026-11-12T12:00:00Z',
    chain: { status: 'confirmed', steps: [
      { restore_point_id: 42, backup_type: 'full', membership: 'confirmed', item_type_evidence: 'confirmed', artifacts: 'confirmed', data_required: true },
    ] },
    membership: 'confirmed', item_type_evidence: 'confirmed', verification: { status: 'none', verified_during_backup: null },
    target_choice: 'alternate', resolved_path: '/mnt/user/recovery/fixture', write_mode: 'replace', effective_write_mode: 'replace',
    effects: ['clear_target_contents', 'write_backed_up_entries'], warnings: ['unverified_backup'],
    eligible_for_approval: true, ineligibility_reasons: [],
  };
  const merge = {
    ...review, id: 'review-merge', item: { item_name: 'merge fixture', item_type: 'folder' },
    review_link: '/plugins/vault/include/app.php#/restore?request=review-merge',
    resolved_path: '/mnt/user/recovery/merge', write_mode: 'merge', effective_write_mode: 'merge',
    effects: ['overwrite_matching_entries', 'keep_unrelated_entries'],
    eligible_for_approval: false, ineligibility_reasons: ['chain_unconfirmed'],
  };
  // A run the history fixtures know but the log fixture has no lines for has
  // an empty log, as on the daemon; any other run is unknown and answers 404.
  const logs: MockLogs = {
    ...logStore,
    runLog: (runId) => logStore.runLog(runId) ?? (historyRuns.some((run) => Number(run.id) === runId) ? [] : undefined),
  };
  // The jobs that use a destination, as GET /storage/{id}/jobs lists them.
  const dependentJobs = (destId: number) => {
    const ref = (j: MockJob) => ({ id: j.id, name: j.name });
    const primary = jobsList.filter((j) => j.storage_dest_id === destId).map(ref);
    const secondary = jobsList
      .filter((j) => (j.secondary_destinations ?? []).some((d) => Number(d.storage_dest_id) === destId))
      .map(ref);
    return {
      job_count: primary.length + secondary.length, jobs: [...primary, ...secondary],
      primary_job_count: primary.length, primary_jobs: primary,
      secondary_job_count: secondary.length, secondary_jobs: secondary,
      // The mock's Restore Points belong to no Destination it tracks.
      restore_point_count: 0,
    };
  };
  // GET /jobs/{id} counts the job's Restore Points by Destination (#857).
  const heldRestorePoints = (job: MockJob) => {
    const points: Record<string, unknown>[] = job.id === 1 ? mockJob1Points : job.id === 2 ? mockJob2Points : [];
    const counts = new Map<number, number>();
    for (const p of points) {
      const dest = Number(p.storage_dest_id ?? job.storage_dest_id ?? 0);
      counts.set(dest, (counts.get(dest) ?? 0) + 1);
    }
    return [...counts].sort(([a], [b]) => a - b).map(([id, n]) => ({
      storage_dest_id: id, storage_dest_name: String(storageList.find((d) => d.id === id)?.name ?? ''), restore_point_count: n,
    }));
  };
  // POST /jobs and PUT /jobs/{id} answer with the saved job and its items.
  const savedJob = (job: MockJob) => ({
    ...daemonJob(job as unknown as Record<string, unknown>, 'list'),
    items: job.items.map((i) => daemonJobItem(i as unknown as Record<string, unknown>, 'single')),
  });

  await page.route('**/api/v1/**', async (route: Route, request: Request) => {
    const url = new URL(request.url());
    const path = url.pathname;
    const method = request.method();

    // Only the daemon's routes the mock declares are served (#963).
    if (!matchRoute(MOCK_ROUTES, method, path)) {
      const knownPath = ['GET', 'POST', 'PUT', 'PATCH', 'DELETE'].some((m) => matchRoute(MOCK_ROUTES, m, path));
      return knownPath
        ? route.fulfill({ status: 405, body: '' })
        : route.fulfill({ status: 404, json: { error: `Mock endpoint not found: ${method} ${path}` } });
    }

    const requestUrl = new URL(request.url());
    const requestPath = requestUrl.pathname.replace('/api/v1/restore-requests', '');
    if (requestUrl.pathname.startsWith('/api/v1/restore-requests') && request.method() === 'GET') {
      if (!options.restoreRequestFixtures) {
        return requestPath === ''
          ? route.fulfill({ json: { requests: [] } })
          : route.fulfill({ status: 404, json: { error: 'restore request not found' } });
      }
      if (requestPath === '') {
        const status = requestUrl.searchParams.get('status');
        const before = requestUrl.searchParams.get('before');
        const history = status?.split(',').includes('withdrawn');
        const requests = history
          ? [{ ...review, id: before ? 'expired' : 'withdrawn', status: before ? 'expired' : 'withdrawn',
              item: { item_name: before ? 'expired fixture' : 'withdrawn fixture', item_type: 'folder' } }]
          : [review, merge];
        return route.fulfill({ json: { requests, ...(history && !before && { next_before: 'withdrawn' }) } });
      }
      if (requestPath === '/review-replace' || requestPath === '/review-merge') {
        return route.fulfill({ json: requestPath === '/review-replace' ? { ...review, ...options.restoreRequestRun?.() } : merge });
      }
      return route.fulfill({ status: requestPath === '/denied' ? 403 : 404, json: { error: 'unavailable' } });
    }

    // Health
    if (path.endsWith('/health/summary')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(healthSummary ?? mockHealthSummary(
          jobsList,
          ignoredItems.map((i) => `${i.item_type}:${i.item_name}`).sort(),
        )),
      });
    }

    if (path.endsWith('/health')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ status: 'ok', version: '2026.09.01', commit: 'abc1234', build_date: '2026.09.01', mode: options.replica ? 'replica' : 'daemon' }),
      });
    }

    // Runner
    if (path.endsWith('/runner/status')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(typeof options.runnerStatus === 'function'
          ? options.runnerStatus()
          : options.runnerStatus ?? { active: false }),
      });
    }

    const runResultMatch = /\/runs\/(\d+)$/.exec(path);
    if (runResultMatch && method === 'GET' && options.runResult) {
      const result = await options.runResult(Number(runResultMatch[1]));
      return typeof result === 'number'
        ? route.fulfill({ status: result, json: { error: 'Run not available' } })
        : route.fulfill({ json: result });
    }
    // Without an override, serve a run from the history fixtures, or 404 like the daemon.
    if (runResultMatch && method === 'GET') {
      const run = historyRuns.find((r) => Number(r.id) === Number(runResultMatch[1]));
      return run
        ? route.fulfill({ json: daemonRun(run) })
        : route.fulfill({ status: 404, json: { error: 'run not found' } });
    }

    // Dedup key rewrap after a recovery (#451): nothing locked by default.
    // Tests override this with page.route() to simulate locked destinations.
    if (path.endsWith('/storage/dedup-keys/rewrap') && method === 'POST') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ destinations: [] }),
      });
    }

    // Off-server copy of vault.key confirmed (#714).
    if (path.endsWith('/settings/server-key/acknowledge') && method === 'POST') {
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ acknowledged: true }) });
    }

    // Server key download (#451): the raw 32-byte vault.key file.
    if (path.endsWith('/settings/server-key')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/octet-stream',
        headers: { 'Content-Disposition': 'attachment; filename="vault.key"', 'Cache-Control': 'no-store' },
        body: Buffer.alloc(32, 7),
      });
    }

    // Restore write targets: each selected container's and VM's exact host
    // paths (#716), remapped under a custom destination.
    if (/\/restore-points\/\d+\/write-targets$/.test(path)) {
      let selection: { items?: string[]; item_types?: Record<string, string>; destination?: string; passphrase?: string } = {};
      try { selection = request.postDataJSON() || {}; } catch { /* empty body */ }
      const check = options.lockedRepository && mockRepositoryKeyCheck(options.lockedRepository.passphrase, selection.passphrase || '');
      const reason = check && { no_recovery_copy: 'no_recovery_copy', passphrase_required: 'backup_metadata_locked', passphrase_wrong: 'passphrase_required' }[check.code ?? ''];
      // Several items to one custom location each get a folder there (#1037).
      const names = selection.items || [];
      const shared = !!selection.destination && names.length > 1;
      const itemDestination = (name: string) => shared ? `${selection.destination!.replace(/\/+$/, '')}/${name.split('/').pop()}` : selection.destination || '';
      const items: Record<string, unknown>[] = names.map(name => mockWriteTargets(name, itemDestination(name))).filter(item => item !== null)
        .map(item => reason ? { ...item, status: 'unavailable', reason, write_targets: [] } : item);
      for (const name of shared ? names : []) {
        const type = selection.item_types?.[name] || '';
        if (type === 'folder' || type === 'plugin') {
          items.push({ name, type, status: 'resolved', write_targets: [{ kind: 'folder', path: itemDestination(name), clearable: true }] });
        }
      }
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ items }) });
    }

    // Restore Preflight: the checks only.
    if (path.includes('/preflight')) {
      let supplied = '';
      let types: Record<string, string> = {};
      let items: string[] = [];
      let destination = '';
      try { ({ passphrase: supplied = '', item_types: types = {}, items = [], destination = '' } = request.postDataJSON() || {}); } catch { /* empty body */ }
      // The daemon checks Docker networks only for containers (#1004).
      const hasContainer = items.length === 0 || items.some((name) => (types[name] ?? mockWriteTargets(name, '')?.type) === 'container');
      const decryptable = options.lockedRepository
        ? mockRepositoryKeyCheck(options.lockedRepository.passphrase, supplied)
        : { id: 'decryptable', label: 'Decryptable', status: 'skip', detail: 'backup is not encrypted' };
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          ok: decryptable.status !== 'fail',
          checks: [
            { id: 'reachable', label: 'Storage reachable', status: 'ok', detail: 'Main Storage' },
            { id: 'present', label: 'Backup present on storage', status: 'ok', detail: '1 file' },
            ...(destination && items.length > 1 ? [{ id: 'locations', label: 'Restore locations', status: 'ok', detail: `Each item gets its own folder. ${items.map((name) => `${name}: ${destination}/${name.split('/').pop()}`).join(', ')}` }] : []),
            decryptable,
            { id: 'space', label: 'Restore staging space', status: 'ok', detail: '40.0 GiB free at /mnt/cache (cache). Estimated space for the selected items is 20.0 GiB.' },
            ...(hasContainer ? [{ id: 'networks', label: 'Docker networks', status: 'ok', detail: 'Every Docker network that the selected containers need exists.' }] : []),
          ],
        }),
      });
    }

    // Restore-point contents (partial-restore file picker). Must precede the
    // broad /restore-points branches; tests override it with page.route().
    if (/\/jobs\/\d+\/restore-points\/\d+\/contents$/.test(path)) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(mockRestorePointContents(url.searchParams.get('item') || '')),
      });
    }

    const mountPoint = path.match(/\/jobs\/(\d+)\/restore-points\/(\d+)\/mount$/);
    if (mountPoint) {
      const session = options.mounts?.[0] ?? mockMountSession({ job_id: Number(mountPoint[1]), restore_point_id: Number(mountPoint[2]) });
      return route.fulfill({ status: 201, json: session });
    }

    // Specific restore points
    if (path.includes('/jobs/1/restore-points')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(mockJob1Points.map(daemonRestorePoint)),
      });
    }

    if (path.includes('/jobs/2/restore-points')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(mockJob2Points.map(daemonRestorePoint)),
      });
    }

    if (path.includes('/restore-points')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify([]),
      });
    }

    // Restore Execution
    if (path.endsWith('/restore')) {
      let restorePointId = 1001;
      try {
        const body = request.postDataJSON();
        if (body?.restore_point_id) restorePointId = body.restore_point_id;
      } catch { /* ignore */ }

      return route.fulfill({
        status: 202,
        contentType: 'application/json',
        body: JSON.stringify({ message: 'restore started', restore_point_id: restorePointId, items: 1 }),
      });
    }

    // Item icons (#939): served only for items whose has_icon is true, and
    // 404 otherwise, as the daemon does.
    const iconMatch = path.match(/\/icons\/(container|vm)\/([^/]+)$/);
    if (iconMatch) {
      const key = `${iconMatch[1]}:${decodeURIComponent(iconMatch[2])}`;
      if (MOCK_ITEMS_WITH_ICONS.has(key)) {
        return route.fulfill({ status: 200, contentType: 'image/png', body: MOCK_ICON_PNG });
      }
      return route.fulfill({ status: 404, contentType: 'text/plain', body: '404 page not found' });
    }

    // Discovery endpoints
    if (path.endsWith('/containers')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          available: true,
          // The daemon's item shape (#939): details under settings, and
          // has_icon saying whether GET /icons serves an icon.
          items: [
            { name: 'plex', type: 'container', settings: { id: 'c0ffee0001', image: 'linuxserver/plex:latest', state: 'running' }, has_icon: true },
            { name: 'nextcloud', type: 'container', settings: { id: 'c0ffee0002', image: 'nextcloud:apache', state: 'running' }, has_icon: false },
            { name: 'postgres', type: 'container', settings: { id: 'c0ffee0003', image: 'postgres:15', state: 'running', database_kind: 'postgres' }, has_icon: false },
            ...(options.extraContainers ?? []).map((name, i) => ({
              name, type: 'container', settings: { id: `c0ffee1${String(i).padStart(3, '0')}`, image: `${name}:latest`, state: 'running' }, has_icon: false,
            })),
          ],
        }),
      });
    }

    if (path.endsWith('/vms')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          available: true,
          items: [
            { name: 'home-assistant', type: 'vm', settings: { uuid: '00000000-0000-4000-8000-000000000001', state: 'running', disk_format: 'qcow2', supports_incremental: true }, has_icon: true },
            { name: 'ubuntu-vm', type: 'vm', settings: { uuid: '00000000-0000-4000-8000-000000000002', state: 'running', disk_format: 'qcow2', supports_incremental: true }, has_icon: false },
          ],
        }),
      });
    }

    if (path.endsWith('/folders')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          available: true,
          items: [
            {
              name: 'Flash Drive', type: 'folder',
              settings: { path: '/boot', preset: 'flash', flash_scope: 'full', include_logs: false, recommended_exclusions: ['/boot/.Recycle.Bin'] },
            },
            // The daemon discovers only the Flash Drive; the Dashboard fixtures
            // (tests/helpers/backup-status.ts) count a second folder, sent in
            // the same shape.
            {
              name: 'Appdata', type: 'folder',
              settings: { path: '/mnt/user/appdata', preset: '', flash_scope: '', include_logs: false, recommended_exclusions: ['.Recycle.Bin'] },
            },
          ],
        }),
      });
    }

    if (path.endsWith('/plugins')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          available: true,
          items: [
            {
              name: 'community.applications', type: 'plugin',
              settings: {
                id: 'community.applications', display_name: 'Community Applications', plg_path: '/boot/config/plugins/community.applications.plg',
                config_dir: '/boot/config/plugins/community.applications', has_config: true,
              },
            },
          ],
        }),
      });
    }

    if (path.endsWith('/zfs')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          available: true,
          items: [
            {
              name: 'tank/appdata', type: 'zfs',
              settings: { dataset: 'tank/appdata', mountpoint: '/mnt/tank/appdata', pool: 'tank', used: 1073741824, available: 10737418240, type: 'filesystem', mounted: true },
            },
          ],
        }),
      });
    }

    if (path.endsWith('/path-exists')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ exists: true, is_dir: true }),
      });
    }

    if (path.endsWith('/browse')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          path: url.searchParams.get('path') || '/mnt',
          entries: [
            { name: 'appdata', path: '/mnt/user/appdata', is_dir: true },
            { name: 'backups', path: '/mnt/user/backups', is_dir: true },
          ],
        }),
      });
    }

    // Jobs CRUD & Actions
    if (path.endsWith('/jobs/next-runs')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          '1': '2026-10-07T02:00:00Z',
          '2': '2026-10-11T03:00:00Z',
        }),
      });
    }

    // Schedule preview (#682): fixed server-clock runs, or none for manual only.
    if (path.endsWith('/jobs/schedule-preview')) {
      const schedule = url.searchParams.get('schedule') || '';
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          runs: schedule.trim() ? ['2026-10-07T02:15:00+02:00', '2026-10-08T02:15:00+02:00', '2026-10-09T02:15:00+02:00'] : [],
          timezone: 'CEST',
          utc_offset: '+02:00',
        }),
      });
    }

    // Job Next Run
    const nextRunMatch = path.match(/\/jobs\/(\d+)\/next-run$/);
    if (nextRunMatch) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ scheduled: true, next_run: '2026-10-07T02:00:00Z' }),
      });
    }

    // Job Retention Preview
    if (path.includes('/retention-preview')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          policy_active: true,
          total_restore_points: 10,
          kept_directly: [1, 2, 3, 4],
          kept_with_ancestors: [1, 2, 3, 4, 5],
          would_delete: [6, 7, 8, 9, 10],
          server_managed: [],
        }),
      });
    }

    // Job Stale Items
    if (path.includes('/stale-items/remove')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ count: 0 }),
      });
    }
    if (path.includes('/stale-items')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ count: 0, stale_items: [] }),
      });
    }

    // Job Run Now
    const runMatch = path.match(/\/jobs\/(\d+)\/run$/);
    if (runMatch && method === 'POST') {
      const jobId = Number.parseInt(runMatch[1], 10);
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ message: `Job ${jobId} queued`, run_id: 888 }),
      });
    }

    // Job Cancel
    const cancelMatch = path.match(/\/jobs\/(\d+)\/cancel$/);
    if (cancelMatch && method === 'POST') {
      const jobId = Number.parseInt(cancelMatch[1], 10);
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ message: `Job ${jobId} cancelled` }),
      });
    }

    // Specific Job by ID
    const singleJobMatch = path.match(/\/jobs\/(\d+)$/);
    if (singleJobMatch) {
      const jobId = Number.parseInt(singleJobMatch[1], 10);
      const existingJob = jobsList.find(j => j.id === jobId);

      if (method === 'GET') {
        if (!existingJob) {
          return route.fulfill({ status: 404, contentType: 'application/json', body: JSON.stringify({ error: 'Job not found' }) });
        }
        return route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify(daemonJobDetail(existingJob as unknown as Record<string, unknown>, {
            restore_point_destinations: existingJob.restore_point_destinations ?? heldRestorePoints(existingJob),
            advisories: existingJob.advisories,
          })),
        });
      }

      if (method === 'PUT') {
        const payload = request.postDataJSON();
        const drillProblem = payload.items ? checkMockDrillTargets(payload.items, drillTargets) : null;
        if (drillProblem) return route.fulfill({ status: 400, json: { error: drillProblem } });
        if (!existingJob) return route.fulfill({ status: 404, json: { error: 'job not found' } });
        const sharedFolder = checkMockSharedFolders(payload.items ?? [], existingJob.items);
        if (sharedFolder) return route.fulfill({ status: 400, json: { error: sharedFolder } });
        const { if_updated_at: readAt, ...settings } = payload;
        if (readAt && readAt !== savedJob(existingJob).updated_at) {
          return route.fulfill({ status: 409, json: { error: 'this job was changed after you opened it, so nothing was saved' } });
        }
        Object.assign(existingJob, settings, { updated_at: new Date().toISOString() });
        // The daemon answers with the saved job and its items.
        return route.fulfill({ json: savedJob(existingJob) });
      }

      if (method === 'PATCH') {
        const patch = request.postDataJSON() ?? {};
        if (Object.keys(patch).some((k) => k !== 'name' && k !== 'enabled')) {
          return route.fulfill({ status: 400, json: { error: 'only name and enabled can be changed here; use PUT for the other settings' } });
        }
        if (!existingJob) return route.fulfill({ status: 404, json: { error: 'not found' } });
        Object.assign(existingJob, patch, { updated_at: new Date().toISOString() });
        return route.fulfill({ json: savedJob(existingJob) });
      }

      if (method === 'DELETE') {
        jobsList = jobsList.filter(j => j.id !== jobId);
        return route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({ message: 'Job deleted successfully' }),
        });
      }
    }

    // Jobs Collection (List / Create)
    if (path === '/api/v1/jobs') {
      if (method === 'POST') {
        const payload = request.postDataJSON() ?? {};
        if (!String(payload.name ?? '').trim()) {
          return route.fulfill({ status: 400, json: { error: 'name is required' } });
        }
        const drillProblem = checkMockDrillTargets(payload.items || [], drillTargets);
        if (drillProblem) return route.fulfill({ status: 400, json: { error: drillProblem } });
        const sharedFolder = checkMockSharedFolders(payload.items ?? []);
        if (sharedFolder) return route.fulfill({ status: 400, json: { error: sharedFolder } });
        const createdJob: MockJob = {
          id: nextJobId++,
          name: payload.name,
          description: payload.description || '',
          storage_dest_id: payload.storage_dest_id || 1,
          schedule: payload.schedule || '0 2 * * *',
          enabled: payload.enabled ?? true,
          retention_count: payload.retention_count ?? 0,
          retention_days: payload.retention_days ?? 0,
          compression: payload.compression || 'zstd',
          encryption: payload.encryption || 'none',
          backup_type_chain: payload.backup_type_chain || 'full',
          items: payload.items || [],
          baseline: { job_id: nextJobId - 1, sample_count: 0 },
        };
        jobsList.push(createdJob);
        return route.fulfill({ status: 201, json: savedJob(createdJob) });
      }

      const view: JobView = url.searchParams.get('history') === 'true'
        ? 'history'
        : url.searchParams.get('details') === 'true' ? 'details' : 'list';
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(jobsList.map((job) => daemonJob(job as unknown as Record<string, unknown>, view))),
      });
    }

    // Storage CRUD & Operations
    // An unsaved destination's connection test: a local path that doesn't
    // exist fails, as on the daemon. A Proxmox Backup Server without a
    // certificate setting has a certificate that is not trusted.
    if (path.endsWith('/storage/test') && method === 'POST') {
      let config = '';
      if (request.postDataJSON()?.type === 'pbs') {
        const { fingerprint, ca_cert, insecure_skip_verify } = JSON.parse(request.postDataJSON().config);
        if (!fingerprint && !ca_cert && !insecure_skip_verify) return route.fulfill({ json: { success: false, error: MOCK_PBS_UNTRUSTED } });
      }
      try { config = String(request.postDataJSON()?.config ?? ''); } catch { /* empty body */ }
      return route.fulfill({
        json: config.includes('/nonexistent') ? { success: false, error: 'storage path does not exist' } : { success: true },
      });
    }

    // Google Drive sign-in (#1091): connected on the first poll.
    if (path.endsWith('/storage/gdrive') && method === 'GET') {
      return route.fulfill({ json: { built_in_client: true } });
    }
    if (path.endsWith('/storage/gdrive/connect') && method === 'POST') {
      return route.fulfill({
        json: {
          device_code: 'mock-device-code',
          user_code: 'ABCD-EFGH',
          verification_url: 'https://www.google.com/device',
          expires_in: 1800,
          interval: 1,
        },
      });
    }
    if (path.endsWith('/storage/gdrive/poll') && method === 'POST') {
      if (!request.postDataJSON()?.device_code) {
        return route.fulfill({ status: 400, json: { error: 'device_code is required' } });
      }
      return route.fulfill({ json: { status: 'connected', refresh_token: 'mock-refresh-token' } });
    }

    // Disaster Recovery Step 1's read-only dedup check (#900): plain storage
    // by default; tests that need deduplicated storage or a failed check
    // route it themselves.
    if (path.endsWith('/storage/detect-dedup') && method === 'POST') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ dedup_repository: false }),
      });
    }

    // Storage specific actions
    const storageTestMatch = path.match(/\/storage\/(\d+)\/test$/);
    if (storageTestMatch && method === 'POST') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ success: true }),
      });
    }

    const storageHealthCheckMatch = path.match(/\/storage\/(\d+)\/health-check$/);
    if (storageHealthCheckMatch && method === 'POST') {
      const id = Number(storageHealthCheckMatch[1]);
      const dest = storageList.find((d) => d.id === id);
      if (!dest) {
        return route.fulfill({
          status: 404,
          contentType: 'application/json',
          body: JSON.stringify({ error: 'not found' }),
        });
      }
      dest.last_health_check_status = 'ok';
      dest.last_health_check_error = '';
      dest.last_health_check_at = new Date().toISOString();
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ status: 'ok', error: '' }),
      });
    }

    const storageCapMatch = path.match(/\/storage\/(\d+)\/capacity-check$/);
    if (storageCapMatch && method === 'POST') {
      // A fresh probe returns storage.Capacity, which has no error field.
      const { error: _error, ...probe } = mockCapacity(4000000000000, 1000000000000, { probed_at: new Date().toISOString() });
      const dest = storageList.find((d) => d.id === Number(storageCapMatch[1]));
      if (dest) dest.capacity = { ...probe, error: '' };
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ capacity: probe }),
      });
    }

    const storageBreakerMatch = path.match(/\/storage\/(\d+)\/breaker\/close$/);
    if (storageBreakerMatch && method === 'POST') {
      const id = Number(storageBreakerMatch[1]);
      const dest = storageList.find((d) => d.id === id);
      if (dest) {
        dest.breaker_state = 'closed';
        dest.breaker_opened_at = undefined;
      }
      return route.fulfill({
        status: 204,
        body: '',
      });
    }

    const storageJobsMatch = path.match(/\/storage\/(\d+)\/jobs$/);
    if (storageJobsMatch) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(dependentJobs(Number(storageJobsMatch[1]))),
      });
    }

    const storageDedupMatch = path.match(/\/storage\/(\d+)\/dedup-stats$/);
    if (storageDedupMatch) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          enabled: true,
          total_chunks: 1500,
          total_packs: 12,
          logical_bytes: 15000000000,
          physical_bytes: 7000000000,
          wasted_bytes_estimate: 0,
          last_gc_at: '2026-10-05T00:00:00Z',
          last_gc_freed_bytes: 0,
          dedup_ratio: 15000000000 / 7000000000,
        }),
      });
    }

    const storageListFilesMatch = path.match(/\/storage\/(\d+)\/list$/);
    if (storageListFilesMatch) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify([
          { path: 'vault-manifest.json', size: 1024, is_dir: false, mod_time: '2026-10-01T02:00:00Z' },
          { path: 'backups', size: 4096, is_dir: true, mod_time: '2026-10-01T02:00:00Z' },
          { path: 'backups/backup-snapshot.tar.gz', size: 1073741824, is_dir: false, mod_time: '2026-10-01T02:15:00Z' },
        ]),
      });
    }

    const storageDownloadMatch = path.match(/\/storage\/(\d+)\/files$/);
    if (storageDownloadMatch) {
      return route.fulfill({
        status: 200,
        contentType: 'application/octet-stream',
        body: 'MOCK_VAULT_BACKUP_SNAPSHOT_CONTENT',
      });
    }

    const storageDBBackupsMatch = path.match(/\/storage\/(\d+)\/db-backups$/);
    if (storageDBBackupsMatch) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify([
          {
            path: '_vault/vault.db.20261005.gz',
            name: 'vault.db.20261005.gz',
            size: 1048576,
            encrypted: false,
            timestamp: '2026-10-05T00:00:00Z',
            is_latest: true,
          },
        ]),
      });
    }

    // A scan: one backup to import and one that a newer Vault made (#1015).
    const storageScanMatch = path.match(/\/storage\/(\d+)\/scan$/);
    if (storageScanMatch && method === 'POST') {
      if (!storageList.some((d) => d.id === Number(storageScanMatch[1]))) {
        return route.fulfill({ status: 404, json: { error: 'storage destination not found' } });
      }
      // Proxmox Backup Server: only what Vault does not have yet, and a notice when
      // there is nothing new (#1129).
      if (storageList.find((d) => d.id === Number(storageScanMatch[1]))?.type === 'pbs') {
        const isNew = !importedPaths.has(MOCK_PBS_BACKUP.storage_path);
        return route.fulfill({
          json: {
            backups: isNew ? [MOCK_PBS_BACKUP] : [],
            skipped: [],
            already_imported: isNew ? 0 : 1,
            notice: isNew ? '' : 'Vault already has every backup that Proxmox Backup Server shows. If you miss some: Proxmox Backup Server hides the backups of another login without an error.',
            next: '',
            vault_db: null,
            appdata_migration_required: false,
            appdata_sets_found: 0,
          },
        });
      }
      return route.fulfill({
        json: {
          already_imported: 0,
          notice: '',
          next: '',
          backups: [{ version: 2, job_name: 'Photos', storage_path: 'Photos/2026-10-01_020000', backup_type: 'full' }],
          skipped: [{
            storage_path: 'Photos/2026-10-02_020000', job_name: 'Photos', reason: 'unsupported_format',
            message: 'This backup uses a format this version of Vault does not support. Upgrade Vault, then import it again.',
          }],
          vault_db: { path: '_vault/vault.db.latest.db', modified_at: '2026-10-05T00:00:00Z', encrypted: false },
          appdata_migration_required: false,
          appdata_sets_found: 0,
        },
      });
    }

    // An import (#1014): a locked backup needs a passphrase, a path that is not
    // <job>/<run> holds no Vault backup, and the rest are imported once.
    // With lockedRepository, only its passphrase opens an encrypted one.
    const storageImportMatch = path.match(/\/storage\/(\d+)\/import$/);
    if (storageImportMatch && method === 'POST') {
      if (!storageList.some((d) => d.id === Number(storageImportMatch[1]))) {
        return route.fulfill({ status: 404, json: { error: 'storage destination not found' } });
      }
      const payload = (request.postDataJSON() ?? {}) as { backups?: Record<string, unknown>[]; passphrase?: string };
      const backups = payload.backups ?? [];
      let alreadyImported = 0;
      const notImported = backups.flatMap((b) => {
        const entry = { storage_path: String(b.storage_path ?? ''), job_name: String(b.job_name ?? '') };
        const fromPBS = storageList.find((d) => d.id === Number(storageImportMatch[1]))?.type === 'pbs';
        if (fromPBS && entry.storage_path !== MOCK_PBS_BACKUP.storage_path) {
          return [{ ...entry, reason: 'not_vault_backup', message: 'Proxmox Backup Server shows no Vault backup with this name. It was deleted there, or this login may not see it.' }];
        }
        if (!fromPBS && !/^[^/]+\/[^/]+$/.test(entry.storage_path)) {
          return [{ ...entry, reason: 'not_vault_backup', message: 'There is no valid Vault backup at this path.' }];
        }
        if (importedPaths.has(entry.storage_path)) {
          alreadyImported += 1;
          return [];
        }
        const locked = options.lockedRepository;
        if (b.encrypted && locked && locked.passphrase === undefined) {
          return [{ ...entry, reason: 'locked', message: 'This backup is locked, and its Destination has no recovery copy of the key. Only the original vault.key can open it.' }];
        }
        if (b.encrypted && !payload.passphrase) {
          return [{ ...entry, reason: 'locked', message: 'This backup is locked. Enter the Backup Passphrase it was made with.' }];
        }
        if (b.encrypted && locked && payload.passphrase !== locked.passphrase) {
          return [{ ...entry, reason: 'locked', message: 'The Backup Passphrase does not open this backup. Enter the one it was made with.' }];
        }
        importedPaths.add(entry.storage_path);
        return [];
      });
      return route.fulfill({
        json: { imported: backups.length - notImported.length - alreadyImported, total: backups.length, already_imported: alreadyImported, not_imported: notImported },
      });
    }

    const storageRestoreDBMatch = path.match(/\/storage\/(\d+)\/restore-db$/);
    if (storageRestoreDBMatch && method === 'POST') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ message: 'Database verified / restored successfully', success: true }),
      });
    }

    // Capacity Trajectory
    const trajectoryMatch = path.match(/\/destinations\/(\d+)\/capacity-trajectory$/);
    if (trajectoryMatch) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          samples: [
            { id: 1, dest_id: Number(trajectoryMatch[1]), sampled_at: '2026-09-01T00:00:00Z', free_bytes: 1200000000000, total_bytes: 4000000000000 },
            { id: 2, dest_id: Number(trajectoryMatch[1]), sampled_at: '2026-10-01T00:00:00Z', free_bytes: 1000000000000, total_bytes: 4000000000000 },
          ],
        }),
      });
    }

    // Single Storage item by ID
    const singleStorageMatch = path.match(/\/storage\/(\d+)$/);
    if (singleStorageMatch) {
      const storageId = Number.parseInt(singleStorageMatch[1], 10);
      const existingStorage = storageList.find(s => s.id === storageId);

      if (method === 'GET') {
        if (!existingStorage) {
          return route.fulfill({ status: 404, contentType: 'application/json', body: JSON.stringify({ error: 'Storage not found' }) });
        }
        return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(daemonStorage(existingStorage as unknown as Record<string, unknown>)) });
      }

      if (method === 'PUT') {
        const payload = request.postDataJSON();
        if (!existingStorage) return route.fulfill({ status: 404, json: { error: 'storage destination not found' } });
        // Turning on on-demand health checks clears the periodic check's
        // stale failure and breaker, as on the daemon (#961).
        if (payload.health_check_on_demand === true && !existingStorage.health_check_on_demand) {
          Object.assign(existingStorage, {
            last_health_check_at: undefined, last_health_check_status: '', last_health_check_error: '',
            consecutive_failures: 0, breaker_state: 'closed', breaker_opened_at: undefined,
          });
        }
        let warnings: string[] = [];
        if (existingStorage.type === 'pbs' && payload.config) {
          // The marker keeps a saved secret, and a keyfile stays while an
          // encrypted Job needs it (#1126).
          const before = JSON.parse(String(existingStorage.config));
          const after = JSON.parse(payload.config);
          for (const key of Object.keys(after)) if (after[key] === '••••••••') after[key] = before[key];
          const encrypted = jobsList.filter((j) => j.encryption === 'age' && j.storage_dest_id === storageId);
          if (before.encryption_key && after.encryption_key !== before.encryption_key && encrypted.length > 0) {
            return route.fulfill({ status: 409, json: { error: keyfileInUse(encrypted.map((j) => j.name)) } });
          }
          if (dependentJobs(storageId).restore_point_count > 0) warnings = ownerWarnings(before, after);
          payload.config = mockPBSConfig(after);
        }
        Object.assign(existingStorage, payload);
        return route.fulfill({ json: { ...daemonStorage(existingStorage as unknown as Record<string, unknown>), warnings } });
      }

      if (method === 'DELETE') {
        // A destination a job still uses is refused, as on the daemon.
        const deps = dependentJobs(storageId);
        // Primary jobs or Restore Points keep a Destination unless forced;
        // Secondary-only jobs are detached (#857).
        if ((deps.primary_job_count > 0 || deps.restore_point_count > 0) && url.searchParams.get('force') !== 'true') {
          return route.fulfill({
            status: 409,
            json: {
              error: deps.primary_job_count > 0 ? 'storage destination has dependent jobs' : 'storage destination holds restore points',
              job_count: deps.primary_job_count, primary_job_count: deps.primary_job_count,
              secondary_job_count: deps.secondary_job_count, restore_point_count: deps.restore_point_count,
            },
          });
        }
        storageList = storageList.filter(s => s.id !== storageId);
        return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ message: 'Storage deleted' }) });
      }
    }

    // Storage List / Create
    if (path === '/api/v1/storage') {
      if (method === 'POST') {
        const payload = request.postDataJSON();
        const createdStorage: MockStorageDestination = {
          id: nextStorageId++,
          name: payload.name || 'New Storage Target',
          type: payload.type || 'local',
          config: payload.type === 'pbs' ? mockPBSConfig(JSON.parse(payload.config)) : payload.config || '{}',
          free_space_bytes: 1000000000000,
          total_space_bytes: 4000000000000,
          is_connected: true,
          dedup_enabled: !!payload.dedup_enabled,
          backup_database_enabled: !!payload.backup_database_enabled,
          stage_beside_destination: !!payload.stage_beside_destination,
          counts_as_offsite: typeof payload.counts_as_offsite === 'boolean' ? payload.counts_as_offsite : null,
          health_check_on_demand: !!payload.health_check_on_demand,
          capacity: mockCapacity(4000000000000, 1000000000000),
        };
        storageList.push(createdStorage);
        return route.fulfill({
          status: 201,
          contentType: 'application/json',
          body: JSON.stringify(daemonStorage(createdStorage as unknown as Record<string, unknown>)),
        });
      }

      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(storageList.map((d) => daemonStorage(d as unknown as Record<string, unknown>))),
      });
    }

    // Activity Log and run logs (#914): daemon shapes, see tests/mocks/logs.ts.
    if (path.endsWith('/activity/count') && method === 'GET') {
      const res = serveActivityCount(logs);
      return route.fulfill({ status: res.status, json: res.json });
    }
    if (/\/activity\/?$/.test(path)) {
      if (method === 'DELETE') {
        logs.purge();
        return route.fulfill({ status: 204 });
      }
      const res = serveActivity(logs, url.searchParams);
      return route.fulfill({ status: res.status, json: res.json });
    }
    if (/\/runs\/logs$/.test(path) && method === 'GET') {
      const res = serveRunLogsBatch(logs, url.searchParams);
      return route.fulfill({ status: res.status, json: res.json });
    }
    const runLogsMatch = path.match(/\/runs\/(\d+)\/logs$/);
    if (runLogsMatch && method === 'GET') {
      const res = serveRunLogs(logs, Number(runLogsMatch[1]), url.searchParams);
      return route.fulfill({ status: res.status, json: res.json });
    }

    if (path.endsWith('/runs/ack') && method === 'POST') {
      if (options.replica) {
        return route.fulfill({ status: 403, json: { error: 'this is a read-only replica' } });
      }
      const { ids, reason } = request.postDataJSON() as { ids: number[]; reason?: string };
      const unique = new Set(ids);
      const changed = historyRuns.filter((run) => unique.has(Number(run.id)) && !run.acknowledged_at &&
        ['failed', 'error', 'cancelled', 'skipped', 'partial'].includes(String(run.status)));
      const changedIds = new Set(changed.map((run) => run.id));
      historyRuns = historyRuns.map((run) => changedIds.has(run.id) ? {
        ...run, acknowledged_at: '2026-10-07T12:00:00Z', acknowledged_by: 'api', acknowledge_reason: reason ?? '',
      } : run);
      if (healthSummary && changed.length > 0) {
        const next = { ...healthSummary };
        for (const status of ['failed', 'skipped', 'cancelled', 'partial']) {
          const reviewed = changed.filter((run) => run.run_type !== 'restore' &&
            (run.status === status || (status === 'failed' && run.status === 'error'))).length;
          next[`outstanding_${status}`] = Math.max(0,
            Number(next[`outstanding_${status}`] ?? next[`recent_${status}`] ?? 0) - reviewed);
        }
        const successes = Number(next.recent_success ?? 0);
        const total = successes + Number(next.outstanding_failed) + Number(next.outstanding_skipped) + Number(next.outstanding_cancelled);
        const outstandingRate = total ? Math.floor(successes * 100 / total) : 0;
        next.health_score = Math.round(Number(next.protection_pct ?? 0) * 0.4 + outstandingRate * 0.6);
        healthSummary = next;
      }
      return route.fulfill({ json: { acknowledged: changed.length, skipped: unique.size - changed.length } });
    }

    // History & Trends
    if (path.includes('/history/trend')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify((options.historyTrend ?? mockHistoryTrend)(url.searchParams.get('period') || '30d', url.searchParams.get('metric') || 'size')),
      });
    }

    if (path.includes('/history')) {
      if (method === 'DELETE') {
        historyRuns = [];
        return route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({ message: 'history purged' }),
        });
      }
      // Per-job history returns only that job's runs, like the daemon; the
      // dashboard merges several jobs' histories and keys rows by run id.
      const jobHistory = path.match(/\/jobs\/(\d+)\/history/);
      let runs = jobHistory ? historyRuns.filter((run) => run.job_id === Number(jobHistory[1])) : historyRuns;
      if (!jobHistory) {
        // Newest first: `limit` across Jobs, or `limit_per_job` for each Job,
        // never both (internal/api/handlers/history.go).
        const limit = url.searchParams.get('limit');
        const perJob = url.searchParams.get('limit_per_job');
        if (limit && perJob) return route.fulfill({ status: 400, json: { error: 'use either limit or limit_per_job, not both' } });
        const max = Math.min(Number(limit ?? perJob ?? 200), 1000);
        const seen = new Map<unknown, number>();
        runs = [...runs]
          .sort((a, b) => String(b.started_at ?? '').localeCompare(String(a.started_at ?? '')))
          .filter((run) => {
            const key = limit ? '' : run.job_id;
            seen.set(key, (seen.get(key) ?? 0) + 1);
            return seen.get(key)! <= max;
          });
      }
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(runs.map(daemonRun)),
      });
    }

    // Anomalies
    if (path.includes('/anomalies/ack-bulk') && method === 'POST') {
      anomaliesList = [];
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ count: 1 }),
      });
    }

    // Acknowledging answers with the updated anomaly, which leaves the open list.
    const anomalyAckMatch = path.match(/\/anomalies\/(\d+)\/ack/);
    if (anomalyAckMatch && method === 'POST') {
      const anomalyId = Number.parseInt(anomalyAckMatch[1], 10);
      const anomaly = anomaliesList.find((a) => a.id === anomalyId);
      if (!anomaly) return route.fulfill({ status: 404, json: { error: 'anomaly not found' } });
      let body: Record<string, unknown> = {};
      try { body = request.postDataJSON() ?? {}; } catch { /* empty body */ }
      const acked = {
        ...anomaly, state: body.action === 'mark_expected' ? 'expected' : 'acknowledged', acknowledged_at: '2026-10-07T12:00:00Z',
        ack_action: body.action ?? 'dismiss', ack_by: body.by ?? '', ack_reason: body.reason ?? '',
      };
      anomaliesList = anomaliesList.map(a => (a.id === anomalyId ? acked : a));
      return route.fulfill({ json: daemonAnomaly(acked) });
    }

    const anomalyMatch = path.match(/\/anomalies\/(\d+)$/);
    if (anomalyMatch) {
      const anomaly = anomaliesList.find((a) => a.id === Number(anomalyMatch[1]));
      return anomaly
        ? route.fulfill({ json: daemonAnomaly(anomaly) })
        : route.fulfill({ status: 404, json: { error: 'anomaly not found' } });
    }

    if (path.includes('/anomalies')) {
      // Open unless a state is named; "all" is every state.
      const states = url.searchParams.getAll('state').flatMap((s) => s.split(',')).filter(Boolean);
      if (states.length === 0) states.push('open');
      const listed = anomaliesList.filter((a) => states.includes('all') || states.includes(String(a.state ?? 'open')));
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ anomalies: listed.map(daemonAnomaly), next_cursor: '' }),
      });
    }

    // Settings
    if (path.endsWith('/settings/encryption/verify') && method === 'POST') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ valid: true }),
      });
    }

    if (path.endsWith('/settings/encryption') && method === 'GET') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ encryption_enabled: false }),
      });
    }

    if (path.endsWith('/settings/api-key/generate') && method === 'POST' && apiKeySet) {
      return route.fulfill({ status: 409, json: { error: 'an API key already exists — rotate it to replace it' } });
    }

    if (/\/settings\/api-key\/(generate|rotate)$/.test(path) && method === 'POST') {
      if (!apiKeySet && path.endsWith('/rotate')) {
        return route.fulfill({ status: 400, json: { error: 'no existing API key to rotate — generate one first' } });
      }
      apiKeySet = true;
      return route.fulfill({
        status: 201,
        json: { api_key: 'vlt_sec_key_mock_99999', message: 'API key generated — you can reveal it later from Settings › Security' },
      });
    }

    if (path.endsWith('/settings/api-key/key') && method === 'GET') {
      return apiKeySet
        ? route.fulfill({ json: { api_key: 'vlt_sec_key_mock_99999' } })
        : route.fulfill({ status: 404, json: { error: 'no API key configured' } });
    }

    if (path.endsWith('/settings/api-key') && method === 'GET') {
      return route.fulfill({ json: { enabled: apiKeySet } });
    }

    if (path.endsWith('/settings/api-key') && method === 'DELETE') {
      apiKeySet = false;
      return route.fulfill({ json: { message: 'API key revoked — remote access is disabled until a new key is generated' } });
    }

    if (path.endsWith('/settings/staging')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          resolved_path: '/mnt/cache/.vault-staging',
          source: 'cache',
          override: '',
          disk_free_bytes: 500000000000,
          disk_total_bytes: 1000000000000,
          cascade: [
            { source: 'cache', path: '/mnt/cache/.vault-staging', available: true },
            { source: 'array', path: '/mnt/user/.vault-staging', available: true },
          ],
        }),
      });
    }

    if (path.endsWith('/settings/database')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        // Hybrid mode, as the daemon runs on Unraid.
        body: JSON.stringify({
          mode: 'hybrid',
          working_path: '/var/local/vault/vault.db',
          snapshot_path: '/mnt/cache/appdata/vault/vault.db',
          snapshot_path_override: '',
          snapshot_size_bytes: 1048576,
          last_snapshot: '2026-10-05T00:00:00Z',
          usb_backup_enabled: false,
          restoration_source: 'primary',
          restoration_reason: 'restored from the saved copy',
        }),
      });
    }

    if (path.endsWith('/settings/appdata')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ path: '/mnt/user/appdata', default: '/mnt/user/appdata', snapshot_filesystem: '' }),
      });
    }

    if (path.endsWith('/settings/runtime')) {
      // Mirrors GET /api/v1/settings/runtime (#500): the limit follows the
      // saved memory_limit_mb, and a limit below the mock S3 job's 960 MiB
      // upload estimate produces one warning.
      const limitMb = Number(settingsState.memory_limit_mb || '0');
      const limitBytes = limitMb * 1024 * 1024;
      const estimate = 960 * 1024 * 1024;
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          runtime: {
            uptime_seconds: 86400,
            num_cpu: 8,
            num_goroutine: 42,
            num_gc: 1234,
            gogc_percent: 100,
            heap_alloc_bytes: 40 * 1024 * 1024,
            heap_sys_bytes: 64 * 1024 * 1024,
            heap_objects: 250000,
            heap_live_bytes: 48 * 1024 * 1024,
            stack_in_use_bytes: 2 * 1024 * 1024,
            go_total_bytes: 96 * 1024 * 1024,
            rss_bytes: 120 * 1024 * 1024,
            peak_rss_bytes: 410 * 1024 * 1024,
            gc_cpu_fraction: 0.012,
            gc_cpu_seconds: 12.5,
            user_cpu_seconds: 300,
            process_cpu_seconds: 420,
            total_cpu_seconds: 691200,
            memory_limit_bytes: limitBytes,
            memory_limit_source: limitMb > 0 ? 'setting' : 'off',
            host_mem_total_bytes: 32 * 1024 * 1024 * 1024,
          },
          memory_limit: {
            limit_bytes: limitBytes,
            source: limitMb > 0 ? 'setting' : 'off',
            setting_mb: limitMb,
            environment_override: false,
          },
          suggested_limit_mb: 3904,
          upload_warnings:
            limitBytes > 0 && limitBytes < estimate
              ? [{ job_id: 9, job_name: 'Photos to B2', destination: 'Backblaze', estimate_bytes: estimate, limit_bytes: limitBytes }]
              : [],
        }),
      });
    }

    if (path.endsWith('/settings/diagnostics')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/zip',
        body: 'PK_MOCK_DIAGNOSTICS_ZIP_CONTENT',
      });
    }

    if (path === '/api/v1/ignored-items') {
      if (method === 'POST') {
        const payload = request.postDataJSON() ?? {};
        const itemType = String(payload.item_type ?? '').trim();
        const itemName = String(payload.item_name ?? '').trim();
        const existing = ignoredItems.find((i) => i.item_type === itemType && i.item_name === itemName);
        if (existing) {
          return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(existing) });
        }
        const created = { item_type: itemType, item_name: itemName, created_at: new Date().toISOString() };
        ignoredItems = [...ignoredItems, created].sort((a, b) => `${a.item_type}:${a.item_name}`.localeCompare(`${b.item_type}:${b.item_name}`));
        return route.fulfill({ status: 201, contentType: 'application/json', body: JSON.stringify(created) });
      }
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(ignoredItems),
      });
    }

    const ignoredDeleteMatch = /^\/api\/v1\/ignored-items\/([^/]+)\/(.+)$/.exec(path);
    if (ignoredDeleteMatch && method === 'DELETE') {
      const itemType = decodeURIComponent(ignoredDeleteMatch[1]);
      const itemName = decodeURIComponent(ignoredDeleteMatch[2]);
      const before = ignoredItems.length;
      ignoredItems = ignoredItems.filter((i) => !(i.item_type === itemType && i.item_name === itemName));
      return route.fulfill({
        status: ignoredItems.length < before ? 200 : 404,
        contentType: 'application/json',
        body: JSON.stringify(ignoredItems.length < before ? { message: 'Ignored item removed' } : { error: 'not found' }),
      });
    }

    if (path === '/api/v1/settings') {
      if (method === 'PUT') {
        const payload = request.postDataJSON();
        settingsState = { ...settingsState, ...payload };
        return route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify(settingsState),
        });
      }

      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(settingsState),
      });
    }

    // Restore Drills (internal/api/handlers/drills.go, drill_targets.go)
    if (path === '/api/v1/recovery/drill-targets/candidates' && method === 'GET') {
      if (options.replica) return route.fulfill({ json: { available: false, candidates: [] } });
      const backedUp = new Set(jobsList.flatMap((j) => (j.items ?? []).filter((it) => it.item_type === 'container').map((it) => it.item_name)));
      const candidates = Object.entries(mockDrillContainers())
        .filter(([, c]) => DRILL_KINDS.includes(c.kind))
        .map(([name, c]) => {
          let reason = '';
          if (drillTargets.some((t) => t.container_name === name)) reason = 'it is already a drill target';
          else if (backedUp.has(name)) reason = 'a Job backs it up; a drill would replace data that is being backed up';
          return { container_name: name, db_kind: c.kind, eligible: reason === '', reason };
        })
        .sort((a, b) => a.container_name.localeCompare(b.container_name));
      return route.fulfill({ json: { available: true, candidates } });
    }
    if (path === '/api/v1/recovery/drills' && method === 'GET') {
      const items = options.recoveryDrillItems ?? [];
      const jobIds = [...new Set(items.map((it) => Number(it.job_id)))];
      return route.fulfill({
        json: {
          enabled: settingsState.restore_drills_enabled !== 'false',
          active: null,
          items,
          jobs: jobIds.flatMap((id) => {
            const job = jobsList.find((j) => j.id === id);
            return job ? [{ job_id: job.id, job_name: job.name, enabled: job.enabled, drill_schedule: (job as { drill_schedule?: string }).drill_schedule ?? '' }] : [];
          }),
          drill_targets: [...drillTargets].sort((a, b) => a.container_name.localeCompare(b.container_name)),
        },
      });
    }
    if (path === '/api/v1/recovery/drill-targets' && method === 'POST') {
      if (options.replica) return route.fulfill({ status: 403, json: { error: 'this is a read-only replica' } });
      let body: { container_name?: unknown; db_kind?: unknown; confirm?: unknown };
      try {
        body = request.postDataJSON() ?? {};
      } catch {
        return route.fulfill({ status: 400, json: { error: 'invalid request body' } });
      }
      const name = String(body.container_name ?? '').trim();
      const kind = String(body.db_kind ?? '').trim();
      if (body.confirm !== true) {
        return route.fulfill({ status: 400, json: { error: "confirm that every Restore Drill replaces this container's data (confirm: true)" } });
      }
      if (!validDrillContainerName(name)) return route.fulfill({ status: 400, json: { error: 'container_name must be a container name' } });
      if (!DRILL_KINDS.includes(kind)) {
        return route.fulfill({ status: 400, json: { error: 'db_kind must be one of postgres, mysql, mariadb, mongodb, redis, valkey' } });
      }
      const backedUp = jobsList.some((j) => (j.items ?? []).some((it) => it.item_type === 'container' && it.item_name === name));
      if (backedUp) {
        return route.fulfill({ status: 409, json: { error: `${name} cannot be a drill target: a Job backs it up, and a drill would replace its data` } });
      }
      // The daemon asks Docker here (engine.CheckDrillTarget); the mock knows
      // only the discovered containers and their database_kind.
      const found = mockDrillContainers()[name];
      if (!found) return route.fulfill({ status: 422, json: { error: `${name} cannot be a drill target: no container named ${name} exists` } });
      if (!found.kind || drillFamily(found.kind) !== drillFamily(kind)) {
        return route.fulfill({ status: 422, json: { error: `${name} cannot be a drill target: it does not run a ${DRILL_KIND_LABELS[kind]} server (its image is ${found.image})` } });
      }
      if (drillTargets.some((t) => t.container_name === name)) {
        return route.fulfill({ status: 409, json: { error: 'this container is already a drill target' } });
      }
      const now = new Date().toISOString();
      const target: MockDrillTarget = { id: nextDrillTargetId++, container_name: name, container_id: found.id, db_kind: found.kind, confirmed_at: now, created_at: now };
      drillTargets.push(target);
      return route.fulfill({ status: 201, json: target });
    }
    const drillTargetMatch = path.match(/^\/api\/v1\/recovery\/drill-targets\/([^/]+)$/);
    if (drillTargetMatch && method === 'DELETE') {
      if (options.replica) return route.fulfill({ status: 403, json: { error: 'this is a read-only replica' } });
      const id = Number(drillTargetMatch[1]);
      if (!/^\d+$/.test(drillTargetMatch[1]) || id <= 0) return route.fulfill({ status: 400, json: { error: 'invalid id' } });
      const held = drillTargets.find((t) => t.id === id);
      if (!held) return route.fulfill({ status: 404, json: { error: 'drill target not found' } });
      if (options.drillTargetsInUse?.includes(held.container_name)) {
        return route.fulfill({ status: 409, json: { error: 'a Restore Drill is using this drill target; remove it once the drill finishes' } });
      }
      if (options.drillTargetsRecoveryPending?.includes(held.container_name)) {
        return route.fulfill({
          status: 409,
          json: { error: 'an earlier Restore Drill did not finish putting this container back; Vault tries again when it starts' },
        });
      }
      drillTargets = drillTargets.filter((t) => t.id !== id);
      return route.fulfill({ status: 204, body: '' });
    }

    // Recovery
    if (path.endsWith('/recovery/plan')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          steps: [{ step: 1, title: 'Install Vault', description: 'Install the Vault plugin on the new server.', status: 'ready' }],
          warnings: null,
          server_info: { vault_version: '2026.09.01', total_protected_items: 3, total_unprotected_items: 0 },
          last_updated: '2026-10-05T00:00:00Z',
        }),
      });
    }

    if (path.endsWith('/recovery/path-audit')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          entries: [
            { kind: 'folder', id: 1, name: 'Appdata', path: '/mnt/user/appdata', exists: true },
          ],
          // The pools and user shares a missing path could move to.
          candidates: ['/mnt/cache', '/mnt/user/appdata'],
        }),
      });
    }

    if (path.endsWith('/recovery/path-remap') && method === 'POST') {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ results: [{ kind: 'folder', id: 1, name: 'Appdata', applied: true }] }),
      });
    }

    // Release metadata
    if (path.includes('/release/changelog')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ releases: [] }),
      });
    }

    if (path.includes('/release/latest')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ version: '2026.09.01' }),
      });
    }

    // Mounts
    const mountMatch = path.match(/\/mounts\/(\d+)$/);
    if (mountMatch && method === 'GET') {
      const mount = (options.mounts ?? []).find((m) => Number(m.id) === Number(mountMatch[1]));
      return mount ? route.fulfill({ json: mount }) : route.fulfill({ status: 404, json: { error: 'mount not found' } });
    }
    if (/\/mounts\/\d+\/unmount$/.test(path)) return route.fulfill({ json: { status: 'unmounted' } });
    if (path.includes('/mounts')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(options.mounts ?? []),
      });
    }

    // Replication
    const replicationMatch = path.match(/\/replication\/(\d+)$/);
    if (replicationMatch && method === 'GET') {
      const source = (options.replicationSources ?? []).find((r) => Number(r.id) === Number(replicationMatch[1]));
      return source ? route.fulfill({ json: source }) : route.fulfill({ status: 404, json: { error: 'replication source not found' } });
    }
    if (path.includes('/replication')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(path.endsWith('/replication') ? (options.replicationSources ?? []) : []),
      });
    }

    // AppData Backup Guided Migration defaults
    if (path.endsWith('/migrations/appdata/detect')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ detected: false, sources: [] }),
      });
    }
    if (path.endsWith('/migrations/appdata/sessions')) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ sessions: [] }),
      });
    }

    if (path === '/api/v1/notifications/events' && method === 'GET') {
      return route.fulfill({
        json: {
          events: NOTIFICATION_EVENTS,
          providers: [{ type: 'discord', label: 'Discord' }, { type: 'email', label: 'Email' }, { type: 'ntfy', label: 'ntfy' }, { type: 'unraid', label: 'Unraid' }],
        },
      });
    }
    if (path === '/api/v1/notifications/channels/test' && method === 'POST') {
      return route.fulfill({ json: { message: 'Test notification sent' } });
    }
    if (path === '/api/v1/notifications/channels') {
      if (method === 'POST') {
        const body = request.postDataJSON();
        const created = { ...mockUnraidChannel(), ...body, id: nextChannelId++, builtin: false };
        notificationChannels.push(created);
        return route.fulfill({ status: 201, json: maskChannel(created) });
      }
      return route.fulfill({ json: notificationChannels.map(maskChannel) });
    }
    const channelMatch = path.match(/^\/api\/v1\/notifications\/channels\/(\d+)(\/test)?$/);
    if (channelMatch) {
      const channel = notificationChannels.find((c) => c.id === Number(channelMatch[1]));
      if (!channel) return route.fulfill({ status: 404, json: { error: 'notification channel not found' } });
      if (channelMatch[2] && method === 'POST') return route.fulfill({ json: { message: 'Test notification sent' } });
      if (method === 'PUT') {
        const body = request.postDataJSON();
        Object.assign(channel, body, body.config ? { config: mergeChannelConfig(channel.config, body.config) } : {});
        return route.fulfill({ json: maskChannel(channel) });
      }
      if (method === 'DELETE') {
        notificationChannels = notificationChannels.filter((c) => c !== channel);
        return route.fulfill({ json: { jobs_reverted: 0 } });
      }
      return route.fulfill({ json: { ...maskChannel(channel), jobs: [] } });
    }
    if (path === '/api/v1/dead-mans-switch') {
      if (method === 'PUT') {
        const body = request.postDataJSON();
        const pushUrl = body.push_url === MASKED_SECRET ? deadMansSwitch.push_url : body.push_url;
        deadMansSwitch = { ...deadMansSwitch, ...body, push_url: pushUrl, configured: true };
      }
      return route.fulfill({ json: { ...deadMansSwitch, push_url: deadMansSwitch.push_url ? MASKED_SECRET : '' } });
    }
    if (path === '/api/v1/dead-mans-switch/test' && method === 'POST') {
      return route.fulfill({ json: { status_code: 200, latency_ms: 42 } });
    }

    // A job's anomaly baseline (#963).
    const baselineMatch = path.match(/^\/api\/v1\/jobs\/(\d+)\/baseline$/);
    if (baselineMatch) {
      const job = jobsList.find((j) => j.id === Number(baselineMatch[1]));
      if (!job) return route.fulfill({ status: 404, json: { error: 'job not found' } });
      return route.fulfill({ json: (daemonJob(job as unknown as Record<string, unknown>, 'details') as { baseline: unknown }).baseline });
    }

    // A job's own Dead Man's Switch (#788): not configured until saved.
    const jobSwitchMatch = path.match(/^\/api\/v1\/jobs\/(\d+)\/dead-mans-switch(\/test)?$/);
    if (jobSwitchMatch) {
      const jobId = Number(jobSwitchMatch[1]);
      if (jobSwitchMatch[2]) return route.fulfill({ json: { status_code: 200, latency_ms: 42 } });
      if (method === 'PUT') {
        const body = request.postDataJSON() ?? {};
        const pushUrl = body.push_url === MASKED_SECRET ? jobSwitches.get(jobId)?.push_url : body.push_url;
        jobSwitches.set(jobId, { ...jobSwitch(jobId), ...body, push_url: pushUrl ?? '', configured: true });
      }
      if (method === 'DELETE') jobSwitches.delete(jobId);
      const current = jobSwitch(jobId);
      return route.fulfill({ json: { ...current, push_url: current.push_url ? MASKED_SECRET : '' } });
    }

    // Restore Drills (#793): none run by default. Starting one needs a
    // Database Dump item, which the default jobs don't have.
    const drillMatch = path.match(/^\/api\/v1\/jobs\/(\d+)\/drills(?:\/(\d+))?$/);
    if (drillMatch) {
      const jobDrills = (options.drills ?? []).filter((d) => Number(d.job_id) === Number(drillMatch[1]));
      if (method === 'POST') return route.fulfill({ status: 422, json: { error: 'no Database Dump items to drill' } });
      if (!drillMatch[2]) return route.fulfill({ json: { drills: jobDrills.map(({ items: _items, ...run }) => run) } });
      const drill = jobDrills.find((d) => Number(d.id) === Number(drillMatch[2]));
      return drill ? route.fulfill({ json: drill }) : route.fulfill({ status: 404, json: { error: 'drill not found' } });
    }

    // Flash Drive Backup scopes and the engine's safety exclusions (#796).
    if (path === '/api/v1/presets/flash') {
      return route.fulfill({
        json: {
          default_scope: 'config',
          scopes: [{ id: 'config', path: '/boot/config' }, { id: 'full', path: '/boot' }],
          safety_exclusions: [
            { pattern: 'prev', reason: 'Previous Unraid OS image' },
            { pattern: 'previous', reason: 'Previous Unraid OS image' },
            { pattern: 'System Volume Information', reason: 'Windows system folder' },
            { pattern: '.Trash-0', reason: 'Desktop trash folder' },
            { pattern: '.Trashes', reason: 'macOS trash folder' },
            { pattern: '.Spotlight-V100', reason: 'macOS search index' },
            { pattern: '.fseventsd', reason: 'macOS file event log' },
            { pattern: '.TemporaryItems', reason: 'macOS temporary files' },
            { pattern: '*-boot-backup-*.zip', reason: 'Earlier flash backup archive' },
            { pattern: '*-flash-backup-*.zip', reason: 'Earlier flash backup archive' },
            { pattern: '*-flash-config-*.zip', reason: 'Earlier flash backup archive' },
            { pattern: '*.tmp', reason: 'Temporary file' },
            { pattern: 'config/plugins/vault/vault.db', reason: 'Live Vault database (saved separately)' },
            { pattern: 'config/plugins/vault/vault.db-wal', reason: 'Vault database write-ahead log' },
            { pattern: 'config/plugins/vault/vault.db-shm', reason: 'Vault database shared memory' },
            { pattern: 'config/plugins/vault/vault.db.backup', reason: 'USB Database Shadow copy' },
            { pattern: 'config/plugins/vault/vault.db.backup.auth', reason: 'USB Database Shadow signature' },
            { pattern: 'config/plugins/vault/vault.db.migrated', reason: 'Leftover from a database move' },
          ],
          logs_pattern: 'logs/**',
        },
      });
    }
    // Recommended exclusions for a container's appdata.
    if (path === '/api/v1/presets/exclusions') {
      return route.fulfill({
        json: { image: url.searchParams.get('image') ?? '', container: url.searchParams.get('container') ?? '', paths: [] },
      });
    }

    // AI Agent Keys (#771): none issued by default.
    if (path === '/api/v1/settings/assistant-keys' && method === 'GET') {
      return route.fulfill({ json: [] });
    }

    return route.fulfill({
      status: 404,
      contentType: 'application/json',
      body: JSON.stringify({ error: `Mock endpoint not found: ${path}` }),
    });
  });
}
