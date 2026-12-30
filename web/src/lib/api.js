import { buildApiRequest, buildRestoreApprovalRequest, buildRestoreReviewRequest, buildRestoreStopRequest, isProxyMode } from './runtime-config.js'
import { markAuthRequired } from './auth.svelte.js'
import { markUnreachable } from './daemon-outage.js'

/** @type {boolean} */
let _isReplica = false

/** Returns true if connected to a read-only replica instance. */
export function isReplicaMode() { return _isReplica }

/** Set replica mode (called once during app init). */
export function setReplicaMode(val) { _isReplica = val }

/**
 * Asks for a key when the daemon refuses a direct browser, for example after the
 * key was rotated or revoked. Call on every response a direct fetch gets.
 * @param {Response} res
 */
export function noteUnauthorized(res) {
  if (res.status === 401 && !isProxyMode()) markAuthRequired()
}

const REQUEST_TIMEOUT_MS = 15000
// Connection tests reach an arbitrary, possibly slow remote, so they get a
// longer ceiling than normal CRUD calls (which stay at REQUEST_TIMEOUT_MS).
const TEST_TIMEOUT_MS = 60000
// A few requests legitimately run for minutes: restore-point contents
// enumerates a whole archive index on remote storage (issue #449), and the
// dedup key rewrap after a recovery derives a key per destination (#451).
// Layer order: daemon 120 s (handlers.RestorePointContentsWriteTimeout,
// handlers.DedupRewrapWriteTimeout) < Unraid proxy 125 s
// (VAULT_HTTP_TIMEOUT_CONTENTS in plugin/pages/include/api.php) < browser 130 s.
export const LONG_REQUEST_TIMEOUT_MS = 130000
// handlers.MaxRunLogBatchIDs: the most run ids one GET /runs/logs may name.
export const RUN_LOG_BATCH_MAX_IDS = 200
export const RESTORE_POINT_CONTENTS_TIMEOUT_MS = LONG_REQUEST_TIMEOUT_MS

// The AbortError a cancelled request rejects with. signal.reason is missing in
// older embedded webviews, so build one when it is.
function abortReason(signal) {
  return signal.reason ?? new DOMException('The request was aborted', 'AbortError')
}

/**
 * Send one API request with an abort timeout. Non-2xx responses throw an Error
 * carrying the server's message and the HTTP `status`. A caller's `signal`
 * cancels the request too (#915): it then rejects with an AbortError, which is
 * the caller's own doing, so it is never reported as the daemon being
 * unreachable.
 */
async function request(method, path, body = null, { timeoutMs = REQUEST_TIMEOUT_MS, buildRequest = buildApiRequest, acceptConflict = false, signal } = {}) {
  if (signal?.aborted) throw abortReason(signal)
  const { url, options } = buildRequest(method, path, { body })
  const controller = new AbortController()
  const timer = setTimeout(() => controller.abort(), timeoutMs)
  const cancel = () => controller.abort()
  signal?.addEventListener('abort', cancel, { once: true })
  let res
  let text
  try {
    res = await fetch(url, { ...options, signal: controller.signal })
    if (res.status === 204) return null
    // Read the body under the same abort timer — a slow body read must time out
    // too. Read as text first so empty / non-JSON bodies (e.g. a 502 from an
    // upstream proxy) surface a clean HTTP status rather than a JSON parse error.
    text = await res.text()
  } catch (err) {
    if (signal?.aborted) throw abortReason(signal)
    // Only the transport lands here: the request never got an answer from the
    // daemon, so the Dashboard may call it an outage (daemon-outage.js).
    if (err.name === 'AbortError') throw markUnreachable(new Error('Request timed out', { cause: err }))
    throw markUnreachable(err)
  } finally {
    clearTimeout(timer)
    signal?.removeEventListener('abort', cancel)
  }
  let data = null
  if (text) {
    try { data = JSON.parse(text) } catch { /* non-JSON body */ }
  }
  if (!res.ok && !(acceptConflict && res.status === 409)) {
    noteUnauthorized(res)
    const msg = res.status === 401
      ? 'Not authorized — your session or API key may have expired.'
      : (data && data.error) || `HTTP ${res.status}`
    const err = new Error(msg)
    err.status = res.status
    if (data && data.code) err.code = data.code
    if (data && data.conflicts) err.conflicts = data.conflicts
    if (data && data.unmet_gates) err.unmet_gates = data.unmet_gates
    if (data && data.validation) err.validation = data.validation
    // A failed Dead Man's Switch Test Ping still reports what the monitor said.
    if (data && 'latency_ms' in data) err.ping = { status_code: data.status_code, latency_ms: data.latency_ms }
    throw err
  }
  return data
}

// A Flash Drive download restores the whole boot drive into staging before
// the first byte, then streams it. Layer order: daemon 30 min
// (handlers.FlashExportWriteTimeout) < Unraid proxy 1830 s
// (VAULT_HTTP_TIMEOUT_DOWNLOAD) < browser 1860 s.
export const FLASH_DOWNLOAD_TIMEOUT_MS = 1860000

/** The file name from a Content-Disposition header, or a fallback. */
function dispositionFilename(header, fallback = 'download') {
  if (!header) return fallback
  const star = /filename\*\s*=\s*(?:utf-8|UTF-8)''([^;]+)/.exec(header)
  if (star) {
    try { return decodeURIComponent(star[1].trim()) } catch { /* fall through */ }
  }
  const plain = /filename\s*=\s*"?([^";]+)"?/.exec(header)
  return plain ? plain[1].trim() : fallback
}

/**
 * POST a download request and return { blob, filename }. Non-2xx responses
 * throw an Error with the server's message and the HTTP `status`.
 */
async function downloadPost(path, body) {
  const { url, options } = buildApiRequest('POST', path, { body })
  const controller = new AbortController()
  const timer = setTimeout(() => controller.abort(), FLASH_DOWNLOAD_TIMEOUT_MS)
  try {
    const res = await fetch(url, { ...options, signal: controller.signal })
    if (!res.ok) {
      noteUnauthorized(res)
      const text = await res.text().catch(() => '')
      let data = null
      if (text) {
        try { data = JSON.parse(text) } catch { /* non-JSON body */ }
      }
      const err = new Error(res.status === 401
        ? 'Not authorized — your session or API key may have expired.'
        : (data && data.error) || `HTTP ${res.status}`)
      err.status = res.status
      if (data && data.code) err.code = data.code
      throw err
    }
    const blob = await res.blob()
    return { blob, filename: dispositionFilename(res.headers.get('Content-Disposition')) }
  } catch (err) {
    if (err.name === 'AbortError') throw new Error('Download timed out', { cause: err })
    throw err
  } finally {
    clearTimeout(timer)
  }
}

const discovery = (path) => _isReplica
  ? Promise.resolve({ items: [], available: false })
  : request('GET', path)

export const api = {
  // Health
  health: () => request('GET', '/health'),
  getHealthSummary: () => request('GET', '/health/summary'),

  // Release
  getChangelog: async () => {
    const body = await request('GET', '/release/changelog')
    return (body && body.releases) || []
  },
  getLatestRelease: () => request('GET', '/release/latest'),

  // Storage
  listStorage: () => request('GET', '/storage'),
  getStorage: (id) => request('GET', `/storage/${id}`),
  createStorage: (data) => request('POST', '/storage', data),
  updateStorage: (id, data) => request('PUT', `/storage/${id}`, data),
  deleteStorage: (id, { deleteFiles = false, force = false } = {}) => {
    const params = new URLSearchParams()
    if (deleteFiles) params.set('deleteFiles', 'true')
    if (force) params.set('force', 'true')
    const qs = params.toString()
    return request('DELETE', `/storage/${id}${qs ? '?' + qs : ''}`)
  },
  testStorage: (id) => request('POST', `/storage/${id}/test`, null, { timeoutMs: TEST_TIMEOUT_MS }),
  // Test an unsaved config from the add/edit modal ({ type, config } where
  // config is the JSON-stringified blob). Returns { success, error? }.
  testStorageConfig: (payload) => request('POST', '/storage/test', payload, { timeoutMs: TEST_TIMEOUT_MS }),
  // Read-only check of an unsaved config ({ id?, type, config }) for a
  // deduplicated repository, used by Disaster Recovery Step 1 before it saves
  // (#900). Returns { dedup_repository: boolean }; throws when the storage
  // can't be read.
  detectStorageDedup: (payload) => request('POST', '/storage/detect-dedup', payload, { timeoutMs: TEST_TIMEOUT_MS }),
  // Google Drive sign-in for an unsaved destination: gdriveConnect returns the
  // code to enter at Google, and gdrivePoll asks once whether that is done.
  gdriveStatus: () => request('GET', '/storage/gdrive'),
  gdriveConnect: (payload) => request('POST', '/storage/gdrive/connect', payload, { timeoutMs: TEST_TIMEOUT_MS }),
  gdrivePoll: (payload) => request('POST', '/storage/gdrive/poll', payload, { timeoutMs: TEST_TIMEOUT_MS }),
  // On-demand storage capacity probe (Task 9 in storage-capacity feature).
  // 30s ceiling on the server side; returns { capacity: {...} } on success.
  refreshCapacity: (id) => request('POST', `/storage/${id}/capacity-check`),
  // Manually close the circuit breaker for a storage destination. The
  // breaker is otherwise managed automatically by the runner / pre-flight
  // check. Returns 204 on success and resets consecutive_failures to 0.
  closeBreaker: (id) => request('POST', `/storage/${id}/breaker/close`),
  // after is the `next` of an earlier scan, for Proxmox Backup Server only.
  scanStorage: (id, path = '', passphrase = '', after = '') => {
    const params = new URLSearchParams()
    if (path) params.set('path', path)
    const qs = params.toString()
    return request('POST', `/storage/${id}/scan${qs ? '?' + qs : ''}`, after ? { after } : passphrase ? { path, passphrase } : null, { timeoutMs: LONG_REQUEST_TIMEOUT_MS })
  },
  importBackups: (id, backups, passphrase = '') =>
    request('POST', `/storage/${id}/import`, { backups, ...(passphrase ? { passphrase } : {}) }, { timeoutMs: LONG_REQUEST_TIMEOUT_MS }),
  // Restore the Vault database from a backup on this destination. With
  // verifyOnly the server only checks the file (and passphrase, when
  // encrypted) without touching the live DB.
  restoreDB: (id, storagePath, passphrase = '', verifyOnly = false) =>
    request('POST', `/storage/${id}/restore-db`,
      { storage_path: storagePath, passphrase, verify_only: verifyOnly },
      // A real restore downloads + swaps the whole DB — give it 10 minutes
      // so a slow remote doesn't abort the request client-side mid-restore.
      { timeoutMs: verifyOnly ? TEST_TIMEOUT_MS : 600000 }),
  // List database backups found under _vault on this destination, latest
  // first then newest→oldest.
  listDBBackups: (id) => request('GET', `/storage/${id}/db-backups`),
  getDependentJobs: (id) => request('GET', `/storage/${id}/jobs`),

  // Jobs
  listJobs: (details = false) => request('GET', details ? '/jobs?details=true' : '/jobs'),
  // The restore wizard also lists items that only retained restore points
  // still hold, such as a deleted container (#669).
  listJobsForRestore: () => request('GET', '/jobs?details=true&history=true'),
  getJob: (id) => request('GET', `/jobs/${id}`),
  createJob: (data) => request('POST', '/jobs', data),
  updateJob: (id, data) => request('PUT', `/jobs/${id}`, data),
  // Sets only name and/or enabled, so an older copy of the Job in this tab
  // cannot undo other settings (#1046).
  patchJob: (id, patch) => request('PATCH', `/jobs/${id}`, patch),
  deleteJob: (id, deleteFiles = false) => request('DELETE', `/jobs/${id}${deleteFiles ? '?deleteFiles=true' : ''}`),
  getStaleItems: (id) => request('GET', `/jobs/${id}/stale-items`),
  deleteJobItem: (id, itemId) => request('DELETE', `/jobs/${id}/items/${itemId}`),
  removeStaleItems: (id) => request('POST', `/jobs/${id}/stale-items/remove`),
  getJobHistory: (id, limit = 50) => request('GET', `/jobs/${id}/history?limit=${limit}`),
  getHistory: (limitPerJob = 200) => request('GET', `/history?limit_per_job=${limitPerJob}`),
  // The newest runs on the server, whichever Jobs they belong to.
  getRecentRuns: (limit = 50) => request('GET', `/history?limit=${limit}`),
  // getHistoryTrend returns server-bucketed backup-size or job-duration totals
  // (run/day/week buckets depending on period) for the History page's trend
  // charts. `metric` is "size" (default), "duration", or "runs" for one point
  // per Backup Run that made a backup.
  getHistoryTrend: (period = '30d', metric = 'size') =>
    request('GET', `/history/trend?period=${encodeURIComponent(period)}&metric=${encodeURIComponent(metric)}`),
  // Manually trigger a storage destination health check; returns
  // {status: "ok"|"failed", error: string}. Uses the long-route timeout
  // because a slow connectivity probe (30s) + capacity probe (60s) can
  // exceed the default 15s timeout (#729).
  healthCheckStorage: (id) =>
    request('POST', `/storage/${id}/health-check`, null, { timeoutMs: LONG_REQUEST_TIMEOUT_MS }),
  // Orphan GC: scan returns {orphans, total_bytes}; delete consumes a
  // paths array that must still be orphaned (server re-checks).
  scanStorageOrphans: (id) => request('POST', `/storage/${id}/scan-orphans`),
  deleteStorageOrphans: (id, paths) => request('POST', `/storage/${id}/delete-orphans`, { paths }),
  // Dedup: per-destination chunk-store stats (refreshed every 30s by the
  // Storage page) and async mark-and-sweep GC (returns 202 + gc_run_id;
  // dedup_gc_complete WS event carries the final result).
  dedupStats: (id) => request('GET', `/storage/${id}/dedup-stats`),
  runDedupGC: (id) => request('POST', `/storage/${id}/gc`),
  getRestorePoints: (id) => request('GET', `/jobs/${id}/restore-points`),
  // getRetentionPreview asks the server what a hypothetical Long-Term Retention
  // (LTR) policy would do to a job's current restore points. Used by the Jobs
  // wizard to show "would keep X of Y" as the user tunes the keep_* fields.
  getRetentionPreview: (id, policy) => {
    const qs = new URLSearchParams()
    for (const [k, v] of Object.entries(policy)) {
      if (Number.isFinite(v) && v > 0) qs.set(k, String(v))
    }
    return request('GET', `/jobs/${id}/retention-preview?${qs.toString()}`)
  },
  deleteRestorePoint: (jobId, rpId) => request('DELETE', `/jobs/${jobId}/restore-points/${rpId}`),
  // getRestorePointContents fetches the tar-index sidecar for one item at a
  // restore point, returning {version, archive, files:[{path,size,mode,modtime,is_dir}]}.
  // `file` is optional; omit to let the server pick the first index sidecar it finds
  // in the item's directory (right call for single-archive items like folders/plugins).
  getRestorePointContents: (jobId, rpId, item, file) =>
    request('GET', `/jobs/${jobId}/restore-points/${rpId}/contents?item=${encodeURIComponent(item)}${file ? `&file=${encodeURIComponent(file)}` : ''}`,
      null, { timeoutMs: RESTORE_POINT_CONTENTS_TIMEOUT_MS }),
  runJob: (id) => request('POST', `/jobs/${id}/run`),
  cancelJob: (id) => request('POST', `/jobs/${id}/cancel`),
  cancelQueueEntry: (id) => request('POST', `/queue/${id}/cancel`),
  listStorageFiles: (id, prefix = '') => request('GET', `/storage/${id}/list${prefix ? `?prefix=${encodeURIComponent(prefix)}` : ''}`),
  downloadStorageFile: async (id, path) => {
    const { url, options } = buildApiRequest('GET', `/storage/${id}/files?path=${encodeURIComponent(path)}`, {})
    const res = await fetch(url, options)
    noteUnauthorized(res)
    if (res.status === 401) throw new Error('Not authorized — your session or API key may have expired.')
    if (!res.ok) {
      const text = await res.text().catch(() => '')
      let data = null
      if (text) {
        try { data = JSON.parse(text) } catch { /* non-JSON body */ }
      }
      throw new Error((data && data.error) || text || `HTTP ${res.status}`)
    }
    return res.blob()
  },
  restoreJob: (id, data) => request('POST', `/jobs/${id}/restore`, data),
  // preflightRestore runs cheap pre-restore checks (storage reachable, backup
  // present, decryptable, free space) and returns { ok, checks:[{id,label,status,detail,code?}] }.
  // code says why a locked Deduplicated Destination does not open (#1013).
  preflightRestore: (jobId, rpId, data) =>
    request('POST', `/jobs/${jobId}/restore-points/${rpId}/preflight`, data),
  // restoreWriteTargets takes the pre-flight's body and returns
  // { items:[{name,type,status,reason?,write_targets:[{kind,path?,mount?,name?,clearable?}]}] },
  // the exact host paths each selected container or VM restore writes (#716).
  // The server answers within 8 s, inside the normal request timeout.
  restoreWriteTargets: (jobId, rpId, data) =>
    request('POST', `/jobs/${jobId}/restore-points/${rpId}/write-targets`, data),
  getNextRuns: () => request('GET', '/jobs/next-runs'),
  getNextRun: (id) => request('GET', `/jobs/${id}/next-run`),
  previewSchedule: (schedule, count = 3) => request('GET', `/jobs/schedule-preview?schedule=${encodeURIComponent(schedule)}&count=${count}`),

  // Runner
  getRunnerStatus: () => request('GET', '/runner/status'),
  getRun: (runId) => request('GET', `/runs/${encodeURIComponent(runId)}`),

  // Mounts (#312)
  listMounts: (activeOnly = true) => request('GET', `/mounts?active=${activeOnly}`),
  getMount: (id) => request('GET', `/mounts/${id}`),
  mountRestorePoint: (jobId, rpId) =>
    request('POST', `/jobs/${jobId}/restore-points/${rpId}/mount`, null, { timeoutMs: TEST_TIMEOUT_MS }),
  unmount: (id) => request('POST', `/mounts/${id}/unmount`),

  // Discovery
  browse: (path = '', { includeZfs = false } = {}) => {
    const params = new URLSearchParams()
    if (path) params.set('path', path)
    if (includeZfs) params.set('include_zfs', 'true')
    const qs = params.toString()
    return request('GET', `/browse${qs ? '?' + qs : ''}`)
  },
  browseFiles: (path = '', { includeZfs = false } = {}) => {
    const params = new URLSearchParams({ files: 'true' })
    if (path) params.set('path', path)
    if (includeZfs) params.set('include_zfs', 'true')
    return request('GET', `/browse?${params.toString()}`)
  },
  // Lightweight existence check used by the Items wizard to validate custom
  // folder items. Returns {exists, is_dir} and never errors for missing
  // paths.
  pathExists: (path) => request('GET', `/path-exists?path=${encodeURIComponent(path)}`),
  listContainers: () => discovery('/containers'),
  listVMs: () => discovery('/vms'),
  listFolders: () => discovery('/folders'),
  listPlugins: () => discovery('/plugins'),
  listZFSDatasets: () => discovery('/zfs'),
  // Flash Drive Backup scopes and the safety exclusions the engine always
  // applies, for the Job Editor's read-only chips (#796).
  getFlashPreset: () => request('GET', '/presets/flash'),
  // Flash Drive downloads (#797): the Unraid USB Creator compatible ZIP
  // ({ item?, disable_autostart?, passphrase?, paths? }) and one file
  // ({ item?, path, disable_autostart?, passphrase? }). Both resolve to
  // { blob, filename }.
  downloadFlashZip: (rpId, body = {}) => downloadPost(`/restore-points/${rpId}/flash-zip`, body),
  downloadFlashFile: (rpId, body) => downloadPost(`/restore-points/${rpId}/flash-file`, body),

  // Settings
  getSettings: () => request('GET', '/settings'),
  updateSettings: (data) => request('PUT', '/settings', data),
  // Confirms a copy of this server's vault.key is kept off the server (#714).
  acknowledgeServerKey: () => request('POST', '/settings/server-key/acknowledge', {}),
  getEncryptionStatus: () => request('GET', '/settings/encryption'),
  // A browser that uses the API key must prove it knows the current passphrase (#1068).
  setEncryption: (passphrase, currentPassphrase = '') =>
    request('POST', '/settings/encryption', { passphrase, ...(currentPassphrase && { current_passphrase: currentPassphrase }) }),
  verifyEncryption: (passphrase) => request('POST', '/settings/encryption/verify', { passphrase }),
  getEncryptionPassphrase: () => request('GET', '/settings/encryption/passphrase'),

  // API Key
  getAPIKeyStatus: () => request('GET', '/settings/api-key'),
  listRestoreRequests: ({ status = 'pending', before } = {}) => {
    const params = new URLSearchParams({ status })
    if (before) params.set('before', before)
    return request('GET', `/restore-requests?${params}`)
  },
  getRestoreRequest: (id) => request('GET', `/restore-requests/${encodeURIComponent(id)}`),
  reviewRestoreRequestMetadata: (id, reviewDigest, passphrase) => request('POST', id, { reviewDigest, passphrase }, {
    buildRequest: buildRestoreReviewRequest, timeoutMs: LONG_REQUEST_TIMEOUT_MS,
  }),
  approveRestoreRequest: (id, reviewDigest, passphrase) => request('POST', id, { reviewDigest, passphrase }, {
    buildRequest: buildRestoreApprovalRequest, timeoutMs: LONG_REQUEST_TIMEOUT_MS,
  }),

  stopRestoreRun: (id) => request('POST', id, null, {
    buildRequest: buildRestoreStopRequest, acceptConflict: true,
  }),

  listAssistantKeys: () => request('GET', '/settings/assistant-keys'),
  createAssistantKey: (name) => request('POST', '/settings/assistant-keys', { name }),
  setAssistantRestoreRequest: (id, enabled) => request('PATCH', `/settings/assistant-keys/${id}`, { restore_request: enabled }),
  revokeAssistantKey: (id) => request('DELETE', `/settings/assistant-keys/${id}`),
  generateAPIKey: () => request('POST', '/settings/api-key/generate'),
  revealAPIKey: () => request('GET', '/settings/api-key/key'),
  rotateAPIKey: () => request('POST', '/settings/api-key/rotate'),
  revokeAPIKey: () => request('DELETE', '/settings/api-key'),

  // Staging
  getStagingInfo: () => request('GET', '/settings/staging'),
  getDatabaseInfo: () => request('GET', '/settings/database'),
  setSnapshotPath: (path) => request('PUT', '/settings/database', { snapshot_path: path }),
  setUSBBackupEnabled: (enabled) => request('PUT', '/settings/database', { usb_backup_enabled: Boolean(enabled) }),
  setStagingOverride: (override) => request('PUT', '/settings/staging', { override }),

  // Appdata
  getAppdataPath: () => request('GET', '/settings/appdata'),
  setAppdataPath: (path) => request('PUT', '/settings/appdata', { path }),

  // Notification Channels (ADR 0015). A test send may wait on a slow
  // endpoint, so it gets the long timeout.
  getNotificationEvents: () => request('GET', '/notifications/events'),
  listNotificationChannels: () => request('GET', '/notifications/channels'),
  getNotificationChannel: (id) => request('GET', `/notifications/channels/${id}`),
  createNotificationChannel: (data) => request('POST', '/notifications/channels', data),
  updateNotificationChannel: (id, data) => request('PUT', `/notifications/channels/${id}`, data),
  deleteNotificationChannel: (id) => request('DELETE', `/notifications/channels/${id}`),
  testNotificationChannel: (id) => request('POST', `/notifications/channels/${id}/test`, null, { timeoutMs: LONG_REQUEST_TIMEOUT_MS }),
  testNotificationDraft: (draft) => request('POST', '/notifications/channels/test', draft, { timeoutMs: LONG_REQUEST_TIMEOUT_MS }),
  // Dead Man's Switch (#788). Test Pings may retry once, so they get the long timeout.
  getDeadMansSwitch: () => request('GET', '/dead-mans-switch'),
  updateDeadMansSwitch: (data) => request('PUT', '/dead-mans-switch', data),
  testDeadMansSwitch: (draft = null) => request('POST', '/dead-mans-switch/test', draft, { timeoutMs: LONG_REQUEST_TIMEOUT_MS }),
  getJobDeadMansSwitch: (jobId) => request('GET', `/jobs/${jobId}/dead-mans-switch`),
  updateJobDeadMansSwitch: (jobId, data) => request('PUT', `/jobs/${jobId}/dead-mans-switch`, data),
  deleteJobDeadMansSwitch: (jobId) => request('DELETE', `/jobs/${jobId}/dead-mans-switch`),
  testJobDeadMansSwitch: (jobId, draft = null) => request('POST', `/jobs/${jobId}/dead-mans-switch/test`, draft, { timeoutMs: LONG_REQUEST_TIMEOUT_MS }),

  // Server key (vault.key) as the raw file, for an off-server copy (#451).
  downloadServerKey: async () => {
    const { url, options } = buildApiRequest('GET', '/settings/server-key', {})
    const res = await fetch(url, options)
    noteUnauthorized(res)
    if (!res.ok) {
      const data = await res.json().catch(() => ({}))
      const err = new Error(data.error || `HTTP ${res.status}`)
      err.status = res.status
      throw err
    }
    return res.blob()
  },
  // Disaster Recovery Kit ZIP (#784). vault.key goes in only when asked for,
  // and the daemon allows that only from its own host.
  exportRecoveryKit: async (includeServerKey = false) => {
    const { url, options } = buildApiRequest('POST', '/recovery/kit', { body: { include_server_key: includeServerKey === true } })
    const res = await fetch(url, options)
    noteUnauthorized(res)
    if (!res.ok) {
      const data = await res.json().catch(() => ({}))
      const err = new Error(data.error || `HTTP ${res.status}`)
      err.status = res.status
      throw err
    }
    const match = /filename="(vault-dr-kit-[A-Za-z0-9._-]+\.zip)"/.exec(res.headers.get('content-disposition') || '')
    return { blob: await res.blob(), filename: match ? match[1] : 'vault-dr-kit.zip' }
  },
  // After a recovery, re-seal dedup destinations with this server's key using
  // the backup passphrase (#451). An empty passphrase only reports status.
  rewrapDedupKeys: (passphrase = '') =>
    request('POST', '/storage/dedup-keys/rewrap', { passphrase }, { timeoutMs: LONG_REQUEST_TIMEOUT_MS }),

  // Live heap, GC and RSS statistics plus memory-limit state (#500)
  getRuntime: () => request('GET', '/settings/runtime'),

  // Diagnostics
  downloadDiagnostics: async () => {
    const { url, options } = buildApiRequest('GET', '/settings/diagnostics', {})
    const res = await fetch(url, options)
    noteUnauthorized(res)
    if (!res.ok) {
      const data = await res.json().catch(() => ({}))
      throw new Error(data.error || `HTTP ${res.status}`)
    }
    return res.blob()
  },

  // Activity Log
  // `signal` lets the Logs page cancel its history load when it is left (#915).
  getActivity: (limit = 100, category = '', beforeId = 0, { signal } = {}) =>
    request('GET', `/activity?limit=${limit}${category ? '&category=' + encodeURIComponent(category) : ''}${beforeId ? '&before_id=' + beforeId : ''}`, null, { signal }),
  countActivity: () => request('GET', '/activity/count'),
  purgeActivity: () => request('DELETE', '/activity'),

  // Run Log (per-run streaming log, issue #328)
  // tail=true fetches the run's NEWEST `limit` lines (oldest-first within
  // that window) instead of the oldest, so the console always receives the
  // end-of-run summary line even for runs longer than the limit.
  getRunLogs: (runId, { after = 0, limit = 500, tail = false, signal } = {}) =>
    request('GET', `/runs/${runId}/logs?after=${after}&limit=${limit}${tail ? '&tail=true' : ''}`, null, { signal }),
  // The tails of several runs in one request (#915): { runs: { "<id>": {
  // entries, last_id } }, remaining_ids }. Unknown runs are left out. The
  // daemon takes at most RUN_LOG_BATCH_MAX_IDS ids per request and lists in
  // remaining_ids the runs a response left out to stay within its line cap.
  getRunLogsBatch: (runIds, { limit = 1000, signal } = {}) =>
    request('GET', `/runs/logs?ids=${runIds.join(',')}&tail=true&limit=${limit}`, null, { signal }),

  // History
  acknowledgeRuns: (ids, reason) => request('POST', '/runs/ack', { ids, reason }),
  purgeHistory: () => request('DELETE', '/history'),

  // Recovery
  getRecoveryPlan: () => request('GET', '/recovery/plan'),
  // Restore Drills (#793): restore Database Dumps into Vault-owned staging
  // and check them. Starting resolves to the running drill; 409 means another
  // drill is running.
  getRecoveryDrills: () => request('GET', '/recovery/drills'),
  startJobDrill: (jobId) => request('POST', `/jobs/${jobId}/drills`, {}),
  startRestorePointDrill: (jobId, rpId) => request('POST', `/jobs/${jobId}/restore-points/${rpId}/drills`, {}),
  listJobDrills: (jobId, limit = 50) => request('GET', `/jobs/${jobId}/drills?limit=${limit}`),
  getJobDrill: (jobId, drillId) => request('GET', `/jobs/${jobId}/drills/${drillId}`),
  cancelJobDrill: (jobId, drillId) => request('POST', `/jobs/${jobId}/drills/${drillId}/cancel`, {}),
  // A Job's drill schedule alone, from the Disaster Recovery page (#855).
  updateJobDrillSchedule: (jobId, schedule) => request('PUT', `/jobs/${jobId}/drill-schedule`, { drill_schedule: schedule }),
  // Drill Targets (#856): containers whose data every drill into them
  // replaces. Listed by getRecoveryDrills as drill_targets.
  addDrillTarget: (containerName, dbKind) =>
    request('POST', '/recovery/drill-targets', { container_name: containerName, db_kind: dbKind, confirm: true }, { timeoutMs: TEST_TIMEOUT_MS }),
  deleteDrillTarget: (id) => request('DELETE', `/recovery/drill-targets/${id}`),
  // Database containers with whether each can be a Drill Target, and why not.
  // Both ask Docker (up to 30 s; the server allows 45 s), so they wait 60 s.
  getDrillTargetCandidates: () => request('GET', '/recovery/drill-targets/candidates', null, { timeoutMs: TEST_TIMEOUT_MS }),
  // Disaster recovery: audit configured storage/job-item paths against this
  // server's filesystem, then remap the ones that no longer exist.
  pathAudit: () => request('GET', '/recovery/path-audit'),
  pathRemap: (updates) => request('POST', '/recovery/path-remap', { updates }),

  // Anomalies
  listAnomalies: (filter = {}) => {
    const params = new URLSearchParams()
    if (filter.state) params.set('state', filter.state)
    if (filter.severity) params.set('severity', filter.severity)
    if (filter.scope_kind) params.set('scope_kind', filter.scope_kind)
    if (filter.scope_id) params.set('scope_id', String(filter.scope_id))
    if (filter.since) params.set('since', filter.since)
    if (filter.limit) params.set('limit', String(filter.limit))
    if (filter.order) params.set('order', filter.order)
    if (filter.cursor) params.set('cursor', filter.cursor)
    const qs = params.toString()
    return request('GET', `/anomalies${qs ? '?' + qs : ''}`)
  },
  getAnomaly: (id) => request('GET', `/anomalies/${id}`),
  ackAnomaly: (id, action, reason = '', by = '') =>
    request('POST', `/anomalies/${id}/ack`, { action, reason, by }),
  bulkAckAnomalies: (ids, action, reason = '', by = '') =>
    request('POST', '/anomalies/ack-bulk', { ids, action, reason, by }),
  getJobBaseline: (jobId) => request('GET', `/jobs/${jobId}/baseline`),
  getCapacityTrajectory: (destId) => request('GET', `/destinations/${destId}/capacity-trajectory`),

  // Replication
  listReplicationSources: () => request('GET', '/replication'),
  getReplicationSource: (id) => request('GET', `/replication/${id}`),
  createReplicationSource: (data) => request('POST', '/replication', data),
  updateReplicationSource: (id, data) => request('PUT', `/replication/${id}`, data),
  deleteReplicationSource: (id) => request('DELETE', `/replication/${id}`),
  testReplicationSource: (id) => request('POST', `/replication/${id}/test`, null, { timeoutMs: TEST_TIMEOUT_MS }),
  testReplicationURL: (url, apiKey = '') => request('POST', '/replication/test-url', { url, api_key: apiKey }, { timeoutMs: TEST_TIMEOUT_MS }),
  syncReplicationSource: (id) => request('POST', `/replication/${id}/sync`),
  listReplicatedJobs: (id) => request('GET', `/replication/${id}/jobs`),

  // AppData Backup Guided Migration (#755 / #758)
  detectAppdataMigration: () => request('GET', '/migrations/appdata/detect'),
  listAppdataMigrationSessions: () => request('GET', '/migrations/appdata/sessions'),
  discoverAppdataMigration: (data) =>
    request('POST', '/migrations/appdata/sessions/discover', data, { timeoutMs: TEST_TIMEOUT_MS }),
  getAppdataMigrationSession: (id) => request('GET', `/migrations/appdata/sessions/${id}`),
  refreshAppdataMigrationSession: (id) =>
    request('POST', `/migrations/appdata/sessions/${id}/refresh`, null, { timeoutMs: TEST_TIMEOUT_MS }),
  cancelAppdataMigrationOperation: (id) =>
    request('POST', `/migrations/appdata/sessions/${id}/cancel`),
  verifyMigrationSession: (id, data = {}) =>
    request('POST', `/migrations/appdata/sessions/${id}/verify`, data, { timeoutMs: TEST_TIMEOUT_MS }),
  getMigrationArtifactContents: (sessionId, artifactId, params = {}) => {
    const qs = new URLSearchParams()
    if (params.limit != null) qs.set('limit', String(params.limit))
    if (params.offset != null) qs.set('offset', String(params.offset))
    if (params.prefix) qs.set('prefix', params.prefix)
    const query = qs.toString()
    return request('GET', `/migrations/appdata/sessions/${sessionId}/artifacts/${artifactId}/contents${query ? `?${query}` : ''}`, null, { timeoutMs: TEST_TIMEOUT_MS })
  },
  restoreMigrationArtifact: (sessionId, artifactId, data) =>
    request('POST', `/migrations/appdata/sessions/${sessionId}/artifacts/${artifactId}/restore`, data, {
      timeoutMs: LONG_REQUEST_TIMEOUT_MS,
    }),
  planInPlaceLegacyRestore: (sessionId, artifactId) =>
    request('POST', `/migrations/appdata/sessions/${sessionId}/artifacts/${artifactId}/inplace-plan`, null, {
      timeoutMs: TEST_TIMEOUT_MS,
    }),
  approveInPlaceLegacyRestore: (sessionId, artifactId, data) =>
    request('POST', `/migrations/appdata/sessions/${sessionId}/artifacts/${artifactId}/inplace-approve`, data),
  executeInPlaceLegacyRestore: (sessionId, artifactId, data) =>
    request('POST', `/migrations/appdata/sessions/${sessionId}/artifacts/${artifactId}/inplace-restore`, data, {
      timeoutMs: LONG_REQUEST_TIMEOUT_MS,
    }),
  importMigrationSets: (id, data) =>
    request('POST', `/migrations/appdata/sessions/${id}/import`, data, {
      timeoutMs: TEST_TIMEOUT_MS,
      acceptConflict: true,
    }),
  reconstructMigrationJobs: (id, data = {}) =>
    request('POST', `/migrations/appdata/sessions/${id}/reconstruct`, data, {
      timeoutMs: TEST_TIMEOUT_MS,
      acceptConflict: true,
    }),
  resolveMigrationReview: (id, reviewId, resolution, note = '') =>
    request('POST', `/migrations/appdata/sessions/${id}/reviews/${reviewId}`, { resolution, note }),
  completeMigrationSession: (id, data = { confirmed: true }) =>
    request('POST', `/migrations/appdata/sessions/${id}/complete`, data, { timeoutMs: TEST_TIMEOUT_MS }),
  removeImportedHistory: (jobId) =>
    request('DELETE', `/migrations/appdata/imported-history/${jobId}`),
  scanPreviousAppdataImports: () =>
    request('POST', '/migrations/appdata/repair/scan', null, { timeoutMs: TEST_TIMEOUT_MS }),
  applyPreviousAppdataImportRepair: (data = {}) =>
    request('POST', '/migrations/appdata/repair/apply', data, {
      timeoutMs: TEST_TIMEOUT_MS,
      acceptConflict: true,
    }),

  // Ignored items (#834)
  listIgnoredItems: () => request('GET', '/ignored-items'),
  addIgnoredItem: (itemType, itemName) =>
    request('POST', '/ignored-items', { item_type: itemType, item_name: itemName }),
  removeIgnoredItem: (itemType, itemName) =>
    request('DELETE', `/ignored-items/${encodeURIComponent(itemType)}/${encodeURIComponent(itemName)}`),
}
