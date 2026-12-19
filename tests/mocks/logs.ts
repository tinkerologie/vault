// Logs endpoints of the Playwright mock API (#914): GET /activity,
// GET /activity/count and GET /runs/{id}/logs, in the daemon's shapes
// (internal/api/handlers/activity.go, runlog.go). Pinned by the
// activity_list, activity_count, activity_run_details and run_logs entries of
// tests/contracts/daemon-shapes.json.
//
// Specs build fixtures with the row builders below and hand them to
// setupVaultMockApi({ activity, runLogs }), or ask for a generated history
// with setupVaultMockApi({ activityHistory }). Every run-log lookup goes
// through MockLogs.runLog, so a new run-log endpoint only needs to call it.

/** One GET /activity row (db.ActivityLogEntry). */
export interface MockActivityEntry {
  id: number;
  /** info, warn or error; legacy rows also carry warning. */
  level: string;
  category: string;
  message: string;
  /** JSON string, or empty when the entry has no details. */
  details: string;
  created_at: string;
  /** Set when the entry's run, and so its run log, has been deleted. */
  run_gone?: boolean;
}

/** One GET /runs/{id}/logs entry (db.RunLogEntry). */
export interface MockRunLogEntry {
  id: number;
  run_id: number;
  ts: string;
  level: string;
  message: string;
  /** JSON string, or empty. */
  data: string;
}

/** Size of the generated history served by setupVaultMockApi({ activityHistory }). */
export interface MockActivityHistory {
  /** Finished Backup Runs, each with a start and a finish activity row. */
  runs: number;
  /** Run-log lines per run. */
  linesPerRun: number;
  /** Time of the newest run; defaults to 2026-10-30 12:00 UTC. */
  from?: number;
}

/** The daemon clamps GET /activity's limit to this. */
export const MAX_ACTIVITY_LIMIT = 1000;
/** The repo clamps GET /runs/{id}/logs's limit to this. */
export const MAX_RUN_LOG_LIMIT = 1000;

/** An activity row; `details` objects are serialised like the daemon stores them. */
export function mockActivityEntry(
  entry: Omit<MockActivityEntry, 'details'> & { details?: string | Record<string, unknown> | null },
): MockActivityEntry {
  const { details, ...rest } = entry;
  return { ...rest, details: details == null ? '' : typeof details === 'string' ? details : JSON.stringify(details) };
}

/** A finished Backup Run's activity details, as the runner writes them (terminalDetails). */
export function mockRunDetails(run: {
  run_id: number; job_id: number; job_name: string; backup_type?: string; destination?: string;
  size_bytes?: number; duration_seconds?: number; items_done?: number; items_failed?: number; failed_items?: string[];
}): Record<string, unknown> {
  return {
    backup_type: 'full', destination: 'Local NAS', size_bytes: 0, duration_seconds: 0,
    items_done: 0, items_failed: 0, failed_items: [], ...run, run_log: true,
  };
}

/** Run-log lines for one run, ids from `firstId`, one second apart from `start`. */
export function mockRunLogEntries(
  runId: number, firstId: number, start: string,
  lines: { level?: string; message: string; data?: Record<string, unknown> }[],
): MockRunLogEntry[] {
  const t0 = Date.parse(start);
  return lines.map((line, i) => ({
    id: firstId + i, run_id: runId, ts: new Date(t0 + (i + 1) * 1000).toISOString(),
    level: line.level ?? 'info', message: line.message, data: line.data ? JSON.stringify(line.data) : '',
  }));
}

/**
 * The default Logs fixture: two finished runs whose logs expand, a run whose
 * log is gone, a legacy `warning` row, and plain info/warn/error rows.
 */
export function createMockActivity(): { activity: MockActivityEntry[]; runLogs: Record<number, MockRunLogEntry[]> } {
  const docker = { job_id: 1, job_name: 'Docker & Appdata' };
  const vms = { job_id: 2, job_name: 'VM Backups' };
  const activity = [
    mockActivityEntry({ id: 1, created_at: '2026-10-06T12:00:00Z', level: 'info', category: 'backup', message: 'Backup started: Docker & Appdata', details: { ...docker, run_id: 901, backup_type: 'full' } }),
    mockActivityEntry({ id: 2, created_at: '2026-10-06T12:15:00Z', level: 'info', category: 'backup', message: 'Backup completed: Docker & Appdata', details: mockRunDetails({ ...docker, run_id: 901, size_bytes: 10737418240, duration_seconds: 900, items_done: 2 }) }),
    mockActivityEntry({ id: 3, created_at: '2026-10-06T12:20:00Z', level: 'warn', category: 'health', message: 'Storage capacity above 75%', details: { storage_dest_id: 1, used_pct: 76 } }),
    mockActivityEntry({ id: 4, created_at: '2026-10-06T12:25:00Z', level: 'error', category: 'system', message: 'Failed to reach remote endpoint', details: { host: 'remote.example.com', error: 'connection refused' } }),
    mockActivityEntry({ id: 5, created_at: '2026-10-06T12:30:00Z', level: 'error', category: 'backup', message: 'Backup failed: VM Backups', details: mockRunDetails({ ...vms, run_id: 902, duration_seconds: 300, items_failed: 1, failed_items: ['windows-11'] }) }),
    mockActivityEntry({ id: 6, created_at: '2026-10-06T12:35:00Z', level: 'warning', category: 'replication', message: 'Replication sync partial: Offsite — 2 jobs, 1 failed, 3 restore points, 1048576 bytes', details: { source_id: 1, jobs_synced: 2, jobs_failed: 1, restore_points: 3, bytes: 1048576 } }),
    mockActivityEntry({ id: 7, created_at: '2026-10-06T12:40:00Z', level: 'info', category: 'backup', message: 'Backup completed: Docker & Appdata', details: mockRunDetails({ ...docker, run_id: 850, size_bytes: 1048576, duration_seconds: 60, items_done: 2 }), run_gone: true }),
    mockActivityEntry({ id: 8, created_at: '2026-10-06T12:45:00Z', level: 'info', category: 'system', message: 'Verbose scheduler tick', details: { pending: 0 } }),
  ];
  return {
    activity,
    runLogs: {
      901: mockRunLogEntries(901, 1, '2026-10-06T12:00:00Z', [
        { message: 'Inspecting container plex' },
        { message: 'Snapshotting volumes' },
        { message: 'Uploading tar archive to destination' },
        { message: 'Backup completed: Docker & Appdata', data: { status: 'completed', size_bytes: 10737418240, duration_seconds: 900 } },
      ]),
      902: mockRunLogEntries(902, 5, '2026-10-06T12:25:00Z', [
        { message: 'Snapshotting windows-11' },
        { level: 'error', message: 'libvirt domain suspended during snapshot', data: { item: 'windows-11' } },
        { level: 'error', message: 'Backup failed: VM Backups', data: { status: 'failed', items_failed: 1 } },
      ]),
    },
  };
}

const HISTORY_ITEMS = ['plex', 'sonarr', 'radarr', 'nextcloud', 'home-assistant', 'mariadb'];
const HISTORY_JOBS = [{ job_id: 1, job_name: 'Docker & Appdata' }, { job_id: 2, job_name: 'VM Backups' }, { job_id: 3, job_name: 'Flash & Folders' }];

/**
 * A history the size of a busy server's: per run a start row, six item rows
 * and a finish row (8 activity rows), plus a health warning every fifth run,
 * and `linesPerRun` run-log lines. 250 runs gives about 2,050 activity rows
 * and, at 120 lines, 30,000 run-log lines. Run-log lines are built per run on
 * first request, so a spec pays only for the runs the page asks for.
 */
export function createMockActivityHistory(size: MockActivityHistory): {
  activity: MockActivityEntry[]; runLog: (runId: number) => MockRunLogEntry[] | undefined;
} {
  const from = size.from ?? Date.UTC(2026, 9, 30, 12);
  const activity: MockActivityEntry[] = [];
  const runs = new Map<number, { start: number; job: string; failed: boolean }>();
  let id = 0;
  // Oldest run first, so ids grow with time like the daemon's.
  for (let n = 1; n <= size.runs; n++) {
    const runId = 1000 + n;
    const job = HISTORY_JOBS[n % HISTORY_JOBS.length];
    const start = from - (size.runs - n) * 3_600_000;
    const failed = n % 11 === 0;
    runs.set(runId, { start, job: job.job_name, failed });
    const at = (sec: number) => new Date(start + sec * 1000).toISOString();
    activity.push(mockActivityEntry({ id: ++id, created_at: at(0), level: 'info', category: 'backup', message: `Backup started: ${job.job_name}`, details: { ...job, run_id: runId, backup_type: 'full' } }));
    HISTORY_ITEMS.forEach((item, i) => {
      activity.push(mockActivityEntry({ id: ++id, created_at: at(10 + i * 10), level: 'info', category: 'backup', message: `Uploaded ${item}, file=${item}-${runId}.tar.zst`, details: { ...job, run_id: runId, item } }));
    });
    if (n % 5 === 0) {
      activity.push(mockActivityEntry({ id: ++id, created_at: at(75), level: 'warn', category: 'health', message: `Health check, container=${HISTORY_ITEMS[n % HISTORY_ITEMS.length]}, status=unhealthy`, details: { container_name: HISTORY_ITEMS[n % HISTORY_ITEMS.length], status: 'unhealthy', ...job } }));
    }
    activity.push(mockActivityEntry({
      id: ++id, created_at: at(90), level: failed ? 'error' : 'info', category: 'backup',
      message: `Backup ${failed ? 'failed' : 'completed'}: ${job.job_name}`,
      details: mockRunDetails({ ...job, run_id: runId, size_bytes: 1024 ** 3, duration_seconds: 90, items_done: failed ? 5 : 6, items_failed: failed ? 1 : 0, failed_items: failed ? ['mariadb'] : [] }),
    }));
  }

  const built = new Map<number, MockRunLogEntry[]>();
  const runLog = (runId: number) => {
    const run = runs.get(runId);
    if (!run) return undefined;
    let lines = built.get(runId);
    if (!lines) {
      const first = (runId - 1001) * size.linesPerRun + 1;
      lines = Array.from({ length: size.linesPerRun }, (_, i) => {
        const item = HISTORY_ITEMS[i % HISTORY_ITEMS.length];
        const ts = new Date(run.start + Math.floor((i * 90_000) / size.linesPerRun)).toISOString();
        // The last line is the end-of-run summary, as the runner writes it.
        if (i === size.linesPerRun - 1) {
          const status = run.failed ? 'failed' : 'completed';
          return { id: first + i, run_id: runId, ts, level: run.failed ? 'error' : 'info', message: `Backup ${status}: ${run.job}`, data: JSON.stringify({ status }) };
        }
        return {
          id: first + i, run_id: runId, ts, level: i % 40 === 39 ? 'warn' : 'info',
          message: `Archived ${item}: chunk ${i + 1}/${size.linesPerRun}`, data: '',
        };
      });
      built.set(runId, lines);
    }
    return lines;
  };
  return { activity, runLog };
}

/** The mock's activity log and run logs, shared by every Logs endpoint. */
export interface MockLogs {
  /** Every activity row, newest first, as the daemon orders them. */
  activity(): MockActivityEntry[];
  /** A run's log lines oldest first, or undefined for a run the daemon does not know. */
  runLog(runId: number): MockRunLogEntry[] | undefined;
  /** DELETE /activity. */
  purge(): void;
}

export function createMockLogs(source: {
  activity?: MockActivityEntry[] | Record<string, unknown>[];
  runLogs?: Record<number, MockRunLogEntry[]>;
  activityHistory?: MockActivityHistory;
}): MockLogs {
  const byNewest = (rows: MockActivityEntry[]) => [...rows].sort((a, b) =>
    Date.parse(b.created_at) - Date.parse(a.created_at) || b.id - a.id);
  let rows: MockActivityEntry[] | undefined;
  let runLog: (runId: number) => MockRunLogEntry[] | undefined;
  if (source.activityHistory) {
    // Built on first use, so specs that never open Logs pay nothing.
    let history: ReturnType<typeof createMockActivityHistory> | undefined;
    const load = () => (history ??= createMockActivityHistory(source.activityHistory!));
    runLog = (runId) => load().runLog(runId);
    return {
      activity: () => (rows ??= byNewest(load().activity)),
      runLog,
      purge: () => { rows = []; },
    };
  }
  const defaults = source.activity ? undefined : createMockActivity();
  rows = byNewest((source.activity ?? defaults!.activity) as MockActivityEntry[]);
  const logs = source.runLogs ?? defaults?.runLogs ?? {};
  return {
    activity: () => rows!,
    runLog: (runId) => logs[runId],
    purge: () => { rows = []; },
  };
}

export type MockResponse = { status: number; json: unknown };

const positiveInt = (raw: string | null): number | null | undefined => {
  if (raw === null || raw === '') return undefined;
  if (!/^\d+$/.test(raw)) return null;
  const n = Number(raw);
  return n >= 1 ? n : null;
};

/** GET /activity: honours limit (default 100, clamped to 1000), before_id and category. */
export function serveActivity(logs: MockLogs, params: URLSearchParams): MockResponse {
  const limit = positiveInt(params.get('limit'));
  if (limit === null) return { status: 400, json: { error: 'limit must be a positive integer' } };
  const beforeId = positiveInt(params.get('before_id'));
  if (beforeId === null) return { status: 400, json: { error: 'before_id must be a positive integer' } };
  const category = params.get('category') || '';
  const page: MockActivityEntry[] = [];
  const max = Math.min(limit ?? 100, MAX_ACTIVITY_LIMIT);
  for (const row of logs.activity()) {
    if (page.length >= max) break;
    if (category && row.category !== category) continue;
    if (beforeId && row.id >= beforeId) continue;
    page.push(row);
  }
  return { status: 200, json: page };
}

/** GET /activity/count. */
export function serveActivityCount(logs: MockLogs): MockResponse {
  return { status: 200, json: { count: logs.activity().length } };
}

/**
 * The run-log window GET /runs/{id}/logs answers with: oldest-first entries
 * after `after`, or with `tail` the newest `limit` (default 500, clamped to
 * 1000), or undefined for an unknown run.
 */
export function runLogWindow(logs: MockLogs, runId: number, opts: { after?: number; limit?: number; tail?: boolean } = {}) {
  const all = logs.runLog(runId);
  if (!all) return undefined;
  const limit = Math.min(Math.max(opts.limit ?? 500, 1), MAX_RUN_LOG_LIMIT);
  const entries = opts.tail ? all.slice(-limit) : all.filter((e) => e.id > (opts.after ?? 0)).slice(0, limit);
  return { run_id: runId, entries, last_id: entries.length ? entries[entries.length - 1].id : 0 };
}

/** GET /runs/{id}/logs: honours after, limit and tail; 404 for unknown runs. */
export function serveRunLogs(logs: MockLogs, runId: number, params: URLSearchParams): MockResponse {
  const afterRaw = params.get('after');
  const after = afterRaw ? Number(afterRaw) : 0;
  if (!Number.isInteger(after) || after < 0) return { status: 400, json: { error: 'after must be a non-negative integer' } };
  const limit = positiveInt(params.get('limit'));
  if (limit === null) return { status: 400, json: { error: 'limit must be a positive integer' } };
  const window = runLogWindow(logs, runId, { after, limit, tail: params.get('tail') === 'true' });
  return window ? { status: 200, json: window } : { status: 404, json: { error: 'run not found' } };
}

/** The daemon's cap on ids per GET /runs/logs request (handlers.MaxRunLogBatchIDs). */
export const MAX_RUN_LOG_BATCH_IDS = 200;
/** The daemon's cap on lines per GET /runs/logs response (handlers.MaxRunLogBatchLines). */
export const MAX_RUN_LOG_BATCH_LINES = 50000;

/**
 * GET /runs/logs?ids=…&tail=true&limit=N (#915): each known run's tail, keyed
 * by id; unknown ids are dropped. 400s match the daemon: missing, non-positive
 * or more than MAX_RUN_LOG_BATCH_IDS ids, a bad limit, or tail other than true.
 * Like the daemon, runs are added whole in ascending id order while the lines
 * fit in maxLines (never below one run's tail); the rest are in remaining_ids.
 */
export function serveRunLogsBatch(logs: MockLogs, params: URLSearchParams, maxLines = MAX_RUN_LOG_BATCH_LINES): MockResponse {
  const raw = params.get('ids') ?? '';
  if (!raw) return { status: 400, json: { error: 'ids is required' } };
  const parts = raw.split(',');
  if (parts.length > MAX_RUN_LOG_BATCH_IDS) return { status: 400, json: { error: `at most ${MAX_RUN_LOG_BATCH_IDS} ids per request` } };
  if (!parts.every((p) => /^\d+$/.test(p) && Number(p) > 0)) return { status: 400, json: { error: 'ids must be positive integers' } };
  const limit = positiveInt(params.get('limit'));
  if (limit === null) return { status: 400, json: { error: 'limit must be a positive integer' } };
  const tail = params.get('tail');
  if (tail && tail !== 'true') return { status: 400, json: { error: 'only tail=true is supported' } };
  const runs: Record<string, { entries: MockRunLogEntry[]; last_id: number }> = {};
  const remaining_ids: number[] = [];
  // Like the daemon, an omitted limit means 500 (parseLogLimit).
  const cap = Math.max(maxLines, Math.min(limit ?? 500, 1000));
  let total = 0;
  for (const id of [...new Set(parts.map(Number))].sort((a, b) => a - b)) {
    const window = runLogWindow(logs, id, { tail: true, limit });
    if (!window) continue;
    total += window.entries.length;
    if (total > cap) remaining_ids.push(id);
    else runs[String(id)] = { entries: window.entries, last_id: window.last_id };
  }
  return { status: 200, json: { runs, remaining_ids } };
}
