<script>
  import { onMount, untrack } from 'svelte'
  import { fade, fly } from 'svelte/transition'
  import { cubicOut } from 'svelte/easing'
  import { navigate } from '../lib/router.svelte.js'
  import { api, isReplicaMode } from '../lib/api.js'
  import { onWsMessage } from '../lib/ws.svelte.js'
  import { capacityUsage } from '../lib/capacity.js'
  import { calendarDays, calendarTotals, sizeTrendChange } from '../lib/dashboardCharts.js'
  import { relTime, relTimeUntil, formatSpeed, formatBytes, largestBackupsByJob, formatInt, formatDate, itemDisplayLabel } from '../lib/utils.js'
  import { getProgress, handleProgressMessage, restoreFromStatus, syncFromStatus } from '../lib/progress.svelte.js'
  import { isJobRunningOrQueued } from '../lib/job-active.js'
  import ConfirmDialog from '../components/ConfirmDialog.svelte'
  import Skeleton from '../components/Skeleton.svelte'
  import ItemProgress from '../components/ItemProgress.svelte'
  import Toast from '../components/Toast.svelte'
  import Welcome from '../components/Welcome.svelte'
  import ComplianceBadge from '../components/ComplianceBadge.svelte'
  import StatusBanner from '../components/StatusBanner.svelte'
  import OffsiteCopyWarning from '../components/OffsiteCopyWarning.svelte'
  import SetupChecklist from '../components/SetupChecklist.svelte'
  import DrillHealthSummary from '../components/DrillHealthSummary.svelte'
  import ActivityTimeline from '../components/ActivityTimeline.svelte'
  import PullToRefresh from '../components/PullToRefresh.svelte'
  import LoadError from '../components/LoadError.svelte'
  import DaemonOutage from '../components/DaemonOutage.svelte'
  import { isDaemonUnreachable } from '../lib/daemon-outage.js'
  import { getAnomalyEnabled } from '../lib/settings.svelte.js'
  import { getAnomalies, listAllOpenAnomalies, setOpenList } from '../lib/anomalies.svelte.js'
  import { createDashboardLayout, SPAN_OPTIONS } from '../lib/dashboardLayout.svelte.js'
  import { packTiles } from '../lib/dashboardPack.js'
  import { attentionCaption, attentionHref, backupFailures, countRunOutcomes, deriveBackupStatus, healthText, healthTone, isDiscoveryIncomplete, mergeRunCounts, unhealthyStorage } from '../lib/backupStatus.js'
  import { classifyProtection, ignoredCountLabel, ignoredNotFoundNote, protectedPercent, protectionDot } from '../lib/protection.js'
  import { progressAnnouncement } from '../lib/progressAnnouncement.js'
  import { runStatusLabel } from '../lib/statusLabels.js'
  import InlineSpinner from '../components/InlineSpinner.svelte'
  import ItemIcon from '../components/ItemIcon.svelte'
  import { ICONS, ITEM_TYPE_ICONS, PAGE_ICONS } from '../lib/icons.js'
  import { sizeTrendClass } from '../lib/outcome-colour.js'
  import { getStyle } from '../lib/theme.svelte.js'

  const prefersReducedMotion = () =>
    typeof window !== 'undefined' && typeof window.matchMedia === 'function' && window.matchMedia('(prefers-reduced-motion: reduce)').matches

  // 14 perimeter pixel blocks on a 28x28 grid for the stepped Retro ring gauge (#618).
  const RETRO_RING_BLOCKS = [
    [12, 1], [17, 2], [21, 5], [24, 10],
    [24, 15], [21, 20], [17, 23], [12, 24],
    [7, 23], [3, 20], [1, 15], [1, 10],
    [3, 5], [7, 2],
  ]

  let loading = $state(true)
  let error = $state('')
  // The daemon can't be reached (proxy 502, network failure): one outage surface
  // replaces the status banner and the load error (#885).
  let outage = $state(false)
  let health = $state(null)
  let jobs = $state([])
  let storage = $state([])
  // The newest runs on the server, whichever Jobs they belong to (#1027). More
  // than the ten a tile shows, so "Run all" can't fill the list with runs that
  // have not finished yet.
  const NEWEST_RUNS = 50
  let newestRuns = $state([])
  const recentRuns = $derived(newestRuns.slice(0, 10))
  // A failed load is unknown, never "no runs" or "no schedule" (#681).
  let runsError = $state(false)
  let nextRunsError = $state(false)
  let containers = $state([])
  let vms = $state([])
  let folders = $state([])
  // Whether each discovery call succeeded. When one didn't, the job items in the
  // health summary stand in for that type (lib/protection.js).
  let discoveryAvailable = $state({ containers: false, vms: false, folders: false })
  let runningJob = $state(null)
  let runningAll = $state(false)
  let toast = $state({ message: '', type: 'info', key: 0 })
  let nextRuns = $state({})
  let healthSummary = $state(null)
  // A source the verdict relies on failed, so the page can't claim "healthy".
  let statusIncomplete = $state(false)
  let replicationSources = $state([])
  /** @type {Record<string, string>} */
  let settings = $state({})
  let liveSpeed = $state(null)
  let liveCumulativeBytes = $state(0)
  let liveStartTime = $state(null)
  let appdataMigrationDetected = $state(false)
  let appdataMigrationHasActive = $state(false)
  let appdataMigrationDismissed = $state(false)
  const APPDATA_BANNER_DISMISS_KEY = 'vault.appdata_migration_banner_dismissed'

  function dismissAppdataBanner() {
    appdataMigrationDismissed = true
    try {
      window.localStorage?.setItem(APPDATA_BANNER_DISMISS_KEY, '1')
    } catch {
      // Ignore storage errors in restricted environments
    }
  }

  async function checkAppdataMigrationBanner() {
    if (isReplicaMode()) return
    try {
      if (window.localStorage?.getItem(APPDATA_BANNER_DISMISS_KEY) === '1') {
        appdataMigrationDismissed = true
        return
      }
    } catch {
      // Ignore storage errors
    }
    try {
      const [det, sessRes] = await Promise.all([
        api.detectAppdataMigration().catch(() => null),
        api.listAppdataMigrationSessions().catch(() => null),
      ])
      if (!det?.detected) {
        appdataMigrationDetected = false
        return
      }
      const list = sessRes?.sessions || []
      const hasCompleted = list.some((s) => s.status === 'completed')
      appdataMigrationDetected = !hasCompleted
      appdataMigrationHasActive = list.some((s) => s.status !== 'completed')
    } catch {
      // Non-critical discovery banner — never block dashboard
    }
  }
  // Shared progress state (persists across page navigations)
  const progress = getProgress()
  const anomalies = getAnomalies()

  function showToast(message, type = 'info') {
    toast = { message, type, key: toast.key + 1 }
  }

  function fmtDur(s) {
    if (s == null || isNaN(s)) return ''
    if (s < 60) return `${Math.round(s)}s`
    const m = Math.floor(s / 60), ss = Math.round(s % 60)
    if (m < 60) return ss ? `${m}m ${ss}s` : `${m}m`
    const h = Math.floor(m / 60), mm = m % 60
    return mm ? `${h}h ${mm}m` : `${h}h`
  }

  // Debounce + in-flight guard for loadDashboard() triggered by burst-y
  // websocket events. Without this, rapid messages (e.g. a job that emits
  // many config_changed/run_started/run_completed in quick succession) can
  // queue up several overlapping fetches that each clobber the UI state.
  /** @type {ReturnType<typeof setTimeout> | null} */
  let dashboardReloadTimer = null
  let dashboardReloadInFlight = false
  let dashboardReloadPending = false

  function scheduleDashboardReload() {
    if (dashboardReloadTimer !== null) {
      clearTimeout(dashboardReloadTimer)
    }
    dashboardReloadTimer = setTimeout(() => {
      dashboardReloadTimer = null
      void runDashboardReload()
    }, 300)
  }

  async function runDashboardReload() {
    if (dashboardReloadInFlight) {
      // Coalesce: remember that another reload was requested while we were
      // mid-flight and run exactly one more after the current call returns.
      dashboardReloadPending = true
      return
    }
    dashboardReloadInFlight = true
    try {
      await loadDashboard()
    } finally {
      dashboardReloadInFlight = false
      if (dashboardReloadPending) {
        dashboardReloadPending = false
        scheduleDashboardReload()
      }
    }
  }

  onMount(() => {
    void runDashboardReload()
    void checkAppdataMigrationBanner()
    // Re-pack tiles whenever any tile's natural content height may have changed
    // (#947). A packed tile's box is fixed by its row span, so it doesn't resize
    // when its content does: watching the tile alone misses a disclosure that
    // opens or closes. So also re-pack on any DOM change inside a tile (expand
    // or collapse, data arriving), on a tile body outgrowing its box (images),
    // on a theme or font change, and on viewport resize. Content height
    // depends only on tile width, never on the row we assign, and compact()
    // only writes the grid's class and the tiles' own attributes, which
    // watchTileContent ignores — so applying a position can't loop.
    compactObs = new ResizeObserver(() => scheduleCompact())
    for (const el of Object.values(tileEls)) observeTile(el)
    const themeObs = new MutationObserver(() => scheduleCompact())
    themeObs.observe(document.documentElement, { attributes: true, attributeFilter: ['class'] })
    document.fonts?.addEventListener?.('loadingdone', scheduleCompact)
    const onResize = () => scheduleCompact()
    window.addEventListener('resize', onResize)
    // Restore progress overlay if a backup/restore is already running.
    api.getRunnerStatus().then(s => restoreFromStatus(s)).catch(() => {})
    const unsub = onWsMessage((msg) => {
      if (msg.type === 'runner_status_snapshot') {
        syncFromStatus(msg.status)
      }
      const jobNameResolver = (id) => jobs.find(j => j.id === id)?.name
      handleProgressMessage(msg, jobNameResolver)
      if (msg.type === 'item_backup_done' && msg.status !== 'failed') {
        liveCumulativeBytes += msg.size_bytes || 0
        if (!liveStartTime) liveStartTime = Date.now()
        const elapsed = (Date.now() - liveStartTime) / 1000
        if (elapsed > 0) liveSpeed = formatSpeed(liveCumulativeBytes, elapsed)
      }
      if (msg.type === 'job_run_completed' || msg.type === 'job_run_started' || msg.type === 'import_completed') {
        liveSpeed = null
        liveCumulativeBytes = 0
        liveStartTime = null
        scheduleDashboardReload()
      }
      if (msg.type === 'config_changed' || msg.type === 'job_runs_acknowledged' || msg.type === 'storage_health') {
        // Storage / job / replication CRUD or storage_health changes the inputs
        // to the 3-2-1 compliance widget, the protection-status panel, and the
        // recovery plan / unhealthy storage banner. Re-fetch so derived UI
        // stays current without a page reload.
        scheduleDashboardReload()
      }
    })
    return () => {
      unsub()
      if (dashboardReloadTimer !== null) {
        clearTimeout(dashboardReloadTimer)
        dashboardReloadTimer = null
      }
      compactObs?.disconnect()
      themeObs.disconnect()
      document.fonts?.removeEventListener?.('loadingdone', scheduleCompact)
      window.removeEventListener('resize', onResize)
      if (compactRaf) window.cancelAnimationFrame(compactRaf)
    }
  })

  // After the No Offsite Copy acknowledgement changes (#785).
  async function refreshHealthSummary() {
    healthSummary = await api.getHealthSummary().catch(() => healthSummary)
  }

  // Setup Readiness Checklist (#789). The summary says when it collapses
  // (every step met once, or hidden); a hide takes effect at once, even if
  // the summary can't be read again straight away.
  let setupChecklistHidden = $state(false)
  const setupChecklist = $derived(healthSummary?.setup_checklist ?? null)
  const showSetupChecklist = $derived(Boolean(setupChecklist) && !setupChecklist.collapsed && !setupChecklistHidden && !isReplicaMode() && !layout.editMode)
  function onSetupChecklistHidden() {
    setupChecklistHidden = true
    refreshHealthSummary()
  }

  // Counts the setting changes made here, at their start and end: a refresh
  // that was already reading must not put the old value back (#1063).
  let settingsChanges = 0
  async function changeSetting(key, value, failure, done = '') {
    const original = settings[key]
    settings = { ...settings, [key]: value }
    settingsChanges++
    try {
      await api.updateSettings({ [key]: value })
      if (done) showToast(done)
    } catch (e) {
      settings = { ...settings, [key]: original }
      showToast(e.message || failure, 'error')
    } finally {
      settingsChanges++
    }
  }

  async function loadDashboard() {
    const changesBefore = settingsChanges
    try {
      const [h, j, s, cRes, vRes, fRes, nextRunsData, hSummary, replSources, sett] = await Promise.all([
        api.health(),
        api.listJobs(),
        api.listStorage(),
        api.listContainers().catch(() => ({ items: [], available: false, failed: true })),
        api.listVMs().catch(() => ({ items: [], available: false, failed: true })),
        api.listFolders().catch(() => ({ items: [], available: false, failed: true })),
        api.getNextRuns().catch(() => null),
        api.getHealthSummary().catch(() => null),
        api.listReplicationSources().catch(() => []),
        api.getSettings().catch(() => null),
      ])
      health = h
      jobs = j || []
      storage = s || []
      containers = cRes.items || []
      vms = vRes.items || []
      folders = fRes.items || []
      discoveryAvailable = { containers: cRes.available !== false, vms: vRes.available !== false, folders: fRes.available !== false }
      nextRuns = nextRunsData || {}
      nextRunsError = nextRunsData === null
      healthSummary = hSummary
      replicationSources = replSources || []
      if (sett && changesBefore === settingsChanges) settings = sett

      // Feed the anomaly tile's count from the shared store (also kept live by
      // WS). Only when anomaly detection is enabled — otherwise the tile hides.
      // Awaited with the run history below, so the banner never reads an
      // unloaded anomaly list as "no critical anomalies" (#889).
      const anomalyLoad = getAnomalyEnabled() ? loadAnomalyCount() : null

      const runs = await api.getRecentRuns(NEWEST_RUNS).catch(() => null)
      await anomalyLoad
      const jobNames = new Map(jobs.map((job) => [job.id, job.name]))
      runsError = runs === null
      newestRuns = (runs || []).map((run) => ({ ...run, jobName: jobNames.get(run.job_id) }))
      // A replica never discovers items (api.js), so that isn't a gap there.
      statusIncomplete = runsError || (!isReplicaMode() && isDiscoveryIncomplete({ container: cRes, vm: vRes, folder: fRes }, hSummary))
      // Retention prune counts change whenever a backup runs or a policy edits,
      // both of which reload the dashboard — drop the cache so the $effect below
      // re-fetches instead of showing stale prunable counts until remount.
      retentionSummary = null
      retentionError = false
      dashboardReloads++
      error = ''
      outage = false
    } catch (e) {
      error = e.message || 'Failed to load dashboard'
      outage = isDaemonUnreachable(e)
    } finally {
      loading = false
    }
  }

  // A failed count is unknown, never a green 0 (#681).
  let anomaliesError = $state(false)
  let anomaliesRetrying = $state(false)
  async function loadAnomalyCount() {
    try {
      setOpenList(await listAllOpenAnomalies(api))
      anomaliesError = false
    } catch {
      anomaliesError = true
    }
  }
  async function retryAnomalies() {
    anomaliesRetrying = true
    try { await loadAnomalyCount() } finally { anomaliesRetrying = false }
  }

  async function cancelActiveRun() {
    const run = progress.activeRun
    if (!run) return
    try {
      await api.cancelJob(run.job_id)
      showToast(`Cancelling "${run.job_name}"…`, 'info')
    } catch (e) {
      showToast(e.message, 'error')
    }
  }

  async function runNow(job) {
    runningJob = job.id
    try {
      await api.runJob(job.id)
      showToast(`"${job.name}" started`, 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      runningJob = null
    }
  }

  // The Jobs named in the confirmation, so that exactly those start (#1066).
  /** @type {Array<{ id: number, name: string }>} */
  let jobsToRun = $state([])

  function askRunAll() {
    if (!runningAll) jobsToRun = enabledJobs.map(({ id, name }) => ({ id, name }))
  }

  async function runAll() {
    if (runningAll || jobsToRun.length === 0) return
    runningAll = true
    const total = jobsToRun.length
    try {
      let failed = 0
      for (const j of jobsToRun) {
        await api.runJob(j.id).catch(() => { failed++ })
      }
      const started = total - failed
      if (failed === 0) {
        showToast(`Started ${started} enabled job${started === 1 ? '' : 's'}`, 'success')
      } else if (started === 0) {
        showToast(`Could not start ${failed} job${failed === 1 ? '' : 's'}`, 'error')
      } else {
        showToast(`Started ${started} of ${total} jobs · ${failed} failed`, 'warning')
      }
    } finally {
      runningAll = false
      jobsToRun = []
    }
  }

  const enabledJobs = $derived(jobs.filter(j => j.enabled))
  const PAUSED_RUN_HINT = 'Runs once; the schedule stays off'

  const containerBackupOn = $derived(settings.container_backup_enabled !== 'false')
  const vmBackupOn = $derived(settings.vm_backup_enabled !== 'false')
  const folderBackupOn = $derived(settings.folder_backup_enabled !== 'false')
  const flashBackupOn = $derived(settings.flash_backup_enabled !== 'false')
  const backupRuleOn = $derived(settings.backup_rule_enabled !== 'false')

  // Dismiss (×) on the 3-2-1 panel: hide immediately, persist, and revert on
  // failure. Re-enabled from Settings → Dashboard.
  const dismissBackupRule = () => changeSetting('backup_rule_enabled', 'false', 'Could not hide the panel',
    '3-2-1 Backup Rule hidden – re-enable in Settings → Dashboard')

  // Persist the chosen 3-2-1 goal (optimistic, revert on failure). When unset,
  // the panel auto-detects the goal from the current setup.
  const setBackupRuleGoal = (goal) => changeSetting('backup_rule_goal', goal, 'Could not save backup goal')

  // One classification shared with Disaster Recovery, so both pages count the
  // same items the same way (#708): protected, out of date, pending first
  // backup, or unprotected. Without the health summary every item is unknown.
  const protection = $derived(classifyProtection({
    summary: healthSummary,
    discovered: { containers, vms, folders },
    available: discoveryAvailable,
    enabled: { containers: containerBackupOn, vms: vmBackupOn, folders: folderBackupOn, flash: flashBackupOn },
  }))
  const protectionCounts = $derived(protection.counts)
  const unprotectedCount = $derived(protectionCounts.unprotected)
  const outOfDateCount = $derived(protectionCounts.outOfDate)
  const pendingCount = $derived(protectionCounts.pending)
  const ignoredItems = $derived(protection.ignored)
  const ignoredCount = $derived(protectionCounts.ignored)
  // Ignored Items whose container or VM is gone: Settings lists them, so the
  // pill and the Ignored section name them rather than disagree (#929).
  const ignoredNotFoundCount = $derived(protection.ignoredNotFound.length)
  // Any unprotected item (not yet in a backup, of any type) → show the CTA.
  const hasUnprotectedItems = $derived(unprotectedCount > 0)

  const totalItems = $derived(protectionCounts.total)
  const totalProtected = $derived(protectionCounts.protected)
  const protectionPct = $derived(protectedPercent(protectionCounts))
  // Neutral state when no workloads are tracked (for example when every
  // discovered container/VM is ignored): stay at 0% rather than 100% (#834).
  const noTrackedWorkloads = $derived(protection.known && totalItems === 0)
  // Collapse uses exact membership, not the rounded percentage: 199/200 rounds
  // to 100% but still has an item that must stay visible.
  const fullyProtected = $derived(protection.known && totalItems > 0 && totalProtected === totalItems)
  // Bar goes green only when every item is truly protected and up to date, and
  // stays neutral while protection is unknown or no workloads are tracked.
  const protectionBar = $derived(!protection.known || noTrackedWorkloads ? 'bg-surface-5' : fullyProtected ? 'bg-success' : protectionPct >= 50 ? 'bg-warning' : 'bg-danger')
  const protectionText = $derived(!protection.known || noTrackedWorkloads ? 'text-text-dim' : fullyProtected ? 'text-success' : protectionPct >= 50 ? 'text-warning' : 'text-danger')

  // Collapse the Protection Status panel when everything is covered (issue #211
  // / E7) or when no workloads are tracked (#834). Below 100% the panel is
  // always expanded so unprotected/pending items stay visible; at 100% it
  // collapses by default and the user's manual choice persists in localStorage.
  const PROTECTION_EXPANDED_KEY = 'vault:dash:protectionExpanded'
  let protectionExpandedPref = $state(readProtectionPref())
  function readProtectionPref() {
    try {
      const v = localStorage.getItem(PROTECTION_EXPANDED_KEY)
      return v === null ? null : v === 'true'
    } catch { return null }
  }
  const protectionExpanded = $derived((!fullyProtected && !noTrackedWorkloads) ? true : (protectionExpandedPref ?? false))
  let showProtectedItems = $state(false)
  let showIgnoredItems = $state(false)
  let busyIgnoredKey = $state('')
  const needsProtectionItems = $derived(
    [...protection.groups.container, ...protection.groups.vm, ...protection.groups.folder, ...protection.groups.flash]
      .filter((it) => it.state !== 'protected' && it.state !== 'ignored')
  )

  async function ignoreItem(it) {
    if (isReplicaMode() || busyIgnoredKey) return
    busyIgnoredKey = it.key
    try {
      await api.addIgnoredItem(it.type, it.name)
      await refreshHealthSummary()
      showToast(`Ignored ${it.name}`, 'success')
    } catch (e) {
      showToast(e.message || `Could not ignore ${it.name}`, 'error')
    } finally {
      busyIgnoredKey = ''
    }
  }

  async function unignoreItem(it) {
    if (isReplicaMode() || busyIgnoredKey) return
    busyIgnoredKey = it.key
    try {
      await api.removeIgnoredItem(it.type, it.name)
      await refreshHealthSummary()
      showToast(`Un-ignored ${it.name}`, 'success')
    } catch (e) {
      showToast(e.message || `Could not un-ignore ${it.name}`, 'error')
    } finally {
      busyIgnoredKey = ''
    }
  }
  const protectedGroups = $derived({
    container: protection.groups.container.filter((it) => it.state === 'protected'),
    vm: protection.groups.vm.filter((it) => it.state === 'protected'),
    folder: protection.groups.folder.filter((it) => it.state === 'protected'),
    flash: protection.groups.flash.filter((it) => it.state === 'protected'),
  })
  function toggleProtection() {
    const next = !protectionExpanded
    protectionExpandedPref = next
    try { localStorage.setItem(PROTECTION_EXPANDED_KEY, String(next)) } catch { /* ignore */ }
  }

  const soonestNextRun = $derived.by(() => {
    const times = Object.values(nextRuns).map(t => new Date(t)).filter(d => !isNaN(d.getTime()))
    if (times.length === 0) return null
    return new Date(Math.min(...times.map(d => d.getTime()))).toISOString()
  })

  const soonestJob = $derived.by(() => {
    let best = null, bestT = Infinity
    for (const [jid, t] of Object.entries(nextRuns)) {
      const ms = new Date(t).getTime()
      if (!isNaN(ms) && ms < bestT) { bestT = ms; best = jid }
    }
    if (best == null) return null
    return jobs.find(j => String(j.id) === String(best)) || null
  })

  const avgSpeed = $derived.by(() => {
    const completed = recentRuns.filter(r => (r.status === 'completed' || r.status === 'success') && r.size_bytes && r.duration_seconds);
    if (!completed.length) return null;
    const totalBytes = completed.reduce((s, r) => s + r.size_bytes, 0);
    const totalSecs = completed.reduce((s, r) => s + r.duration_seconds, 0);
    return formatSpeed(totalBytes, totalSecs);
  })

  // Most recent completed/failed backup (not restore) for the Last-backup tile.
  const lastBackup = $derived(newestRuns.find(r => (r.run_type || 'backup') === 'backup' && r.status !== 'running') || null)

  // Success rate of the ten newest finished backups on the server.
  const successStats = $derived.by(() => {
    const runs = newestRuns.filter(r => (r.run_type || 'backup') === 'backup' && r.status !== 'running').slice(0, 10)
    if (!runs.length) return null
    const ok = runs.filter(r => r.status === 'completed' || r.status === 'success').length
    return { pct: Math.round((ok / runs.length) * 100), ok, total: runs.length }
  })

  // recentRuns is only the newest ten runs, so what the server counted across every
  // job must still count: no panel may contradict the health tile.
  const runOutcomes = $derived(mergeRunCounts(countRunOutcomes(recentRuns), healthSummary))
  const recentFailures = $derived(runOutcomes.failures)
  // The 3-2-1 card names failing backups, so failed restores stay out of it.
  const failingBackups = $derived(backupFailures(recentRuns, healthSummary))
  const unhealthyDests = $derived(unhealthyStorage(storage))
  // Without the health summary nothing is known to be protected, so every item
  // would look unprotected. That's unknown, not a count of problems.
  const knownUnprotected = $derived(healthSummary ? unprotectedCount : 0)
  const serverKeyAtRisk = $derived(Boolean(healthSummary?.server_key_at_risk) && !isReplicaMode())
  // Open critical anomalies count wherever health is summed, so the banner and
  // both tiles agree (#889). An unknown count is unavailable, never 0.
  const criticalAnomalies = $derived(getAnomalyEnabled() ? anomalies.openList.filter((a) => a.severity === 'critical').length : 0)
  const anomaliesUnknown = $derived(getAnomalyEnabled() && anomaliesError)
  const otherProblems = $derived(criticalAnomalies + runOutcomes.warnings + runOutcomes.skipped + runOutcomes.cancelled + unhealthyDests.length + (healthSummary?.stale_jobs?.length ?? 0) + (serverKeyAtRisk ? 1 : 0))
  const attentionCount = $derived(recentFailures + knownUnprotected + outOfDateCount + otherProblems)
  // A replica discovers nothing, so its counts come from the summary's job items.
  const statusCounts = $derived({ pending: pendingCount, protectedCount: totalProtected + outOfDateCount, total: totalItems })

  // First run: nothing configured, so the Welcome card is the setup prompt. A
  // replica keeps its banner, which explains where its data comes from.
  const showWelcome = $derived(!loading && !error && storage.length === 0 && jobs.length === 0 && !isReplicaMode())

  const backupStatus = $derived(deriveBackupStatus({
    loading,
    error: !!error,
    replica: isReplicaMode(),
    hasStorage: storage.length > 0,
    hasJobs: jobs.length > 0,
    failures: recentFailures,
    warnings: runOutcomes.warnings,
    skipped: runOutcomes.skipped,
    cancelled: runOutcomes.cancelled,
    unhealthy: unhealthyDests,
    unprotected: unprotectedCount,
    outOfDate: outOfDateCount,
    ...statusCounts,
    summary: healthSummary,
    incomplete: statusIncomplete || anomaliesUnknown,
    criticalAnomalies,
  }))

  // The progress card changes every second, so it is not a live region. Only a
  // start, a change of phase and the finish are announced (#686). A run already
  // under way on arrival is read in place, not announced.
  const progressNote = $derived(progressAnnouncement({
    activeRun: progress.activeRun, running: progress.running, phaseMessage: progress.phaseMessage, failed: progress.overallFailed,
  }))
  let progressAnnouncementText = $state('')
  let lastProgressKey
  let progressSeen = false
  $effect(() => {
    const key = progressNote?.key ?? null
    if (progressSeen && key !== null && key !== lastProgressKey) progressAnnouncementText = progressNote.text
    progressSeen = true
    lastProgressKey = key
  })

  // Storage capacity tiles derive from destinations that reported a probe.
  // capacityUsage() derives used space and guards malformed payloads (#882).
  const storageCaps = $derived(
    storage
      .map(s => ({ id: s.id, name: s.name, usage: capacityUsage(s.capacity) }))
      .filter(s => s.usage.hasQuota)
  )
  const storageCombined = $derived.by(() => {
    const known = storageCaps.filter(s => s.usage.usedBytes != null)
    if (!known.length) return null
    const used = known.reduce((a, s) => a + s.usage.usedBytes, 0)
    const total = known.reduce((a, s) => a + s.usage.totalBytes, 0)
    return { used, total, pct: Math.min(100, Math.max(0, Math.round((used / total) * 100))), count: known.length }
  })

  // ── Lazily-loaded data for optional tiles (default-off, so fetched only when
  // the user adds the tile). Each guards against duplicate in-flight loads and
  // records the Dashboard reload it last answered for, because an empty result is
  // a result: asking again for it freezes the page in a loop (#990). A later
  // reload makes the answer stale, so each tile then asks once more. ──
  let dashboardReloads = $state(0)
  /** @type {{ points: Array<{start: string, total_bytes: number}> } | null} */
  let trendData = $state(null)
  let trendLoading = $state(false)
  // A failed optional load says so with a Retry instead of an empty state (#681).
  let trendError = $state(false)
  let trendReload = -1
  async function loadTrend() {
    if (trendLoading || trendReload === dashboardReloads) return
    trendLoading = true
    trendError = false
    const reload = dashboardReloads
    try { trendData = await api.getHistoryTrend('30d') } catch { trendData = null; trendError = true } finally {
      trendLoading = false
      trendReload = reload
      if (reload !== dashboardReloads) loadTrend()
    }
  }
  function retryTrend() { trendReload = -1; loadTrend() }

  // Backup calendar: every Backup Run of the last five weeks, grouped by local day.
  /** @type {Array<{ start: string, status: string, total_bytes: number }> | null} */
  let calendarRuns = $state(null)
  let calendarLoading = $state(false)
  let calendarError = $state(false)
  let calendarReload = -1
  async function loadCalendar() {
    if (calendarLoading || calendarReload === dashboardReloads) return
    calendarLoading = true
    calendarError = false
    const reload = dashboardReloads
    try { calendarRuns = (await api.getHistoryTrend('5w', 'runs'))?.points ?? [] } catch { calendarRuns = null; calendarError = true } finally {
      calendarLoading = false
      calendarReload = reload
      if (reload !== dashboardReloads) loadCalendar()
    }
  }
  function retryCalendar() { calendarReload = -1; loadCalendar() }

  // Largest backup per Job over a year, so an old full backup is not hidden
  // once smaller incrementals are the newest runs.
  let largestBackups = $state([])
  let largestLoading = $state(false)
  let largestError = $state(false)
  let largestReload = -1
  async function loadLargest() {
    if (largestLoading || largestReload === dashboardReloads) return
    largestLoading = true
    largestError = false
    const reload = dashboardReloads
    try {
      const points = (await api.getHistoryTrend('1y', 'runs'))?.points ?? []
      largestBackups = largestBackupsByJob(points.map((p) => ({ job_id: p.job_id, size_bytes: p.total_bytes })), new Map(jobs.map((j) => [j.id, j.name])))
    } catch { largestBackups = []; largestError = true } finally {
      largestLoading = false
      largestReload = reload
      if (reload !== dashboardReloads) loadLargest()
    }
  }
  function retryLargest() { largestReload = -1; loadLargest() }

  const dedupDestinations = $derived(storage.filter(s => s.dedup_enabled))
  /** @type {{ ratio: number, logical: number, physical: number } | null} */
  let dedupSummary = $state(null)
  let dedupLoading = $state(false)
  let dedupError = $state(false)
  let dedupReload = -1
  async function loadDedup() {
    if (dedupLoading || dedupReload === dashboardReloads) return
    dedupLoading = true
    dedupError = false
    const reload = dashboardReloads
    try {
      const dests = dedupDestinations
      const stats = await Promise.all(dests.map(d => api.dedupStats(d.id).catch(() => null)))
      // Partial figures would understate the savings, so any failure is an error.
      if (stats.some(st => st === null)) { dedupSummary = null; dedupError = true; return }
      let logical = 0, physical = 0
      for (const st of stats) { logical += st.logical_bytes || 0; physical += st.physical_bytes || 0 }
      dedupSummary = physical > 0 ? { ratio: logical / physical, logical, physical } : null
    } catch { dedupError = true } finally {
      dedupLoading = false
      dedupReload = reload
      if (reload !== dashboardReloads) loadDedup()
    }
  }
  function retryDedup() { dedupReload = -1; loadDedup() }

  const probedDestinations = $derived(storage.filter(s => s.capacity && s.capacity.total_bytes > 0))
  /** @type {{ name: string, days: number, perDay: number } | null} */
  let forecastSummary = $state(null)
  let forecastLoading = $state(false)
  let forecastError = $state(false)
  // Why there is no forecast (#1027).
  let forecastNote = $state('')
  let forecastReload = -1
  async function loadForecast() {
    if (forecastLoading || forecastReload === dashboardReloads) return
    forecastLoading = true
    forecastError = false
    const reload = dashboardReloads
    try {
      const dests = probedDestinations
      const trajectories = await Promise.all(dests.map(d => api.getCapacityTrajectory(d.id).then(t => ({ d, t })).catch(() => null)))
      // A destination we couldn't read might be the one filling up first.
      if (trajectories.some(entry => entry === null)) { forecastSummary = null; forecastError = true; return }
      let soonest = null
      let measured = false
      for (const entry of trajectories) {
        if (!entry) continue
        const samples = (entry.t?.samples || []).filter(sm => sm.free_bytes != null)
        if (samples.length < 2) continue
        const first = samples[0], last = samples[samples.length - 1]
        const days = (new Date(last.sampled_at).getTime() - new Date(first.sampled_at).getTime()) / 86400000
        if (days <= 0) continue
        measured = true
        const perDay = (first.free_bytes - last.free_bytes) / days // bytes consumed/day
        if (perDay <= 0) continue // not filling
        const daysToFull = last.free_bytes / perDay
        if (!soonest || daysToFull < soonest.days) soonest = { name: entry.d.name, days: Math.round(daysToFull), perDay }
      }
      forecastSummary = soonest
      forecastNote = !dests.length ? 'No Destination has reported its free space yet'
        : !measured ? 'Not enough capacity checks yet'
        : 'No Destination is filling up'
    } catch { forecastError = true } finally {
      forecastLoading = false
      forecastReload = reload
      if (reload !== dashboardReloads) loadForecast()
    }
  }
  function retryForecast() { forecastReload = -1; loadForecast() }

  // Jobs with any Long-Term Retention policy set — these get pruned on their next
  // run, so they drive the Retention tile. keep_* come with the jobs list.
  const jobsWithRetention = $derived(jobs.filter(j =>
    (j.keep_latest || 0) + (j.keep_daily || 0) + (j.keep_weekly || 0) + (j.keep_monthly || 0) + (j.keep_yearly || 0) > 0
  ))

  // Earliest next run among policied jobs only — the actual next prune. (The
  // global soonestNextRun could be a job with no retention policy.)
  const soonestRetentionNextRun = $derived.by(() => {
    let best = Infinity
    for (const job of jobsWithRetention) {
      const t = nextRuns[job.id]
      if (!t) continue
      const ms = new Date(t).getTime()
      if (!isNaN(ms) && ms < best) best = ms
    }
    return best === Infinity ? null : new Date(best).toISOString()
  })

  /** @type {{ prunable: number, total: number } | null} */
  let retentionSummary = $state(null)
  let retentionLoading = $state(false)
  let retentionError = $state(false)
  let retentionReload = -1
  async function loadRetention() {
    if (retentionLoading || retentionReload === dashboardReloads) return
    retentionLoading = true
    retentionError = false
    const reload = dashboardReloads
    try {
      // Ask each policied job what its own policy would prune right now. The
      // server returns restore-point IDs (no byte sizes), so we surface counts —
      // there's no reclaimable-bytes source to honestly show.
      const results = await Promise.all(jobsWithRetention.map(j =>
        api.getRetentionPreview(j.id, {
          keep_latest: j.keep_latest, keep_daily: j.keep_daily, keep_weekly: j.keep_weekly,
          keep_monthly: j.keep_monthly, keep_yearly: j.keep_yearly,
        }).catch(() => null)))
      if (reload !== dashboardReloads) return
      if (results.some(r => r === null)) { retentionError = true; return }
      let prunable = 0, total = 0
      for (const r of results) { prunable += r.would_delete?.length || 0; total += r.total_restore_points || 0 }
      retentionSummary = { prunable, total }
    } catch { retentionError = true } finally {
      retentionLoading = false
      retentionReload = reload
      if (reload !== dashboardReloads) loadRetention()
    }
  }
  function retryRetention() { retentionReload = -1; loadRetention() }

  // Offsite replication rollup for the Replication-status tile. replicationSources
  // is already loaded; no separate fetch. No lag field exists server-side, so we
  // surface sync state + last-synced only.
  const replicationSummary = $derived.by(() => {
    const srcs = replicationSources || []
    if (!srcs.length) return null
    // Health is judged over enabled sources only — a disabled target is off by
    // choice and must not block an "all synced" state. Mirror the Replication
    // page's status buckets (success / error|failed / partial).
    const enabled = srcs.filter(s => s.enabled)
    const synced = enabled.filter(s => s.last_sync_status === 'success').length
    const failed = enabled.filter(s => s.last_sync_status === 'error' || s.last_sync_status === 'failed').length
    const partial = enabled.filter(s => s.last_sync_status === 'partial').length
    // Scope "last synced" to enabled sources too, so a disabled source's stale
    // timestamp can't outrank the newest active replication.
    const times = enabled.map(s => s.last_sync_at).filter(Boolean).map(t => new Date(t).getTime()).filter(n => !isNaN(n))
    const lastSync = times.length ? new Date(Math.max(...times)).toISOString() : null
    return { total: srcs.length, enabled: enabled.length, synced, failed, partial, lastSync }
  })

  // Trigger the lazy loaders whenever a tile that needs their data is present.
  // The loaders run untracked: they read and write their own loading state, and
  // tracking it would make this effect re-run itself forever (#990). They wait
  // for the first Dashboard load, which supplies the Jobs and Destinations.
  $effect(() => {
    if (dashboardReloads === 0) return
    const has = (id) => layout.order.includes(id)
    const wantsTrend = has('sizeTrend')
    const wantsCalendar = has('calendar')
    const wantsLargest = has('largest')
    const wantsDedup = has('savings')
    const wantsForecast = has('forecast')
    const wantsRetention = has('retention') && jobsWithRetention.length > 0
    untrack(() => {
      if (wantsTrend) loadTrend()
      if (wantsCalendar) loadCalendar()
      if (wantsLargest) loadLargest()
      if (wantsDedup) loadDedup()
      if (wantsForecast) loadForecast()
      if (wantsRetention) loadRetention()
    })
  })

  const trendChange = $derived(sizeTrendChange(trendData?.points))

  // SVG polyline points for the size-trend sparkline (normalized to 300×64).
  const trendPolyline = $derived.by(() => {
    const pts = (trendData?.points || []).map(p => p.total_bytes)
    if (pts.length < 2) return ''
    const max = Math.max(...pts, 1)
    return pts.map((v, i) => `${(i / (pts.length - 1) * 300).toFixed(1)},${(64 - (v / max) * 58).toFixed(1)}`).join(' ')
  })

  // Contribution-graph heatmap: the last 5 weeks aligned Sun→Sat so each grid
  // column is a whole week. Cells are coloured by that day's backup size.
  const calendarGrid = $derived(calendarRuns?.length ? calendarDays(calendarRuns) : null)

  function calDayLabel(d) {
    return d.date.toLocaleDateString(undefined, { month: 'short', day: 'numeric' })
  }
  function calDayText(d) {
    if (d.future) return 'Upcoming'
    if (!d.runs) return 'No backup'
    return `${d.bytes ? `${formatBytes(d.bytes)} backed up` : 'Backed up, nothing new to store'}${d.partial ? ' (partial)' : ''}`
  }

  function calCellStyle(d) {
    if (d.future) return 'background: var(--color-surface-3); opacity: 0.35;'
    if (!d.runs) return 'background: var(--color-surface-4);'
    const pct = Math.round(35 + d.intensity * 65)
    return `background: color-mix(in srgb, var(--color-${d.partial ? 'warning' : 'success'}) ${pct}%, transparent);`
  }

  // Summary stats shown beside the heatmap so the wide tile isn't mostly empty.
  const calendarStats = $derived(calendarGrid ? calendarTotals(calendarGrid) : null)

  const healthScore = $derived(healthSummary?.health_score ?? 0)
  const healthCounts = $derived({ failures: recentFailures, unprotected: knownUnprotected, outOfDate: outOfDateCount, pending: statusCounts.pending, warnings: runOutcomes.warnings, skipped: runOutcomes.skipped, cancelled: runOutcomes.cancelled, unhealthy: unhealthyDests.length, criticalAnomalies, incomplete: statusIncomplete || anomaliesUnknown })
  const HEALTH_COLORS = { success: 'var(--color-success)', warning: 'var(--color-warning)', danger: 'var(--color-danger)', unknown: 'var(--color-surface-4)' }
  const HEALTH_TEXT_CLASSES = { success: 'text-text', warning: 'text-warning', danger: 'text-danger', unknown: 'text-text-dim' }
  const currentHealthTone = $derived(healthTone(healthSummary, healthCounts))
  const healthColor = $derived(HEALTH_COLORS[currentHealthTone])
  const healthScoreClass = $derived(HEALTH_TEXT_CLASSES[currentHealthTone] || 'text-text')
  const healthSummaryText = $derived(healthText(healthSummary, healthCounts))

  // Last 10 runs (oldest -> newest) for inline KPI uptime bars and size sparkline.
  const kpiRecentRuns = $derived.by(() => {
    const list = (recentRuns || []).slice(0, 10).reverse()
    const maxBytes = Math.max(...list.map(r => r.size_bytes || 0), 1)
    return list.map(r => {
      const ok = r.status === 'completed' || r.status === 'success'
      const partial = r.status === 'partial'
      const failed = r.status === 'failed' || r.status === 'error'
      const pct = r.size_bytes > 0 ? Math.max(22, Math.round((r.size_bytes / maxBytes) * 100)) : 20
      return {
        id: r.id,
        jobName: r.jobName || `Job #${r.job_id}`,
        status: r.status,
        pct,
        colorCls: ok ? 'bg-success' : partial ? 'bg-warning' : failed ? 'bg-danger' : 'bg-info',
        title: `${r.jobName || 'Run'}: ${runStatusLabel(r.status)}${r.size_bytes ? ` · ${formatBytes(r.size_bytes)}` : ''}`,
      }
    })
  })


  // ── Tile catalog + layout ────────────────────────────────────────────────
  // span = 12-col width. `bare` tiles render their own card (they reuse a
  // self-carding component/panel); the rest get the shared card shell.
  const CATALOG = {
    health:       { name: 'Job health',         span: 3, maxSpan: 6, icon: 'M4.318 6.318a4.5 4.5 0 000 6.364L12 20.364l7.682-7.682a4.5 4.5 0 00-6.364-6.364L12 7.636l-1.318-1.318a4.5 4.5 0 00-6.364 0z' },
    protected:    { name: 'Protected items',    span: 3, maxSpan: 6, icon: ICONS.shield },
    nextrun:      { name: 'Next run',           span: 3, maxSpan: 6, icon: ICONS.clock },
    lastbackup:   { name: 'Last backup',        span: 3, maxSpan: 6, icon: 'M9 12l2 2 4-4m6 2a9 9 0 11-18 0 9 9 0 0118 0z' },
    threetwoone:  { name: '3-2-1 rule',         span: 12, bare: true, icon: 'M9 17V9m3 8v-5m3 5v-3m2 8H7a2 2 0 01-2-2V5a2 2 0 012-2h5.586a1 1 0 01.707.293l5.414 5.414a1 1 0 01.293.707V19a2 2 0 01-2 2z' },
    progress:     { name: 'Backup in progress', span: 6, bare: true, icon: ICONS.refresh },
    activity:     { name: 'Recent activity',    span: 6, bare: true, icon: 'M4 6h16M4 10h16M4 14h16M4 18h16' },
    jobs:         { name: 'Backup jobs',        span: 6, bare: true, icon: 'M9 5H7a2 2 0 00-2 2v12a2 2 0 002 2h10a2 2 0 002-2V7a2 2 0 00-2-2h-2M9 5a2 2 0 002 2h2a2 2 0 002-2M9 5a2 2 0 012-2h2a2 2 0 012 2' },
    protection:   { name: 'Protection status',  span: 12, bare: true, icon: ICONS.shield },
    storageCombined:  { name: 'Storage — combined',  span: 4, maxSpan: 6, icon: PAGE_ICONS['/storage'] },
    storagePerTarget: { name: 'Storage — per target', span: 6, icon: PAGE_ICONS['/storage'] },
    recovery:     { name: 'Recovery readiness', span: 4, maxSpan: 6, icon: ICONS.shield },
    attention:    { name: 'Needs attention',    span: 4, maxSpan: 6, icon: ICONS.warning },
    successrate:  { name: 'Success rate',       span: 4, maxSpan: 6, icon: 'M9 19v-6a2 2 0 00-2-2H5a2 2 0 00-2 2v6a2 2 0 002 2h2a2 2 0 002-2zm0 0V9a2 2 0 012-2h2a2 2 0 012 2v10m-6 0a2 2 0 002 2h2a2 2 0 002-2m0 0V5a2 2 0 012-2h2a2 2 0 012 2v14a2 2 0 01-2 2h-2a2 2 0 01-2-2z' },
    anomalies:    { name: 'Anomalies',          span: 4, maxSpan: 6, icon: ICONS.warning },
    quickactions: { name: 'Quick actions',      span: 4, maxSpan: 6, icon: ICONS.bolt },
    sizeTrend:    { name: 'Backup size trend',  span: 6, icon: 'M13 7h8m0 0v8m0-8l-8 8-4-4-6 6' },
    calendar:     { name: 'Backup calendar',    span: 4, icon: 'M8 7V3m8 4V3m-9 8h10M5 21h14a2 2 0 002-2V7a2 2 0 00-2-2H5a2 2 0 00-2 2v12a2 2 0 002 2z' },
    savings:      { name: 'Dedup & compression', span: 4, maxSpan: 6, icon: 'M19 14l-7 7m0 0l-7-7m7 7V3' },
    forecast:     { name: 'Storage forecast',   span: 4, maxSpan: 6, icon: ICONS.clock },
    largest:      { name: 'Largest backups',    span: 6, icon: 'M3 4h18M3 4v16M7 20V10m5 10V6m5 14v-8' },
    retention:    { name: 'Retention & cleanup', span: 4, maxSpan: 6, icon: ICONS.trash },
    replicationStatus: { name: 'Replication status', span: 4, maxSpan: 6, icon: ICONS.refresh },
  }

  const layout = createDashboardLayout(Object.keys(CATALOG))

  // A tile is hidden in normal view (but still listed in edit mode) when it
  // can't be computed from current data — so we never render a broken tile.
  function tileAvailable(id) {
    if (id === 'threetwoone') return jobs.length > 0 && backupRuleOn
    // Only while a run is active, including its short completion grace. Customize
    // bypasses this, so the tile keeps its saved place and can still be arranged.
    if (id === 'progress') return Boolean(progress.activeRun)
    if (id === 'storageCombined' || id === 'storagePerTarget') return storageCaps.length > 0
    if (id === 'anomalies') return getAnomalyEnabled()
    if (id === 'protection') return totalItems > 0 || ignoredCount > 0
    if (id === 'savings') return storage.some(s => s.dedup_enabled)
    if (id === 'largest') return largestBackups.length > 0 || largestError
    if (id === 'retention') return jobsWithRetention.length > 0
    if (id === 'replicationStatus') return replicationSources.length > 0
    // sizeTrend / calendar / forecast render their own loading/empty state, so
    // they stay visible while data loads or if the series is thin.
    return true
  }

  // During setup (no storage or no first job) only the at-a-glance KPI tiles are
  // meaningful; the heavier panels (jobs, protection, activity, analytics) would
  // all render empty, so we hold them back until the first job exists. The
  // Getting Started card above the grid carries the setup flow.
  const setupComplete = $derived(storage.length > 0 && jobs.length > 0)
  const SETUP_TILES = ['health', 'protected', 'nextrun', 'lastbackup']

  const tiles = $derived(layout.order.map((id, idx) => ({ id, idx, ...CATALOG[id], span: Math.min(layout.spans[id] ?? CATALOG[id].span, CATALOG[id].maxSpan ?? 12) })))
  const visibleTiles = $derived(
    layout.editMode
      ? tiles
      : tiles.filter(t => tileAvailable(t.id) && (setupComplete || SETUP_TILES.includes(t.id)))
  )
  const catalogList = $derived(
    Object.keys(CATALOG).map(id => ({ id, ...CATALOG[id], shown: layout.order.includes(id) }))
  )

  // Pointer-based drag reorder — works with a mouse AND a finger (HTML5 drag
  // doesn't fire on touch). The ↑/↓ buttons remain as the keyboard path.
  let dragIdx = $state(-1)   // order index being dragged
  let overIdx = $state(-1)   // order index currently under the pointer
  let dragActive = $state(false)
  let dragStart = null

  function tilePointerDown(e, idx, fromHandle = false) {
    if (!layout.editMode) return
    if (e.pointerType === 'mouse' && e.button !== 0) return
    // On touch, only the grab handle starts a drag — so touching the tile body
    // still scrolls the page. A mouse can drag from anywhere on the tile.
    if (e.pointerType !== 'mouse' && !fromHandle) return
    dragIdx = idx
    overIdx = idx
    dragActive = false
    dragStart = { x: e.clientX, y: e.clientY }
    window.addEventListener('pointermove', tilePointerMove, { passive: false })
    window.addEventListener('pointerup', tilePointerUp)
    window.addEventListener('pointercancel', tilePointerUp)
  }
  function tilePointerMove(e) {
    if (dragIdx < 0) return
    if (!dragActive) {
      if (Math.hypot(e.clientX - dragStart.x, e.clientY - dragStart.y) < 6) return
      dragActive = true // passed the movement threshold → it's a drag, not a tap
    }
    e.preventDefault() // stop the page scrolling under a touch drag
    const el = document.elementFromPoint(e.clientX, e.clientY)
    const tile = el && el.closest ? el.closest('.dash-tile') : null
    if (tile && tile.dataset.idx != null) overIdx = Number(tile.dataset.idx)
  }
  function tilePointerUp() {
    if (dragActive && dragIdx >= 0 && overIdx >= 0 && dragIdx !== overIdx) {
      layout.move(dragIdx, overIdx)
    }
    dragIdx = -1
    overIdx = -1
    dragActive = false
    dragStart = null
    window.removeEventListener('pointermove', tilePointerMove)
    window.removeEventListener('pointerup', tilePointerUp)
    window.removeEventListener('pointercancel', tilePointerUp)
  }

  // ── Vertical compaction ──────────────────────────────────────────────────
  // Pack tiles into the 12-col grid in reading order (packTiles, #920): aligned
  // column offsets, leftmost on ties, and a short tile stretches down to the
  // next tile below it so no strip beside a taller neighbour stays empty. Each
  // tile's natural content height is measured with the grid in its measuring
  // state (every tile content-height), so a stretched tile never feeds its own
  // stretch back into the next measurement. Fine 4px row tracks with row-gap:0
  // and the spacing-3 gap as each tile's bottom padding give uniform spacing.
  const GRID_COLS = 12
  const CELL_PX = 4
  let tileEls = {}         // id -> wrapper element
  let tilePos = $state({}) // id -> { col, row, span }
  let compactRaf = 0
  let compactObs = null

  // Any DOM change inside a tile re-packs (#947), except the attributes of the
  // grid and the tiles themselves: compact() writes those (the measuring
  // class, the position vars), so reacting to them would loop.
  function watchTileContent(grid) {
    const obs = new MutationObserver((records) => {
      if (records.some((r) => r.type !== 'attributes' || (r.target !== grid && r.target.parentElement !== grid))) scheduleCompact()
    })
    obs.observe(grid, { subtree: true, childList: true, characterData: true, attributes: true })
    return { destroy: () => obs.disconnect() }
  }

  // The tile, for width and viewport changes, and its body, which outgrows the
  // tile's fixed box when content loads.
  function observeTile(el) {
    compactObs?.observe(el)
    const body = el.querySelector('.dash-tile-body')
    if (body) compactObs?.observe(body)
  }

  function registerTile(el, id) {
    tileEls[id] = el
    observeTile(el)
    scheduleCompact()
    return {
      destroy() {
        compactObs?.unobserve(el)
        const body = el.querySelector('.dash-tile-body')
        if (body) compactObs?.unobserve(body)
        if (tileEls[id] === el) delete tileEls[id]
        scheduleCompact()
      },
    }
  }

  function scheduleCompact() {
    if (compactRaf || typeof window === 'undefined') return
    compactRaf = window.requestAnimationFrame(() => { compactRaf = 0; compact() })
  }

  function compact() {
    if (typeof window === 'undefined') return
    // Below 720px the grid stacks (CSS handles it); explicit positions are off.
    if (window.innerWidth <= 720) { if (Object.keys(tilePos).length) tilePos = {}; return }
    const grid = Object.values(tileEls)[0]?.parentElement
    grid?.classList.add('is-measuring')
    const measured = []
    for (const t of visibleTiles) {
      const el = tileEls[t.id]
      if (el) measured.push({ id: t.id, w: t.span, h: Math.ceil(el.getBoundingClientRect().height / CELL_PX) })
    }
    grid?.classList.remove('is-measuring')
    const next = packTiles(measured, GRID_COLS)
    // Unchanged placement: keep the old object so nothing re-renders.
    if (JSON.stringify(next) !== JSON.stringify(tilePos)) tilePos = next
  }

  // Re-pack when the set of tiles or their widths change; the ResizeObserver
  // (wired in onMount) covers content-height changes within stable tiles.
  $effect(() => { void visibleTiles; scheduleCompact() })
</script>

<Toast message={toast.message} type={toast.type} key={toast.key} />

<ConfirmDialog
  show={jobsToRun.length > 0}
  title="Run all backups now?"
  message="Every enabled Job is started, one after another. The backups can stop containers and shut down VMs, as set in each Job."
  source={[{ label: jobsToRun.length === 1 ? '1 enabled Job' : `${jobsToRun.length} enabled Jobs`, value: jobsToRun.map(j => j.name).join(', ') }]}
  confirmLabel="Run all"
  variant="vault"
  busy={runningAll}
  busyLabel="Starting…"
  onconfirm={runAll}
  oncancel={() => { jobsToRun = [] }}
/>

{#snippet pendingBadge()}
  <span class="ml-auto inline-flex items-center gap-1 text-2xs text-info shrink-0 whitespace-nowrap" title="In a backup job but not captured in a restore point yet — it will be backed up on the next scheduled run">
    <svg aria-hidden="true" class="w-3 h-3" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.clock}/></svg>
    pending first backup
  </span>
{/snippet}

<!-- ═══ Tile bodies ═══ -->

<!-- Shared compact metric header: semantic tinted icon chip + uppercase label. -->
{#snippet mHead(icon, label, tone = 'neutral')}
  {@const chipCls = tone === 'emerald' ? 'bg-hue-emerald-bg/15 text-hue-emerald'
    : tone === 'blue' ? 'bg-hue-blue-bg/15 text-hue-blue'
    : tone === 'amber' ? 'bg-hue-amber-bg/15 text-hue-amber'
    : tone === 'rose' ? 'bg-hue-rose-bg/15 text-hue-rose'
    : tone === 'purple' ? 'bg-hue-purple-bg/15 text-hue-purple'
    : tone === 'cyan' ? 'bg-hue-cyan-bg/15 text-hue-cyan'
    : 'bg-surface-3 text-text-muted'}
  <div class="flex items-center gap-2 mb-2.5">
    <span class="w-6 h-6 rounded-lg {chipCls} flex items-center justify-center shrink-0">
      <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="1.8"><path stroke-linecap="round" stroke-linejoin="round" d={icon}/></svg>
    </span>
    <span class="text-2xs font-semibold uppercase tracking-wider text-text-muted truncate">{label}</span>
  </div>
{/snippet}

{#snippet metricCardEmpty(icon, label)}
  <div class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col">
    {@render mHead(icon, label)}
    <p class="text-xs text-text-dim mt-auto">Not available yet</p>
  </div>
{/snippet}

{#snippet tHealth()}
  {@const headTone = currentHealthTone === 'success' ? 'emerald' : currentHealthTone === 'danger' ? 'rose' : currentHealthTone === 'warning' ? 'amber' : 'neutral'}
  <a href="#/history" class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col cursor-pointer hover:border-vault/40 card-lift retro-stat-tile" title="Scored from items in backup jobs and recent runs. View backup history">
    {@render mHead(CATALOG.health.icon, 'Job health', headTone)}
    <div class="mt-auto min-w-0 break-words">
      {#if healthSummary && healthScore < 80}
        <div class="flex items-baseline gap-2">
          <span class="text-xl font-bold {healthScoreClass} tabular-nums leading-none">{healthScore}</span>
          <p class="text-xs font-medium text-text">{healthSummaryText}</p>
        </div>
      {:else}
        <div class="flex items-start gap-2">
          <span aria-hidden="true" class="w-2 h-2 rounded-full mt-1 shrink-0" style="background-color: {healthColor}"></span>
          <p class="text-sm font-semibold {currentHealthTone === 'success' ? 'text-success' : currentHealthTone === 'danger' ? 'text-danger' : 'text-text'} leading-snug">{healthSummaryText}</p>
        </div>
      {/if}
      <p class="text-2xs text-text-dim mt-1 tabular-nums">
        {#if hasUnprotectedItems && healthSummary && healthScore >= 80}
          Configured jobs only{#if avgSpeed} · avg {avgSpeed}{/if}
        {:else if avgSpeed}
          avg {avgSpeed}
        {:else if currentHealthTone === 'success'}
          Recent runs passing
        {/if}
      </p>
      {#if kpiRecentRuns.length > 0}
        <div class="mt-2.5" aria-hidden="true">
          <div class="flex items-center justify-between text-2xs text-text-dim mb-1">
            <span>Last {kpiRecentRuns.length} runs</span>
          </div>
          <div class="flex items-end gap-1 h-2.5">
            {#each kpiRecentRuns as r (r.id)}
              <span class="flex-1 h-full rounded-full {r.colorCls} opacity-85 hover:opacity-100 transition-opacity" title={r.title}></span>
            {/each}
          </div>
        </div>
      {/if}
    </div>
  </a>
{/snippet}

{#snippet tProtected()}
  {@const ringTone = !protection.known || noTrackedWorkloads ? 'neutral' : fullyProtected ? 'emerald' : protectionPct >= 50 ? 'amber' : 'rose'}
  {@const ringStroke = !protection.known || noTrackedWorkloads ? 'var(--color-surface-4)' : fullyProtected ? 'var(--color-success)' : protectionPct >= 50 ? 'var(--color-warning)' : 'var(--color-danger)'}
  {@const litBlocks = protection.known ? Math.round((protectionPct / 100) * RETRO_RING_BLOCKS.length) : 0}
  <div class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col retro-stat-tile">
    {@render mHead(CATALOG.protected.icon, 'Protected', ringTone)}
    <div class="flex items-center justify-between gap-3 mt-auto">
      <div class="min-w-0">
        <p class="text-metric leading-none font-bold text-text tabular-nums">{protection.known ? formatInt(totalProtected) : '–'}<span class="text-base text-text-dim font-semibold">/{formatInt(totalItems)}</span></p>
        {#if !protection.known}
          <p class="text-2xs text-text-dim mt-1.5 font-medium">Protection status unavailable</p>
        {:else if noTrackedWorkloads}
          <p class="text-2xs text-text-dim mt-1.5 font-medium">No tracked workloads</p>
        {:else if fullyProtected}
          <p class="text-2xs text-success mt-1.5 font-medium">All items protected</p>
        {:else}
          <!-- Protected means a recent enough Restore Point (#708). Each other state
               is named, so a short count never reads as "all covered". -->
          <p class="text-2xs mt-1.5 font-medium flex flex-wrap gap-x-2 tabular-nums">
            {#if hasUnprotectedItems}<a href="#/jobs" class="text-vault-text hover:underline">{formatInt(unprotectedCount)} unprotected →</a>{/if}
            {#if outOfDateCount > 0}<a href="#/recovery" class="text-warning hover:underline">{formatInt(outOfDateCount)} out of date →</a>{/if}
            {#if pendingCount > 0}<span class="text-text-dim">{formatInt(pendingCount)} pending first backup</span>{/if}
          </p>
        {/if}
      </div>
      <div class="relative {getStyle() === 'retro' ? 'w-14 h-14' : 'w-12 h-12'} shrink-0" aria-hidden="true">
        {#if getStyle() === 'retro'}
          <svg aria-hidden="true" viewBox="0 0 28 28" shape-rendering="crispEdges" class="w-full h-full">
            {#each RETRO_RING_BLOCKS as [bx, by], idx (idx)}
              <rect x={bx} y={by} width="3" height="3" fill={idx < litBlocks ? ringStroke : 'var(--color-surface-4)'} />
            {/each}
          </svg>
        {:else}
          <svg aria-hidden="true" viewBox="0 0 36 36" class="w-full h-full -rotate-90">
            <circle cx="18" cy="18" r="15" fill="none" stroke="var(--color-surface-4)" stroke-width="3.5" />
            <circle cx="18" cy="18" r="15" fill="none" stroke={ringStroke} stroke-width="3.5" stroke-linecap="round"
              stroke-dasharray={2 * Math.PI * 15}
              stroke-dashoffset={2 * Math.PI * 15 * (1 - (protection.known ? protectionPct : 0) / 100)}
              class="transition-[stroke-dashoffset] duration-700 ease-[cubic-bezier(0.22,1,0.36,1)]" />
          </svg>
        {/if}
        <div class="absolute inset-0 flex items-center justify-center text-2xs font-bold text-text tabular-nums">{protection.known ? `${protectionPct}%` : '–'}</div>
      </div>
    </div>
  </div>
{/snippet}

{#snippet tileError(icon, label, title, onretry)}
  <div class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col">
    {@render mHead(icon, label)}
    <div class="mt-auto"><LoadError compact {title} {onretry} /></div>
  </div>
{/snippet}

{#snippet tNextRun()}
  {#if nextRunsError}{@render tileError(CATALOG.nextrun.icon, 'Next run', "Couldn't load the schedule", runDashboardReload)}{:else}
  <a href="#/jobs" class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col cursor-pointer hover:border-vault/40 card-lift retro-stat-tile">
    {@render mHead(CATALOG.nextrun.icon, 'Next run', 'blue')}
    {#if soonestNextRun}
      <p class="text-xl font-bold text-text tabular-nums leading-none">{relTimeUntil(soonestNextRun)}</p>
      {#if soonestJob}<p class="text-2xs text-text-dim mt-1 truncate">{soonestJob.name}</p>{/if}
    {:else}
      <p class="text-xl font-bold text-text-dim leading-none">No schedule</p>
    {/if}
    <p class="text-2xs text-text-muted font-medium mt-auto pt-1.5 tabular-nums">{jobs.length} job{jobs.length === 1 ? '' : 's'} · {enabledJobs.length} enabled</p>
  </a>
  {/if}
{/snippet}

{#snippet tLastBackup()}
  {#if runsError}{@render tileError(CATALOG.lastbackup.icon, 'Last backup', "Couldn't load recent runs", runDashboardReload)}{:else}
  {@const lastTone = !lastBackup ? 'neutral' : (lastBackup.status === 'completed' || lastBackup.status === 'success') ? 'emerald' : lastBackup.status === 'running' ? 'blue' : lastBackup.status === 'partial' ? 'amber' : (lastBackup.status === 'skipped' || lastBackup.status === 'cancelled') ? 'neutral' : 'rose'}
  <a href="#/history" class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col cursor-pointer hover:border-vault/40 card-lift retro-stat-tile">
    {@render mHead(CATALOG.lastbackup.icon, 'Last backup', lastTone)}
    {#if lastBackup}
      {@const ok = lastBackup.status === 'completed' || lastBackup.status === 'success'}
      {@const running = lastBackup.status === 'running'}
      {@const partial = lastBackup.status === 'partial'}
      <!-- A skipped or cancelled run didn't fail: it's neutral, and its label
           comes from the shared helper like every other page's (#694). -->
      {@const neutral = lastBackup.status === 'skipped' || lastBackup.status === 'cancelled'}
      <p class="text-base font-bold flex items-center gap-1.5 {ok ? 'text-success' : running ? 'text-info' : partial ? 'text-warning' : neutral ? 'text-text-muted' : 'text-danger'}">
        <span class="relative flex h-2 w-2 shrink-0">
          {#if running}<span class="animate-ping absolute inline-flex h-full w-full rounded-full bg-info opacity-75"></span>{/if}
          <span class="relative inline-flex rounded-full h-2 w-2 {ok ? 'bg-success' : running ? 'bg-info' : partial ? 'bg-warning' : neutral ? 'bg-surface-5' : 'bg-danger'}"></span>
        </span>
        {runStatusLabel(lastBackup.status)}
      </p>
      <p class="text-2xs text-text-muted mt-1 truncate">{lastBackup.jobName} · {relTime(lastBackup.started_at)}</p>
      {#if lastBackup.size_bytes || lastBackup.duration_seconds}
        <p class="text-2xs text-text-muted mt-auto pt-1.5 tabular-nums">{formatBytes(lastBackup.size_bytes || 0)}{lastBackup.duration_seconds ? ` · ${fmtDur(lastBackup.duration_seconds)}` : ''}</p>
      {/if}
    {:else}
      <p class="text-base font-bold text-text-dim">{newestRuns.length ? 'No recent backup' : 'No runs yet'}</p>
    {/if}
  </a>
  {/if}
{/snippet}

{#snippet tThreeTwoOne()}
  {#if jobs.length > 0 && backupRuleOn}
    <ComplianceBadge {storage} {jobs} {replicationSources} ondismiss={isReplicaMode() ? undefined : dismissBackupRule} goalSetting={settings.backup_rule_goal || ''} onGoalChange={isReplicaMode() ? undefined : setBackupRuleGoal} protectedCount={healthSummary?.protected_items ?? null} failingRuns={failingBackups} unhealthyDestinations={unhealthyDests.length} />
  {:else}
    <div class="bg-surface-2 border border-border rounded-xl p-4 text-sm text-text-dim">
      {#if jobs.length === 0}
        3-2-1 rule unavailable — add a job to compute it.
      {:else}
        3-2-1 check is turned off. <a href="#/settings/general" class="text-vault-text hover:underline font-medium">Turn it on in Settings › Dashboard</a>
      {/if}
    </div>
  {/if}
{/snippet}

{#snippet tProgress()}
  {#if progress.activeRun}
    {@const progressItems = Object.entries(progress.itemProgress)}
    {@const activeItemPct = progressItems.reduce((maxPct, [, info]) => info.status === 'running' ? Math.max(maxPct, info.percent || 0) : maxPct, 0)}
    {@const overallPct = progress.overallTotal > 0 ? Math.min(100, Math.round((((progress.overallDone + progress.overallFailed) + (activeItemPct / 100)) / progress.overallTotal) * 100)) : activeItemPct}
    {@const elapsedStr = progress.elapsedSec >= 3600 ? `${Math.floor(progress.elapsedSec / 3600)}h ${Math.floor((progress.elapsedSec % 3600) / 60)}m` : progress.elapsedSec >= 60 ? `${Math.floor(progress.elapsedSec / 60)}m ${progress.elapsedSec % 60}s` : `${progress.elapsedSec}s`}
    {@const activeRunLabel = progress.activeRun.run_type === 'restore' ? 'Restore in progress' : 'Backup in progress'}
    {@const liveDests = Object.values(progress.destinationProgress || {})}
    <!-- Not a live region: the timer and counts change every second (#686). The
         page's progress announcer speaks for start, phase and finish. -->
    <div class="bg-surface-2 border border-vault/30 rounded-xl p-3.5">
      <div class="flex items-center gap-2 mb-2.5">
        <div class="w-2.5 h-2.5 rounded-full bg-vault animate-pulse shrink-0"></div>
        <span class="text-2xs font-semibold uppercase tracking-wider text-text-muted">{activeRunLabel}</span>
        <span class="ml-auto text-2xs px-2 py-0.5 rounded-full bg-vault/15 text-vault-text font-medium truncate max-w-[45%]">{progress.activeRun.job_name}</span>
        {#if progress.activeRun.run_type !== 'restore'}
          <button onclick={cancelActiveRun} disabled={progress.cancelling}
            class="text-2xs px-2 py-0.5 rounded-full border border-danger/40 text-danger hover:bg-danger/10 transition-colors disabled:opacity-50 shrink-0"
            title="Cancel this backup" aria-label="Cancel running backup">
            {progress.cancelling ? 'Cancelling…' : 'Cancel'}
          </button>
        {/if}
      </div>
      <div class="flex items-center justify-between text-xs text-text-muted mb-1.5">
        <span>Overall progress</span><span class="font-mono text-text-dim tabular-nums">{overallPct}%</span>
      </div>
      <div class="w-full h-2 bg-surface-4 rounded-full overflow-hidden">
        <div class="h-full rounded-full transition-all duration-300 {overallPct < 100 ? 'shimmer-bar' : 'bg-vault'}" style="width: {overallPct}%"></div>
      </div>
      <p class="text-2xs text-text-dim mt-2 tabular-nums">
        {progress.overallDone}/{progress.overallTotal} items · {elapsedStr}{#if progress.overallFailed > 0} · <span class="text-danger">{progress.overallFailed} failed</span>{/if}{#if liveSpeed} · <span class="text-info">{liveSpeed}</span>{/if}
      </p>
      {#if progress.currentItem}
        <p class="text-2xs text-text-dim mt-1 truncate">
          {progress.activeRun.run_type === 'restore' ? 'Restoring' : 'Backing up'}: <span class="text-text font-medium">{progress.currentItem.name}</span>{#if progress.currentItem.item_type} <span class="text-text-muted">({progress.currentItem.item_type})</span>{/if}
        </p>
        <ItemProgress item={progress.currentItem} runType={progress.activeRun.run_type} />
      {/if}
      {#if progress.phaseMessage}<p class="text-2xs text-warning animate-pulse mt-1">{progress.phaseMessage}</p>{/if}
      {#if liveDests.length > 1 || liveDests.some((d) => d.role === 'secondary')}
        <div class="flex flex-wrap gap-1.5 mt-2" data-live-destinations>
          {#each liveDests as d (d.storage_dest_id)}
            <span class="inline-flex items-center gap-1 text-2xs px-1.5 py-0.5 rounded bg-surface-3 text-text-muted">
              <span class="font-medium text-text">{d.storage_dest_name}</span>
              <span class="capitalize text-text-dim">{d.status}</span>
            </span>
          {/each}
        </div>
      {/if}
    </div>
  {:else}
    <div class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col">
      {@render mHead(CATALOG.progress.icon, 'Backup in progress')}
      <div class="flex items-center gap-2 mt-auto text-text-dim">
        <svg aria-hidden="true" class="w-5 h-5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ICONS.shield}/></svg>
        <div><p class="text-sm font-medium text-text">No backup running</p>{#if soonestNextRun}<p class="text-2xs text-text-dim tabular-nums">Next: {relTimeUntil(soonestNextRun)}</p>{/if}</div>
      </div>
    </div>
  {/if}
{/snippet}

{#snippet tActivity()}
  {#if runsError}{@render tileError(CATALOG.activity.icon, 'Recent activity', "Couldn't load recent runs", runDashboardReload)}{:else}
  <ActivityTimeline runs={recentRuns} maxItems={6} />
  {/if}
{/snippet}

{#snippet tJobs()}
  <div class="bg-surface-2 border border-border rounded-xl">
    <div class="px-4 py-3 border-b border-border flex items-center gap-2">
      <span class="w-6 h-6 rounded-lg bg-hue-purple-bg/15 text-hue-purple flex items-center justify-center shrink-0"><svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="1.8"><path stroke-linecap="round" stroke-linejoin="round" d={CATALOG.jobs.icon}/></svg></span>
      <span class="text-2xs font-semibold uppercase tracking-wider text-text-muted">Backup jobs</span>
      <a href="#/jobs" class="hit-target ml-auto text-xs text-vault-text hover:underline font-medium">View all →</a>
    </div>
    {#if jobs.length === 0}
      <div class="px-5 py-8 text-center text-sm text-text-muted">No backup jobs configured</div>
    {:else}
      <div class="divide-y divide-border">
        {#each jobs.slice(0, 5) as job (job.id)}
          {@const jobBusy = runningJob === job.id || isJobRunningOrQueued(progress, job.id)}
          {@const jobActive = runningJob === job.id || progress.activeRun?.job_id === job.id}
          <!-- A disabled Job can still run once; say so instead of hiding the button (#934). -->
          {@const pausedHint = !job.enabled && !jobBusy}
          <!-- On a phone the buttons wrap under the name instead of squeezing it (#920). -->
          <div class="px-5 py-3 flex flex-wrap items-center justify-between gap-x-2 gap-y-2">
            <div class="min-w-0 flex-[1_1_14rem]">
              <p class="text-sm font-medium truncate {job.enabled ? 'text-text' : 'text-text-muted'}" data-job-name>{job.name}</p>
              <p class="text-xs text-text-dim">{job.enabled ? 'Enabled' : 'Disabled'} · {!job.compression || job.compression === 'none' ? 'No compression' : job.compression}</p>
            </div>
            {#if !isReplicaMode()}
              <div class="flex items-center gap-2 shrink-0">
                <a href="#/restore?job={job.id}" class="flex items-center gap-1.5 text-xs px-3 py-1.5 rounded-lg font-medium transition-colors vault-press bg-surface-3 text-text-muted hover:bg-surface-4 hover:text-text" title="Restore from {job.name}" aria-label="Restore: {job.name}">
                  <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.refresh}/></svg>
                  Restore
                </a>
                <button onclick={() => runNow(job)} disabled={jobBusy} aria-label="{jobBusy ? (jobActive ? 'Running...' : 'Queued') : 'Run Now'}: {job.name}" title={pausedHint ? PAUSED_RUN_HINT : undefined} aria-describedby={pausedHint ? `dash-job-${job.id}-run-hint` : undefined} class="flex items-center gap-1.5 text-xs px-3 py-1.5 rounded-lg font-medium transition-colors vault-press {jobBusy ? 'bg-info/15 text-info cursor-default' : job.enabled ? 'bg-vault/10 text-vault-text hover:bg-vault/20' : 'bg-surface-3 text-text-muted hover:bg-surface-4 hover:text-text'}">
                  {#if jobBusy}
                    <InlineSpinner size="xs" />
                    {jobActive ? 'Running…' : 'Queued'}
                  {:else}
                    <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.play}/></svg>
                    Run Now
                  {/if}
                </button>
                {#if pausedHint}<span id="dash-job-{job.id}-run-hint" class="sr-only">{PAUSED_RUN_HINT}</span>{/if}
              </div>
            {/if}
          </div>
        {/each}
      </div>
    {/if}
  </div>
{/snippet}

{#snippet protItemRow(it)}
  {@const displayLabel = itemDisplayLabel({ item_type: it.group === 'flash' ? 'flash' : it.type, item_name: it.name, ...it.source })}
  {@const backedUp = it.state === 'protected' || it.state === 'out_of_date'}
  <div class="flex items-center gap-2.5 px-3 py-2 rounded-lg {it.state === 'protected' ? 'bg-success/5' : it.state === 'out_of_date' ? 'bg-warning/5' : 'bg-surface-3'} group" data-protection-state={it.state}>
    <div class="w-2 h-2 rounded-full shrink-0 {protectionDot(it.state)}"></div>
    {#if it.type === 'container' || it.type === 'vm'}
      <ItemIcon type={it.type} name={it.name} hasIcon={it.source?.has_icon === true} size="xs" />
    {/if}
    <!-- The name wraps rather than truncating, and the USB badge drops below it
         when the row is narrow (#715). -->
    <div class="min-w-0 flex-1 flex flex-wrap items-center gap-x-2 gap-y-0.5">
      <span class="text-sm text-text break-words min-w-0">{displayLabel}</span>
      {#if it.group === 'flash'}<span class="text-2xs px-1.5 py-0.5 rounded bg-surface-4 text-text-muted font-medium whitespace-nowrap">USB boot drive</span>{/if}
    </div>
    {#if backedUp && !isReplicaMode()}
      <a href="#/restore?type={it.type}&name={encodeURIComponent(it.name)}" class="inline-flex items-center justify-center min-h-[28px] min-w-[28px] max-lg:min-h-11 max-lg:min-w-11 p-1.5 text-text-muted hover:text-vault-text hover:bg-vault/10 rounded-md transition-colors shrink-0" title="Restore {it.name}" aria-label="Restore: {it.name}">
        <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.refresh}/></svg>
      </a>
    {/if}
    {#if it.state === 'protected'}
      <span class="inline-flex items-center gap-1 text-2xs text-success shrink-0 whitespace-nowrap">
        <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2.5" d={ICONS.shield}/></svg>
        <span class="sr-only">Protected</span>
      </span>
    {:else if it.state === 'out_of_date'}
      <span class="inline-flex items-center gap-1 text-2xs text-warning shrink-0 whitespace-nowrap tabular-nums" title={it.lastBackupAt ? `Last backup ${formatDate(it.lastBackupAt)}` : 'Out of date'}>
        <svg aria-hidden="true" class="w-3 h-3" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg>
        {it.lastBackupAt ? `Last backup ${relTime(it.lastBackupAt)}` : 'Out of date'}
      </span>
    {:else if it.state === 'pending'}
      {@render pendingBadge()}
    {:else if it.state === 'unknown'}
      <span class="text-2xs text-text-dim shrink-0">status unknown</span>
    {:else if it.state === 'ignored'}
      <span class="text-2xs text-text-dim shrink-0">ignored</span>
      {#if !isReplicaMode()}
        <button
          type="button"
          onclick={() => unignoreItem(it)}
          disabled={busyIgnoredKey === it.key}
          aria-label="Un-ignore {it.name}"
          class="text-2xs px-2 py-1 rounded-md border border-border bg-surface-2 text-text-muted hover:text-text hover:border-vault/40 transition-colors disabled:opacity-50 shrink-0"
        >
          {busyIgnoredKey === it.key ? 'Updating…' : 'Un-ignore'}
        </button>
      {/if}
    {:else}
      <span class="text-2xs text-text-dim shrink-0">unprotected</span>
      {#if (it.type === 'container' || it.type === 'vm') && !isReplicaMode()}
        <button
          type="button"
          onclick={() => ignoreItem(it)}
          disabled={busyIgnoredKey === it.key}
          aria-label="Ignore {it.name}"
          class="text-2xs px-2 py-1 rounded-md border border-border bg-surface-2 text-text-muted hover:text-text hover:border-vault/40 transition-colors disabled:opacity-50 shrink-0"
        >
          {busyIgnoredKey === it.key ? 'Ignoring…' : 'Ignore'}
        </button>
      {/if}
    {/if}
  </div>
{/snippet}

{#snippet protGroup(label, iconClass, iconPath, items)}
  {#if items.length > 0}
    <div>
      <div class="flex items-center gap-2 mb-3">
        <svg aria-hidden="true" class="w-4 h-4 {iconClass}" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={iconPath}/></svg>
        <h3 class="text-sm font-medium text-text">{label}</h3>
        <span class="text-xs text-text-dim ml-auto tabular-nums">{protection.known ? formatInt(items.filter(it => it.state === 'protected').length) : '–'}/{formatInt(items.length)}</span>
      </div>
      <!-- Items flow into as many columns as fit, so a long list doesn't leave
           the rest of the page empty beside it (#715). -->
      <div class="prot-item-grid grid gap-1.5">{#each items as it (it.key)}{@render protItemRow(it)}{/each}</div>
    </div>
  {/if}
{/snippet}

{#snippet tProtection()}
  {#if totalItems > 0 || ignoredCount > 0}
    <div class="bg-surface-2 border border-border rounded-xl">
      <div class="px-4 py-3 flex items-center justify-between gap-2 flex-wrap {protectionExpanded ? 'border-b border-border' : ''}">
        <div class="flex items-center gap-2 min-w-0 flex-wrap">
          <span class="w-6 h-6 rounded-lg {noTrackedWorkloads ? 'bg-surface-3 text-text-muted' : fullyProtected ? 'bg-hue-emerald-bg/15 text-hue-emerald' : 'bg-hue-amber-bg/15 text-hue-amber'} flex items-center justify-center shrink-0"><svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="1.8"><path stroke-linecap="round" stroke-linejoin="round" d={CATALOG.protection.icon}/></svg></span>
          <span class="text-2xs font-semibold uppercase tracking-wider text-text-muted">Protection</span>
          {#if protection.known}
            {#if noTrackedWorkloads}
              <span class="text-xs px-2 py-0.5 rounded-full font-medium tabular-nums shrink-0 bg-surface-3 text-text-muted">
                No tracked workloads · 0%
              </span>
            {:else}
              <span class="text-xs px-2 py-0.5 rounded-full font-medium tabular-nums shrink-0 {fullyProtected ? 'bg-success/15 text-success' : protectionPct >= 50 ? 'bg-warning/15 text-warning' : 'bg-danger/15 text-danger'}">
                {formatInt(totalProtected)}/{formatInt(totalItems)} protected · {protectionPct}%
              </span>
              {#if outOfDateCount > 0}<span class="text-xs px-2 py-0.5 rounded-full font-medium tabular-nums shrink-0 bg-warning/15 text-warning">{formatInt(outOfDateCount)} out of date</span>{/if}
            {/if}
            {#if ignoredCount > 0 || ignoredNotFoundCount > 0}<span class="text-xs px-2 py-0.5 rounded-full font-medium tabular-nums shrink-0 bg-surface-3 text-text-muted">{ignoredCountLabel(ignoredCount, ignoredNotFoundCount)}</span>{/if}
          {:else}
            <span class="text-xs px-2 py-0.5 rounded-full font-medium shrink-0 bg-surface-3 text-text-muted">Status unknown</span>
          {/if}
        </div>
        {#if hasUnprotectedItems && !isReplicaMode()}
          <a href="#/jobs" class="hit-target text-xs text-vault-text hover:underline transition-colors font-medium">+ Add to Backup</a>
        {:else if fullyProtected || noTrackedWorkloads}
          <button onclick={toggleProtection} aria-expanded={protectionExpanded} class="flex items-center gap-1 text-xs font-medium text-text-muted hover:text-text transition-colors">
            {protectionExpanded ? 'Hide items' : 'Show items'}
            <svg aria-hidden="true" class="w-4 h-4 transition-transform {protectionExpanded ? 'rotate-180' : ''}" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronDown}/></svg>
          </button>
        {/if}
      </div>
      {#if protectionExpanded}
        <div class="p-5">
          {#if totalItems > 0}
            <div class="w-full h-2 bg-surface-4 rounded-full overflow-hidden mb-5">
              <div class="h-full rounded-full transition-[width] duration-500 ease-[cubic-bezier(0.23,1,0.32,1)] {protectionBar}" style="width: {protection.known ? protectionPct : 0}%"></div>
            </div>
          {/if}
          <div class="space-y-6">
            {#if noTrackedWorkloads}
              <p class="text-sm text-text-muted">No tracked workloads. All currently discovered items are ignored.</p>
            {:else if needsProtectionItems.length > 0}
              <div>
                <div class="flex items-center gap-2 mb-3">
                  <svg aria-hidden="true" class="w-4 h-4 text-warning" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg>
                  <h3 class="text-sm font-medium text-text">Needs protection</h3>
                  <span class="text-xs text-text-dim tabular-nums">{formatInt(needsProtectionItems.length)}</span>
                </div>
                <div class="prot-item-grid grid gap-1.5">{#each needsProtectionItems as it (it.key)}{@render protItemRow(it)}{/each}</div>
              </div>
              {#if totalProtected > 0}
                <div class="pt-4 border-t border-border">
                  <button
                    type="button"
                    onclick={() => { showProtectedItems = !showProtectedItems }}
                    aria-expanded={showProtectedItems}
                    class="hit-target flex items-center gap-2 text-sm font-medium text-text-muted hover:text-text transition-colors"
                  >
                    <svg aria-hidden="true" class="w-4 h-4 transition-transform duration-150 ease-[cubic-bezier(0.23,1,0.32,1)] {showProtectedItems ? 'rotate-90' : ''}" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronRight}/></svg>
                    <span class="tabular-nums">Protected items ({formatInt(totalProtected)})</span>
                  </button>
                  {#if showProtectedItems}
                    <div class="space-y-6 mt-4" in:fly={{ y: prefersReducedMotion() ? 0 : -4, duration: prefersReducedMotion() ? 0 : 150, easing: cubicOut }} out:fade={{ duration: prefersReducedMotion() ? 0 : 100 }}>
                      {@render protGroup('Containers', 'text-hue-blue', ITEM_TYPE_ICONS.container, protectedGroups.container)}
                      {@render protGroup('Virtual Machines', 'text-hue-purple', ITEM_TYPE_ICONS.vm, protectedGroups.vm)}
                      {@render protGroup('Folders', 'text-text-muted', ICONS.folder, protectedGroups.folder)}
                      {@render protGroup('Flash Drive', 'text-text-muted', ITEM_TYPE_ICONS.flash, protectedGroups.flash)}
                    </div>
                  {/if}
                </div>
              {/if}
            {:else}
              {@render protGroup('Containers', 'text-hue-blue', ITEM_TYPE_ICONS.container, protection.groups.container)}
              {@render protGroup('Virtual Machines', 'text-hue-purple', ITEM_TYPE_ICONS.vm, protection.groups.vm)}
              {@render protGroup('Folders', 'text-text-muted', ICONS.folder, protection.groups.folder)}
              {@render protGroup('Flash Drive', 'text-text-muted', ITEM_TYPE_ICONS.flash, protection.groups.flash)}
            {/if}
            {#if ignoredItems.length > 0 || ignoredNotFoundCount > 0}
              <div class="{totalItems > 0 ? 'pt-4 border-t border-border' : ''}" data-ignored-section>
                {#if ignoredItems.length > 0}
                <button
                  type="button"
                  onclick={() => { showIgnoredItems = !showIgnoredItems }}
                  aria-expanded={showIgnoredItems}
                  class="hit-target flex items-center gap-2 text-sm font-medium text-text-muted hover:text-text transition-colors"
                >
                  <svg aria-hidden="true" class="w-4 h-4 transition-transform duration-150 ease-[cubic-bezier(0.23,1,0.32,1)] {showIgnoredItems ? 'rotate-90' : ''}" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronRight}/></svg>
                  <span class="tabular-nums">Ignored ({formatInt(ignoredItems.length)})</span>
                </button>
                {#if showIgnoredItems}
                  <div class="prot-item-grid grid gap-1.5 mt-4" in:fly={{ y: prefersReducedMotion() ? 0 : -4, duration: prefersReducedMotion() ? 0 : 150, easing: cubicOut }} out:fade={{ duration: prefersReducedMotion() ? 0 : 100 }}>
                    {#each ignoredItems as it (it.key)}{@render protItemRow(it)}{/each}
                  </div>
                {/if}
                {/if}
                {#if ignoredNotFoundCount > 0}
                  <p class="text-xs text-text-muted {ignoredItems.length > 0 ? 'mt-2' : ''}">
                    {ignoredNotFoundNote(ignoredNotFoundCount)}
                    <a href="#/settings/general" class="hit-target text-vault-text hover:underline font-medium">Review in Settings → Ignored Items</a>
                  </p>
                {/if}
              </div>
            {/if}
          </div>
        </div>
      {/if}
    </div>
  {:else}
    {@render metricCardEmpty(CATALOG.protection.icon, 'Protection status')}
  {/if}
{/snippet}

{#snippet tStorageCombined()}
  {#if storageCombined}
    <a href="#/storage" class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col cursor-pointer hover:border-vault/40 transition-colors">
      {@render mHead(CATALOG.storageCombined.icon, 'Storage used')}
      <p class="text-metric leading-none font-bold text-text tabular-nums">{formatBytes(storageCombined.used)}</p>
      <p class="text-2xs text-text-muted mt-1 tabular-nums">of {formatBytes(storageCombined.total)} · {storageCombined.count} target{storageCombined.count === 1 ? '' : 's'}</p>
      <div class="h-2 rounded-full overflow-hidden mt-2.5 vault-meter {storageCombined.pct >= 90 ? 'bg-hue-rose-bg/20' : storageCombined.pct >= 70 ? 'bg-hue-amber-bg/20' : 'bg-hue-emerald-bg/20'}" data-meter-state={storageCombined.pct >= 90 ? 'danger' : storageCombined.pct >= 70 ? 'warning' : 'ok'}>
        <div class="h-full rounded-full transition-[width] duration-500 ease-[cubic-bezier(0.22,1,0.36,1)] motion-reduce:transition-none vault-meter-fill {storageCombined.pct >= 90 ? 'bg-hue-rose-bg' : storageCombined.pct >= 70 ? 'bg-hue-amber-bg' : 'bg-hue-emerald-bg'}" style="width: {storageCombined.pct}%"></div>
      </div>
    </a>
  {:else}{@render metricCardEmpty(CATALOG.storageCombined.icon, 'Storage used')}{/if}
{/snippet}

{#snippet tStoragePerTarget()}
  <a href="#/storage" class="block bg-surface-2 border border-border rounded-xl p-3.5 cursor-pointer hover:border-vault/40 transition-colors">
    {@render mHead(CATALOG.storagePerTarget.icon, 'Storage per target')}
    {#if storageCaps.length}
      <div class="flex flex-col gap-2.5">
        {#each storageCaps as s (s.id)}
          {@const pct = s.usage.percent == null ? null : Math.round(s.usage.percent)}
          <div>
            <div class="flex justify-between text-xs mb-1"><span class="text-text truncate">{s.name}</span>{#if pct == null}<span class="text-text-dim shrink-0 ml-2 italic">Used space unavailable</span>{:else}<span class="text-text-dim shrink-0 ml-2 tabular-nums">{formatBytes(s.usage.usedBytes)} · <span class="{pct >= 90 ? 'text-hue-rose' : pct >= 70 ? 'text-hue-amber' : 'text-hue-emerald'}">{formatBytes(s.usage.freeBytes)} free</span></span>{/if}</div>
            {#if pct != null}
              <div class="h-2 rounded-full overflow-hidden vault-meter {pct >= 90 ? 'bg-hue-rose-bg/20' : pct >= 70 ? 'bg-hue-amber-bg/20' : 'bg-hue-emerald-bg/20'}" data-meter-state={pct >= 90 ? 'danger' : pct >= 70 ? 'warning' : 'ok'}>
                <div class="h-full rounded-full transition-[width] duration-500 ease-[cubic-bezier(0.22,1,0.36,1)] motion-reduce:transition-none vault-meter-fill {pct >= 90 ? 'bg-hue-rose-bg' : pct >= 70 ? 'bg-hue-amber-bg' : 'bg-hue-emerald-bg'}" style="width: {pct}%"></div>
              </div>
            {/if}
          </div>
        {/each}
      </div>
    {:else}<p class="text-xs text-text-dim mt-auto">No capacity data yet — probe a destination on the Storage page.</p>{/if}
  </a>
{/snippet}

{#snippet tRecovery()}
  <a href="#/recovery" class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col cursor-pointer hover:border-vault/40 transition-colors">
    {@render mHead(CATALOG.recovery.icon, 'Recovery readiness')}
    <p class="text-metric leading-none font-bold tabular-nums {protectionText}">{protection.known ? `${protectionPct}%` : '–'}</p>
    <div class="h-1.5 bg-surface-4 rounded-full overflow-hidden mt-2.5"><div class="h-full {protectionBar}" style="width: {protection.known ? protectionPct : 0}%"></div></div>
    <p class="text-2xs text-text-muted mt-1.5 tabular-nums">{#if protection.known}{#if noTrackedWorkloads}No tracked workloads{:else}{formatInt(totalProtected)} of {formatInt(totalItems)} protected{#if outOfDateCount > 0} · {formatInt(outOfDateCount)} out of date{/if}{/if}{:else}Protection status unavailable{/if}</p>
  </a>
{/snippet}

{#snippet tAttention()}
  <a href="#{attentionHref({ failures: recentFailures, unprotected: knownUnprotected, outOfDate: outOfDateCount, criticalAnomalies, otherProblems, replica: isReplicaMode() })}" class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col cursor-pointer hover:border-vault/40 transition-colors">
    {@render mHead(CATALOG.attention.icon, 'Needs attention')}
    <p class="text-metric leading-none font-bold tabular-nums {attentionCount > 0 ? 'text-danger' : healthSummary ? 'text-success' : 'text-text-dim'}">{formatInt(attentionCount)}</p>
    <p class="text-2xs text-text-muted mt-auto pt-1.5">{attentionCaption({ failures: recentFailures, unprotected: knownUnprotected, outOfDate: outOfDateCount, other: otherProblems, fullyProtected, known: !!healthSummary })}</p>
  </a>
{/snippet}

{#snippet tSuccessRate()}
  {#if runsError}{@render tileError(CATALOG.successrate.icon, 'Success rate', "Couldn't load recent runs", runDashboardReload)}{:else}
  <a href="#/history" class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col cursor-pointer hover:border-vault/40 transition-colors">
    {@render mHead(CATALOG.successrate.icon, 'Success rate')}
    {#if successStats}
      <p class="text-metric leading-none font-bold text-text tabular-nums">{successStats.pct}%</p>
      <div class="h-1.5 bg-surface-4 rounded-full overflow-hidden mt-2.5"><div class="h-full {successStats.pct >= 90 ? 'bg-success' : successStats.pct >= 50 ? 'bg-warning' : 'bg-danger'}" style="width: {successStats.pct}%"></div></div>
      <p class="text-2xs text-text-muted mt-1.5 tabular-nums">{successStats.ok} of {successStats.total} newest run{successStats.total === 1 ? '' : 's'}</p>
    {:else}
      <p class="text-metric leading-none font-bold text-text-dim">—</p>
      <p class="text-2xs text-text-dim mt-auto pt-1.5">{newestRuns.length ? 'No recent backup' : 'No completed runs yet'}</p>
    {/if}
  </a>
  {/if}
{/snippet}

{#snippet tAnomalies()}
  {#if getAnomalyEnabled() && anomaliesError}
    <!-- Unknown is not green: a failed count is "unavailable", never 0 (#681). -->
    <div class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col">
      {@render mHead(CATALOG.anomalies.icon, 'Anomalies')}
      <p class="text-metric leading-none font-bold text-text-dim">–</p>
      <div class="mt-auto pt-1.5"><LoadError compact title="Anomalies unavailable" onretry={retryAnomalies} retrying={anomaliesRetrying} /></div>
    </div>
  {:else if getAnomalyEnabled()}
    <a href="#/anomalies" class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col cursor-pointer hover:border-vault/40 transition-colors">
      {@render mHead(CATALOG.anomalies.icon, 'Anomalies')}
      <p class="text-metric leading-none font-bold tabular-nums {anomalies.openList.length === 0 ? 'text-success' : 'text-warning'}">{anomalies.openList.length}</p>
      <p class="text-2xs text-text-dim mt-auto pt-1.5">{anomalies.openList.length === 0 ? 'No unusual runs detected' : 'open — review on Anomalies'}</p>
    </a>
  {:else}{@render metricCardEmpty(CATALOG.anomalies.icon, 'Anomalies')}{/if}
{/snippet}

{#snippet tQuickActions()}
  <div class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col">
    {@render mHead(CATALOG.quickactions.icon, 'Quick actions')}
    {#if !isReplicaMode()}
      <div class="flex flex-col gap-1.5 mt-auto">
        <button onclick={askRunAll} disabled={runningAll || enabledJobs.length === 0} class="text-xs font-medium px-3 py-2 rounded-lg bg-vault text-on-vault hover:bg-vault-dark disabled:opacity-50 transition-colors text-left">
          {runningAll ? 'Starting…' : 'Run all backups'}
        </button>
        <div class="flex gap-1.5">
          <a href="#/jobs" class="flex-1 text-center text-xs font-medium px-3 py-2 rounded-lg bg-vault/10 text-vault-text hover:bg-vault/20 transition-colors">New job</a>
          <a href="#/restore" class="flex-1 text-center text-xs font-medium px-3 py-2 rounded-lg bg-vault/10 text-vault-text hover:bg-vault/20 transition-colors">Restore</a>
        </div>
      </div>
    {:else}
      <p class="text-xs text-text-dim mt-auto">Read-only replica</p>
    {/if}
  </div>
{/snippet}

{#snippet tSizeTrend()}
  {#if trendError}
    <div class="bg-surface-2 border border-border rounded-xl p-3.5">
      {@render mHead(CATALOG.sizeTrend.icon, 'Backup size trend')}
      <LoadError compact title="Couldn't load the size trend" onretry={retryTrend} />
    </div>
  {:else}
  <a href="#/history" class="block bg-surface-2 border border-border rounded-xl p-3.5 cursor-pointer hover:border-vault/40 transition-colors">
    <div class="flex items-center gap-2 mb-2.5">
      <span class="w-6 h-6 rounded-md bg-vault/10 text-vault-text flex items-center justify-center shrink-0"><svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="1.8"><path stroke-linecap="round" stroke-linejoin="round" d={CATALOG.sizeTrend.icon}/></svg></span>
      <span class="text-2xs font-semibold uppercase tracking-wider text-text-muted truncate">Backup size trend</span>
      {#if trendChange}
        <span class="ml-auto text-2xs font-semibold px-2 py-0.5 rounded-full tabular-nums bg-surface-3 {sizeTrendClass(trendChange.pctChange > 0 ? 'up' : 'down')}">{trendChange.pctChange >= 0 ? '+' : ''}{formatInt(trendChange.pctChange)}% · 30d</span>
      {/if}
    </div>
    {#if trendPolyline}
      <svg viewBox="0 0 300 64" preserveAspectRatio="none" class="w-full h-20" aria-hidden="true">
        <polyline points="{trendPolyline} 300,64 0,64" fill="var(--color-vault)" opacity="0.10" vector-effect="non-scaling-stroke" />
        <polyline points={trendPolyline} fill="none" stroke="var(--color-vault)" stroke-width="2" vector-effect="non-scaling-stroke" />
      </svg>
      {#if trendChange}<p class="text-2xs text-text-dim mt-2 tabular-nums">Typical backup day: {formatBytes(trendChange.recent)} in the last 15 days, {formatBytes(trendChange.before)} in the 15 before</p>{/if}
    {:else}
      <p class="text-xs text-text-dim py-5 text-center">{trendLoading ? 'Loading trend…' : 'Not enough history yet'}</p>
    {/if}
  </a>
  {/if}
{/snippet}

{#snippet tCalendar()}
  <div class="bg-surface-2 border border-border rounded-xl p-3.5">
    <div class="flex items-center gap-2">
      <div class="flex-1 min-w-0">{@render mHead(CATALOG.calendar.icon, 'Backup calendar')}</div>
      <a href="#/history" class="text-xs text-vault-text hover:underline font-medium mb-2.5 shrink-0">View history →</a>
    </div>
    {#if calendarError}
      <LoadError compact title="Couldn't load the backup calendar" onretry={retryCalendar} />
    {:else if calendarGrid}
      <div class="flex items-start justify-between gap-4 flex-wrap">
        <!-- The coloured grid is a picture of the table below, which carries the
             per-day detail for screen readers (#690). -->
        <div class="flex gap-2" aria-hidden="true">
          <div class="grid gap-1 text-2xs leading-none text-text-dim shrink-0 items-center" style="grid-template-rows: repeat(7, 15px);">
            <span></span><span>Mon</span><span></span><span>Wed</span><span></span><span>Fri</span><span></span>
          </div>
          <div class="grid gap-1" style="grid-auto-flow: column; grid-template-rows: repeat(7, 15px); grid-auto-columns: 15px;">
            {#each calendarGrid as d (d.key)}
              <div class="rounded-[3px]" style={calCellStyle(d)} title="{calDayLabel(d)} — {calDayText(d)}"></div>
            {/each}
          </div>
        </div>
        <div class="sr-only">
          <table>
            <caption>Backups per day, last 5 weeks</caption>
            <thead><tr><th scope="col">Day</th><th scope="col">Backed up</th></tr></thead>
            <tbody>
              {#each calendarGrid.filter(d => !d.future) as d (d.key)}
                <tr><th scope="row">{calDayLabel(d)}</th><td>{calDayText(d)}</td></tr>
              {/each}
            </tbody>
          </table>
        </div>
        {#if calendarStats}
          <div class="flex gap-5 sm:gap-6 shrink-0">
            <div>
              <p class="text-xl font-bold text-text tabular-nums leading-none">{calendarStats.ran}<span class="text-xs text-text-dim font-semibold">/{calendarStats.days}</span></p>
              <p class="text-2xs text-text-dim mt-1">days backed up</p>
            </div>
            <div>
              <p class="text-xl font-bold text-text tabular-nums leading-none">{calendarStats.streak}</p>
              <p class="text-2xs text-text-dim mt-1">day streak</p>
            </div>
          </div>
        {/if}
      </div>
      <div class="flex items-center gap-1.5 mt-3 text-2xs text-text-dim">
        <span aria-hidden="true">Less</span>
        <span aria-hidden="true" class="w-2.5 h-2.5 rounded-[3px] bg-surface-4"></span>
        <span aria-hidden="true" class="w-2.5 h-2.5 rounded-[3px]" style="background: color-mix(in srgb, var(--color-success) 40%, transparent);"></span>
        <span aria-hidden="true" class="w-2.5 h-2.5 rounded-[3px]" style="background: color-mix(in srgb, var(--color-success) 70%, transparent);"></span>
        <span aria-hidden="true" class="w-2.5 h-2.5 rounded-[3px] bg-success"></span>
        <span aria-hidden="true">More</span>
        {#if calendarGrid.some((d) => d.partial)}
          <span aria-hidden="true" class="w-2.5 h-2.5 rounded-[3px] bg-warning ml-2"></span>
          <span aria-hidden="true">Partial</span>
        {/if}
        <span class="ml-auto tabular-nums">{formatBytes(calendarStats?.total || 0)} in {calendarStats?.days} days</span>
      </div>
    {:else}
      <p class="text-xs text-text-dim py-6 text-center">{calendarLoading ? 'Loading…' : 'No backups in the last 5 weeks'}</p>
    {/if}
  </div>
{/snippet}

{#snippet tSavings()}
  {#if dedupSummary}
    <a href="#/storage" class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col cursor-pointer hover:border-vault/40 transition-colors">
      {@render mHead(CATALOG.savings.icon, 'Dedup & compression')}
      <p class="text-metric leading-none font-bold text-success tabular-nums">{dedupSummary.ratio.toFixed(1)}×</p>
      <p class="text-2xs text-text-muted mt-auto pt-1.5 tabular-nums">{formatBytes(dedupSummary.logical)} → {formatBytes(dedupSummary.physical)} stored</p>
    </a>
  {:else}
    <div class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col">
      {@render mHead(CATALOG.savings.icon, 'Dedup & compression')}
      {#if dedupError}
        <div class="mt-auto"><LoadError compact title="Couldn't load dedup savings" onretry={retryDedup} /></div>
      {:else}
        <p class="text-2xs text-text-dim mt-auto">{dedupLoading ? 'Loading…' : 'No deduplicated data yet'}</p>
      {/if}
    </div>
  {/if}
{/snippet}

{#snippet tForecast()}
  {#if forecastSummary}
    <a href="#/storage" class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col cursor-pointer hover:border-vault/40 transition-colors">
      {@render mHead(CATALOG.forecast.icon, 'Storage forecast')}
      <p class="text-metric leading-none font-bold text-text tabular-nums">~{forecastSummary.days}<span class="text-base text-text-dim font-semibold"> days</span></p>
      <p class="text-2xs text-text-muted mt-1.5">until {forecastSummary.name} is full</p>
      <p class="text-2xs text-warning mt-auto pt-1 font-medium tabular-nums">+{formatBytes(forecastSummary.perDay)}/day</p>
    </a>
  {:else}
    <div class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col">
      {@render mHead(CATALOG.forecast.icon, 'Storage forecast')}
      {#if forecastError}
        <div class="mt-auto"><LoadError compact title="Couldn't load the storage forecast" onretry={retryForecast} /></div>
      {:else}
        <p class="text-2xs text-text-dim mt-auto">{forecastLoading ? 'Loading…' : forecastNote}</p>
      {/if}
    </div>
  {/if}
{/snippet}

{#snippet tLargest()}
  <div class="bg-surface-2 border border-border rounded-xl p-3.5">
    {@render mHead(CATALOG.largest.icon, 'Largest backups')}
    {#if largestBackups.length}
      {@const max = largestBackups[0].size}
      <div class="flex flex-col gap-2.5">
        {#each largestBackups as b (b.name)}
          <div>
            <div class="flex justify-between text-xs mb-1"><span class="text-text truncate">{b.name}</span><span class="text-text-dim shrink-0 ml-2 tabular-nums">{formatBytes(b.size)}</span></div>
            <div class="h-1.5 bg-surface-4 rounded-full overflow-hidden"><div class="h-full bg-vault" style="width: {Math.round(b.size / max * 100)}%"></div></div>
          </div>
        {/each}
      </div>
    {:else if largestError}
      <LoadError compact title="Couldn't load the largest backups" onretry={retryLargest} />
    {:else}
      <p class="text-xs text-text-dim py-4 text-center">{largestLoading ? 'Loading…' : 'No sized backups yet'}</p>
    {/if}
  </div>
{/snippet}

{#snippet tRetention()}
  {#if retentionError}
    <div class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col">
      {@render mHead(CATALOG.retention.icon, 'Retention & cleanup')}
      <div class="mt-auto"><LoadError compact title="Couldn't load retention" onretry={retryRetention} /></div>
    </div>
  {:else}
  <a href="#/jobs" class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col cursor-pointer hover:border-vault/40 transition-colors">
    {@render mHead(CATALOG.retention.icon, 'Retention & cleanup')}
    {#if retentionSummary}
      <p class="text-metric leading-none font-bold text-text tabular-nums">{retentionSummary.prunable}<span class="text-base text-text-dim font-semibold"> prunable</span></p>
      <p class="text-2xs text-text-muted mt-1.5 tabular-nums">of {retentionSummary.total} restore point{retentionSummary.total === 1 ? '' : 's'}{#if soonestRetentionNextRun} · next prune {relTimeUntil(soonestRetentionNextRun)}{/if}</p>
    {:else}
      <p class="text-2xs text-text-dim mt-auto">{retentionLoading ? 'Loading…' : 'No retention policy set'}</p>
    {/if}
  </a>
  {/if}
{/snippet}

{#snippet tReplicationStatus()}
  {#if replicationSummary}
    {@const rs = replicationSummary}
    {@const noneActive = rs.enabled === 0}
    {@const ok = !noneActive && rs.failed === 0 && rs.partial === 0 && rs.synced === rs.enabled}
    {@const caption = rs.failed > 0 ? `${rs.failed} failed` : rs.partial > 0 ? `${rs.partial} partial` : ok ? 'All offsite copies synced' : 'sync pending'}
    <a href="#/replication" class="bg-surface-2 border border-border rounded-xl p-3.5 min-h-[104px] flex flex-col cursor-pointer hover:border-vault/40 transition-colors">
      {@render mHead(CATALOG.replicationStatus.icon, 'Replication status')}
      {#if noneActive}
        <p class="text-base font-bold text-text-dim mt-auto">All sources disabled</p>
        <p class="text-2xs text-text-muted mt-1.5 tabular-nums">{rs.total} configured</p>
      {:else}
        <!-- numerator and denominator both scoped to enabled sources, so the
             count and the caption never disagree (e.g. "2/2 · All synced"). -->
        <p class="text-metric leading-none font-bold tabular-nums {rs.failed > 0 ? 'text-danger' : ok ? 'text-success' : 'text-warning'}">{rs.synced}<span class="text-base text-text-dim font-semibold">/{rs.enabled}</span></p>
        <p class="text-2xs text-text-muted mt-1.5 tabular-nums">{caption}{#if rs.lastSync} · last {relTime(rs.lastSync)}{/if}</p>
      {/if}
    </a>
  {:else}{@render metricCardEmpty(CATALOG.replicationStatus.icon, 'Replication status')}{/if}
{/snippet}

{#snippet tileBody(id)}
  {#if id === 'health'}{@render tHealth()}
  {:else if id === 'protected'}{@render tProtected()}
  {:else if id === 'nextrun'}{@render tNextRun()}
  {:else if id === 'lastbackup'}{@render tLastBackup()}
  {:else if id === 'threetwoone'}{@render tThreeTwoOne()}
  {:else if id === 'progress'}{@render tProgress()}
  {:else if id === 'activity'}{@render tActivity()}
  {:else if id === 'jobs'}{@render tJobs()}
  {:else if id === 'protection'}{@render tProtection()}
  {:else if id === 'storageCombined'}{@render tStorageCombined()}
  {:else if id === 'storagePerTarget'}{@render tStoragePerTarget()}
  {:else if id === 'recovery'}{@render tRecovery()}
  {:else if id === 'attention'}{@render tAttention()}
  {:else if id === 'successrate'}{@render tSuccessRate()}
  {:else if id === 'anomalies'}{@render tAnomalies()}
  {:else if id === 'quickactions'}{@render tQuickActions()}
  {:else if id === 'sizeTrend'}{@render tSizeTrend()}
  {:else if id === 'calendar'}{@render tCalendar()}
  {:else if id === 'savings'}{@render tSavings()}
  {:else if id === 'forecast'}{@render tForecast()}
  {:else if id === 'largest'}{@render tLargest()}
  {:else if id === 'retention'}{@render tRetention()}
  {:else if id === 'replicationStatus'}{@render tReplicationStatus()}
  {/if}
{/snippet}

<PullToRefresh onrefresh={runDashboardReload}>
<div>
  <div class="dash-page-head flex items-start justify-between gap-4 mb-6 flex-wrap">
    <div>
      <h1 class="text-2xl font-bold text-text">Dashboard</h1>
      <div class="flex items-center gap-2 mt-1 flex-wrap">
        <p class="text-sm text-text-muted">{layout.editMode ? 'Arrange your dashboard — drag, add, or remove tiles' : 'Overview of your backup system'}</p>
        {#if health}
          <span class="inline-flex items-center gap-1.5 text-xs text-text-dim">
            <span class="relative flex h-2 w-2">
              {#if health.status === 'ok'}<span class="animate-ping absolute inline-flex h-full w-full rounded-full bg-success opacity-60"></span>{/if}
              <span class="relative inline-flex rounded-full h-2 w-2 {health.status === 'ok' ? 'bg-success' : 'bg-danger'}"></span>
            </span>
            {health.status === 'ok' ? 'Online' : 'Offline'}<!-- The desktop sidebar already shows the version (#715); embedded has no sidebar.
            --><span data-dash-version class="lg:[html:not(.vault-embedded)_&]:hidden"> · v{health.version || '?'}</span>
          </span>
        {/if}
      </div>
    </div>
    {#if !loading && !error && storage.length > 0 && jobs.length > 0}
      <!-- On phones Customize sits below the status banner, so the verdict is the
           first thing under the heading (#699). -->
      <div class="dash-head-actions {layout.editMode ? 'flex' : 'hidden sm:flex'} gap-2 w-full sm:w-auto">
        {#if layout.editMode}
          <button onclick={layout.reset} class="flex-1 sm:flex-none min-h-[44px] px-4 py-2 text-sm font-medium text-text-muted hover:text-text bg-surface-2 border border-border hover:bg-surface-3 rounded-lg transition-colors vault-press">Reset</button>
          <button onclick={layout.toggleEdit} class="flex-1 sm:flex-none min-h-[44px] inline-flex items-center justify-center gap-1.5 px-4 py-2 text-sm font-semibold text-on-status bg-success hover:bg-success/90 rounded-lg transition-colors vault-press">
            <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="3"><path stroke-linecap="round" stroke-linejoin="round" d={ICONS.check}/></svg>Done
          </button>
        {:else}
          <button onclick={layout.toggleEdit} class="flex-1 sm:flex-none min-h-[44px] inline-flex items-center justify-center gap-1.5 px-4 py-2 text-sm font-medium text-text-muted hover:text-text bg-surface-2 border border-border hover:bg-surface-3 rounded-lg transition-colors vault-press">
            <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2"><path stroke-linecap="round" stroke-linejoin="round" d="M11 4H4a2 2 0 00-2 2v14a2 2 0 002 2h14a2 2 0 002-2v-7M18.5 2.5a2.121 2.121 0 013 3L12 15l-4 1 1-4 9.5-9.5z"/></svg>Customize
          </button>
        {/if}
      </div>
    {/if}
  </div>

  {#if isReplicaMode()}
    <div class="flex items-center gap-2.5 bg-surface-3 border border-border rounded-xl px-4 py-2.5 mb-4 text-sm text-text-muted">
      <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.lock}/></svg>
      <span>Read-only replica — write actions are disabled on this instance.</span>
    </div>
  {/if}

  {#if outage}
    <DaemonOutage onretry={runDashboardReload} />
  {:else}
    <!-- The Welcome card is the first-run call to action, so the setup banner
         would only repeat it (#885). -->
    {#if !showWelcome}<StatusBanner status={backupStatus} />{/if}
    {#if !isReplicaMode() && healthSummary?.no_offsite_copy}
      <div role="region" aria-label="No offsite copy" class="bg-warning/10 border border-warning/30 rounded-xl px-4 py-3 mb-4">
        <OffsiteCopyWarning summary={healthSummary} onchange={refreshHealthSummary} />
      </div>
    {/if}
    {#if !isReplicaMode()}
      <DrillHealthSummary summary={healthSummary} />
    {/if}
  {/if}
  <p class="sr-only" role="status" aria-live="polite" aria-atomic="true" data-progress-announcer>{progressAnnouncementText}</p>

  {#if !isReplicaMode() && appdataMigrationDetected && !appdataMigrationDismissed}
    <div
      role="region"
      aria-label="AppData Backup migration available"
      class="flex flex-wrap items-center justify-between gap-3 bg-info/10 border border-info/30 rounded-xl px-4 py-3 mb-4 text-sm"
    >
      <div class="flex items-start gap-2.5 min-w-0 flex-1">
        <svg aria-hidden="true" class="w-5 h-5 text-info shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.info} />
        </svg>
        <div class="space-y-0.5">
          <div class="font-semibold text-text">AppData Backup installation detected</div>
          <p class="text-xs text-text-muted">
            {appdataMigrationHasActive
              ? 'Resume your guided migration to verify and import your backup sets, then set up Vault Jobs for future backups.'
              : 'Import your AppData Backup history read-only and set up Vault Jobs for future backups.'}
          </p>
        </div>
      </div>
      <div class="flex items-center gap-2 shrink-0">
        <a href="#/migration" class="btn btn-primary btn-sm">
          {appdataMigrationHasActive ? 'Resume Migration' : 'Start Guided Migration'}
        </a>
        <button
          type="button"
          class="btn btn-secondary btn-sm"
          aria-label="Dismiss AppData Backup migration banner"
          onclick={dismissAppdataBanner}
        >
          Dismiss
        </button>
      </div>
    </div>
  {/if}

  {#if !loading && !error && storage.length > 0 && jobs.length > 0 && !layout.editMode}
    <div class="sm:hidden flex justify-end -mt-2 mb-3">
      <button onclick={layout.toggleEdit} class="min-h-[44px] inline-flex items-center gap-1.5 px-3 py-2 text-sm font-medium text-text-muted hover:text-text hover:bg-surface-3 rounded-lg transition-colors vault-press">
        <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2"><path stroke-linecap="round" stroke-linejoin="round" d="M11 4H4a2 2 0 00-2 2v14a2 2 0 002 2h14a2 2 0 002-2v-7M18.5 2.5a2.121 2.121 0 013 3L12 15l-4 1 1-4 9.5-9.5z"/></svg>Customize
      </button>
    </div>
  {/if}

  {#if loading}
    <Skeleton variant="stats" />
    <Skeleton variant="card" count={3} />
  {:else if error}
    {#if !outage}<LoadError title="Couldn't load the dashboard" message={error} onretry={runDashboardReload} />{/if}
  {:else if storage.length === 0 && jobs.length === 0}
    <Welcome onstart={() => navigate('/storage')} onrecover={isReplicaMode() ? undefined : () => navigate('/recover')} />
  {:else}
    <!-- Getting Started Guide (shown when no storage or no jobs) -->
    {#if storage.length === 0 || jobs.length === 0}
      <div class="bg-surface-2 border border-vault/30 rounded-xl p-6 mb-8">
        <div class="flex items-start gap-4">
          <div class="w-10 h-10 rounded-lg bg-vault/10 flex items-center justify-center shrink-0 mt-0.5">
            <svg aria-hidden="true" class="w-5 h-5 text-vault" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.bolt}/></svg>
          </div>
          <div class="flex-1 min-w-0">
            <h2 class="text-base font-semibold text-text">Getting Started</h2>
            <p class="text-sm text-text-muted mt-1">Set up your backup system in a few easy steps.</p>
            <div class="mt-4 flex flex-col sm:flex-row gap-3">
              <button onclick={() => navigate('/storage')} class="flex items-center gap-3 px-4 py-3 rounded-lg border transition-colors text-left {storage.length > 0 ? 'border-success/30 bg-success/5' : 'border-vault/40 bg-vault/5 hover:bg-vault/10'}">
                <div class="w-7 h-7 rounded-full flex items-center justify-center text-xs font-bold shrink-0 {storage.length > 0 ? 'bg-success text-on-status' : 'bg-vault text-on-vault'}">
                  {#if storage.length > 0}<svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="3" d={ICONS.check}/></svg>{:else}1{/if}
                </div>
                <div>
                  <p class="text-sm font-medium {storage.length > 0 ? 'text-success' : 'text-text'}">Configure Storage</p>
                  <p class="text-xs {storage.length > 0 ? 'text-success' : 'text-text-dim'}">{storage.length > 0 ? `${storage.length} destination${storage.length !== 1 ? 's' : ''} configured` : 'Set up where backups are stored'}</p>
                </div>
              </button>
              <button onclick={() => navigate('/jobs')} disabled={storage.length === 0} class="flex items-center gap-3 px-4 py-3 rounded-lg border transition-colors text-left {jobs.length > 0 ? 'border-success/30 bg-success/5' : storage.length > 0 ? 'border-vault/40 bg-vault/5 hover:bg-vault/10' : 'border-border bg-surface-3 opacity-50 cursor-not-allowed'}">
                <div class="w-7 h-7 rounded-full flex items-center justify-center text-xs font-bold shrink-0 {jobs.length > 0 ? 'bg-success text-on-status' : storage.length > 0 ? 'bg-vault text-on-vault' : 'bg-surface-4 text-text-muted'}">
                  {#if jobs.length > 0}<svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="3" d={ICONS.check}/></svg>{:else}2{/if}
                </div>
                <div>
                  <p class="text-sm font-medium {jobs.length > 0 ? 'text-success' : storage.length > 0 ? 'text-text' : 'text-text-dim'}">Create Backup Job</p>
                  <p class="text-xs {jobs.length > 0 ? 'text-success' : 'text-text-dim'}">{jobs.length > 0 ? `${jobs.length} job${jobs.length !== 1 ? 's' : ''} configured` : 'Choose what to back up and when'}</p>
                </div>
              </button>
              <div class="flex items-center gap-3 px-4 py-3 rounded-lg border transition-colors text-left {jobs.length > 0 && storage.length > 0 ? 'border-vault/40 bg-vault/5' : 'border-border bg-surface-3'}">
                <div class="w-7 h-7 rounded-full flex items-center justify-center text-xs font-bold shrink-0 {jobs.length > 0 && storage.length > 0 ? 'bg-vault text-on-vault' : 'bg-surface-4 text-text-muted'}">3</div>
                <div>
                  <p class="text-sm font-medium {jobs.length > 0 && storage.length > 0 ? 'text-text' : 'text-text-dim'}">Run Backups</p>
                  <p class="text-xs text-text-dim">Jobs run on schedule or on demand</p>
                </div>
              </div>
            </div>
          </div>
        </div>
      </div>
    {:else if showSetupChecklist}
      <SetupChecklist checklist={setupChecklist} onchange={onSetupChecklistHidden} />
    {/if}

    <!-- Edit-mode banner -->
    {#if layout.editMode}
      <div class="flex items-center gap-2.5 bg-info/10 border border-info/30 rounded-xl px-4 py-3 mb-4 text-sm text-info">
        <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M4 8h16M4 8a2 2 0 01-2-2V5a2 2 0 012-2h16a2 2 0 012 2v1a2 2 0 01-2 2M4 8v10a2 2 0 002 2h12a2 2 0 002-2V8M9 12h6"/></svg>
        <span><strong>Customize mode.</strong> Drag a tile by its handle to reorder (or use ↑ ↓) · remove with × · add more from the panel.</span>
      </div>
    {/if}

    {#if layout.order.length === 0 && !layout.editMode}
      <p class="text-sm text-text-muted text-center py-8">The Dashboard has no tiles. Use Customize to add some.</p>
    {/if}

    <!-- Tile grid + add-tiles panel -->
    <div class="dash-layout-row flex gap-4 items-start">
      <div use:watchTileContent class="dash-tile-grid flex-1 min-w-0 {layout.editMode ? 'is-edit' : ''}" role="list">
        {#each visibleTiles as t (t.id)}
          <div
            role="listitem"
            class="dash-tile relative min-w-0 {dragActive && dragIdx === t.idx ? 'is-dragging' : ''} {dragActive && overIdx === t.idx && dragIdx !== t.idx ? 'is-dragover' : ''}"
            style="--w:{t.span}; --col:{tilePos[t.id]?.col ?? 'auto'}; --row:{tilePos[t.id]?.row ?? 'auto'}; --span:{tilePos[t.id]?.span ?? 1};"
            data-span={t.span}
            data-tile={t.id}
            data-idx={t.idx}
            use:registerTile={t.id}
          >
            {#if layout.editMode}
              <!-- Mouse can drag anywhere on the tile; this overlay also blocks
                   the tile's own click actions while customizing. (Touch scrolls
                   here and drags from the handle below instead.) -->
              <div class="absolute inset-0 z-[1] rounded-xl" style="cursor: grab;" onpointerdown={(e) => tilePointerDown(e, t.idx, false)} aria-hidden="true"></div>
              <!-- The label keeps its full name: when the tile is narrow the controls
                   wrap to a second line instead of squeezing it to a letter (#715). -->
              <div class="relative z-[2] flex flex-wrap items-center gap-x-2 gap-y-1 mb-1.5 px-1">
                <div class="flex flex-1 items-center gap-2 min-w-[7rem] cursor-grab py-1 -my-1 touch-none" style="touch-action: none;" onpointerdown={(e) => tilePointerDown(e, t.idx, true)} aria-hidden="true" title="Drag to reorder">
                  <svg aria-hidden="true" class="w-4 h-4 text-text-dim shrink-0" fill="currentColor" viewBox="0 0 24 24"><circle cx="8" cy="6" r="1.4"/><circle cx="8" cy="12" r="1.4"/><circle cx="8" cy="18" r="1.4"/><circle cx="16" cy="6" r="1.4"/><circle cx="16" cy="12" r="1.4"/><circle cx="16" cy="18" r="1.4"/></svg>
                  <span class="text-2xs font-medium text-text-muted break-words" data-tile-label>{t.name}</span>
                </div>
                <div class="ml-auto flex items-center gap-1 shrink-0">
                  <span class="resize-controls flex items-center gap-1">
                    <button onclick={() => layout.resize(t.id, t.span, -1, CATALOG[t.id].maxSpan ?? 12)} disabled={t.span <= SPAN_OPTIONS[0]} class="inline-flex items-center justify-center p-1 max-lg:min-h-11 max-lg:min-w-11 rounded text-text-muted hover:text-text hover:bg-surface-3 disabled:opacity-30 disabled:cursor-not-allowed" aria-label="Make {t.name} narrower" title="Narrower">
                      <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2"><path stroke-linecap="round" stroke-linejoin="round" d={ICONS.chevronLeft}/></svg>
                    </button>
                    <button onclick={() => layout.resize(t.id, t.span, 1, CATALOG[t.id].maxSpan ?? 12)} disabled={t.span >= Math.min(SPAN_OPTIONS[SPAN_OPTIONS.length - 1], CATALOG[t.id].maxSpan ?? 12)} class="inline-flex items-center justify-center p-1 max-lg:min-h-11 max-lg:min-w-11 rounded text-text-muted hover:text-text hover:bg-surface-3 disabled:opacity-30 disabled:cursor-not-allowed" aria-label="Make {t.name} wider" title="Wider">
                      <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2"><path stroke-linecap="round" stroke-linejoin="round" d={ICONS.chevronRight}/></svg>
                    </button>
                    <span class="w-px h-4 bg-border mx-0.5"></span>
                  </span>
                  <button onclick={() => layout.moveBy(t.id, -1)} disabled={t.idx === 0} class="inline-flex items-center justify-center p-1 max-lg:min-h-11 max-lg:min-w-11 rounded text-text-muted hover:text-text hover:bg-surface-3 disabled:opacity-30 disabled:cursor-not-allowed" aria-label="Move {t.name} up" title="Move up">
                    <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2"><path stroke-linecap="round" stroke-linejoin="round" d={ICONS.chevronUp}/></svg>
                  </button>
                  <button onclick={() => layout.moveBy(t.id, 1)} disabled={t.idx === layout.order.length - 1} class="inline-flex items-center justify-center p-1 max-lg:min-h-11 max-lg:min-w-11 rounded text-text-muted hover:text-text hover:bg-surface-3 disabled:opacity-30 disabled:cursor-not-allowed" aria-label="Move {t.name} down" title="Move down">
                    <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2"><path stroke-linecap="round" stroke-linejoin="round" d={ICONS.chevronDown}/></svg>
                  </button>
                  <button onclick={() => layout.remove(t.id)} class="inline-flex items-center justify-center p-1 max-lg:min-h-11 max-lg:min-w-11 rounded text-danger hover:bg-danger/10" aria-label="Remove {t.name}" title="Remove tile">
                    <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2"><path stroke-linecap="round" stroke-linejoin="round" d={ICONS.close}/></svg>
                  </button>
                </div>
              </div>
            {/if}
            <!-- Inert while customizing: the toolbar owns the keyboard here, so Tab
                 can't reach a link or control the overlay blocks for the mouse. -->
            <div class="dash-tile-body" inert={layout.editMode}>{@render tileBody(t.id)}</div>
          </div>
        {/each}
      </div>

      {#if layout.editMode}
        <aside aria-label="Add tiles" class="dash-addpanel shrink-0 bg-surface-2 border border-border rounded-xl p-4">
          <div class="text-sm font-bold text-text">Add tiles</div>
          <div class="text-xs text-text-muted mb-3">Click to add to your dashboard</div>
          <div class="dash-cat-list flex flex-col gap-2">
            {#each catalogList as c (c.id)}
              <button onclick={() => layout.add(c.id)} disabled={c.shown}
                class="flex items-center justify-between gap-2 w-full px-3 py-2 rounded-lg border text-left transition-colors {c.shown ? 'border-border bg-surface-3 cursor-default' : 'border-border bg-surface hover:border-vault/40'}">
                <div class="flex items-center gap-2.5 min-w-0">
                  <span class="w-7 h-7 rounded-lg bg-vault/10 text-vault-text flex items-center justify-center shrink-0">
                    <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="1.8"><path stroke-linecap="round" stroke-linejoin="round" d={c.icon}/></svg>
                  </span>
                  <span class="text-xs font-medium text-text truncate">{c.name}</span>
                </div>
                <span class="shrink-0 text-2xs font-semibold px-2 py-0.5 rounded-full {c.shown ? 'bg-success/15 text-success' : 'bg-vault/15 text-vault-text'}">{c.shown ? 'Added' : '+ Add'}</span>
              </button>
            {/each}
          </div>
        </aside>
      {/if}
    </div>
  {/if}
</div>
</PullToRefresh>

<style>
  :global(.dash-tile-grid) {
    display: grid;
    grid-template-columns: repeat(12, minmax(0, 1fr));
    grid-auto-rows: 4px;  /* fine row unit — tiles span a measured number of them */
    column-gap: calc(var(--spacing) * 3);
    row-gap: 0;           /* the vertical gap (spacing 3) is folded into each tile's row span */
    align-content: start;
    align-items: stretch; /* a tile fills its packed rows, so a short tile meets the one below */
  }
  /* compact() measures natural heights in this state, so a stretch never loops. */
  :global(.dash-tile-grid.is-measuring > .dash-tile) { align-self: start; }
  /* Position comes from the compaction pass (--col/--row/--span); before it runs
     (and on the server) tiles auto-flow at their column width. */
  :global(.dash-tile) {
    grid-column: var(--col, auto) / span var(--w, 1);
    grid-row: var(--row, auto) / span var(--span, 1);
    display: flex;
    flex-direction: column;
    padding-bottom: calc(var(--spacing) * 3); /* the vertical gap, inside the tile's row span */
  }
  :global(.dash-tile-body) { flex: 1 1 auto; display: flex; flex-direction: column; }
  :global(.dash-tile-body > :only-child) { flex: 1 1 auto; }
  /* A block tile let its last child's bottom margin collapse away; a flex one keeps it. */
  :global(.dash-tile-body > :last-child) { margin-bottom: 0; }
  :global(.dash-tile.is-dragging) { opacity: 0.4; }
  .prot-item-grid { grid-template-columns: repeat(auto-fill, minmax(min(100%, 15rem), 1fr)); }
  :global(.dash-tile.is-dragover) { outline: 2px solid var(--color-info); outline-offset: 2px; border-radius: 14px; }
  :global(.dash-tile-grid.is-edit .dash-tile) { cursor: grab; }

  /* Tablet: stack the add-tiles panel under the grid. */
  @media (max-width: 1024px) {
    :global(.dash-layout-row) { flex-direction: column; }
    :global(.dash-addpanel) { width: 100%; }
    :global(.dash-cat-list) { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); }
  }

  /* Phone: drop compaction, stack in normal flow — 2-up small tiles, panels
     full width. Explicit positions are cleared by compact() below 720px; these
     rules override the var-driven grid placement regardless. */
  @media (max-width: 720px) {
    :global(.dash-tile-grid) { grid-template-columns: repeat(2, minmax(0, 1fr)); grid-auto-rows: auto; column-gap: calc(var(--spacing) * 2.5); row-gap: calc(var(--spacing) * 2.5); align-items: start; }
    :global(.dash-tile-grid > .dash-tile) { grid-column: span 2 !important; grid-row: auto !important; padding-bottom: 0; }
    :global(.dash-tile-grid > .dash-tile[data-span="3"]),
    :global(.dash-tile-grid > .dash-tile[data-span="4"]) { grid-column: span 1 !important; }
    :global(.dash-cat-list) { grid-template-columns: minmax(0, 1fr); }
    /* Below 720px the grid is forced to 1–2 columns, so a tile's stored span
       can't visibly change — hide the resize arrows (reorder + remove stay). */
    :global(.resize-controls) { display: none; }
  }

  /* Very small phones only: single column. Above this (e.g. 375/390px) small
     KPI tiles stay 2-up for a denser, ops-dashboard feel. */
  @media (max-width: 359px) {
    :global(.dash-tile-grid) { grid-template-columns: minmax(0, 1fr); }
    :global(.dash-tile-grid > .dash-tile) { grid-column: span 1 !important; grid-row: auto !important; }
  }
</style>
