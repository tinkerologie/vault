<script>
  import { onMount, tick } from 'svelte'
  import { canApproveRestoreRequest } from '../lib/runtime-config.js'
  import { failedRestoreItemNames, gatherRestorableItems } from '../lib/restore-wizard-state.js'
  import { createStepFocus } from '../lib/dialog.js'
  import { SvelteMap, SvelteSet } from 'svelte/reactivity'
  import { api } from '../lib/api.js'
  import { copyText } from '../lib/clipboard.js'
  import { onWsMessage } from '../lib/ws.svelte.js'
  import { getProgress, restoreFromStatus } from '../lib/progress.svelte.js'
  import { matchesJobId, outcomeFromCompletion, outcomeFromRun, shouldClearOnSnapshot, waitForRestoreOutcome } from '../lib/restore-sync.js'
  import { getPointCoverage, assignItemsToChosenPoints, getItemImageInfo, getPointContainerImageInfo } from '../lib/restore-plan.js'
  import {
    resolveRestorePointDestId,
    resolveRestorePointDestName,
    isPrimaryRestorePoint,
    sortRestorePointsForDisplay,
    collectRestorePointDestinations,
  } from '../lib/multi-dest.js'
  import { jobItemSignatures, reconcileJobState, unitNeedsDestination, pointKey, pickerMatchesPoint, itemsAreDeduplicated, pointEncryption, repositoryLockAfter } from '../lib/restore-wizard-state.js'
  import { formatDate, formatTime, formatBytes, relTime, itemDisplayLabel, itemTypeIcon, itemTypeColor, itemTypeLabel, itemTypeSingularLabel, effectiveItemType, commonItemType, isFlashItem } from '../lib/utils.js'
  import { createFileTreeModel } from '../lib/file-tree-model.js'
  import PathBrowser from './PathBrowser.svelte'
  import ItemProgress from './ItemProgress.svelte'
  import Spinner from './Spinner.svelte'
  import RestorePointTimeline from './RestorePointTimeline.svelte'
  import Tooltip from './Tooltip.svelte'
  import InlineNotice from './InlineNotice.svelte'
  import ConfirmDialog from './ConfirmDialog.svelte'
  import { restoreAnywaySummary } from '../lib/risky-actions.js'
  import { restoreTargetFor, clearingRestoreSummary, PASSPHRASE_FOR_PATHS } from '../lib/restore-confirm.js'
  import { restorePointsLinkFor } from '../lib/jobForm.js'
  import FileTree from './FileTree.svelte'
  import PasswordInput from './PasswordInput.svelte'
  import InlineSpinner from './InlineSpinner.svelte'
  import { ICONS, ITEM_TYPE_ICONS } from '../lib/icons.js'
  import ItemIcon from './ItemIcon.svelte'
  import FlashRestorePanel from './FlashRestorePanel.svelte'
  import { flashScopeOfPoint } from '../lib/flash.js'
  import { pointSupports } from '../lib/supports.js'
  import { DrillTracker } from '../lib/drill-tracker.svelte.js'

  let { jobs = [], onrestore = () => {}, initialJobId = null, initialType = null, initialName = null, onmount = null } = $props()

  let step = $state(1)
  // Step names and headings are the same words, and "restore point" is the one term for a version (#705).
  const STEP_HEADINGS = { 1: 'Choose what to restore', 2: 'Choose a restore point', 3: 'Set restore options' }
  let wizardRoot = $state(null)
  const trackStep = createStepFocus()
  $effect(() => trackStep(step, () => wizardRoot))
  let selectedItems = $state(new SvelteMap()) // key: "type:name", value: item object
  let autoSelectApplied = false // deep-link auto-select is one-time per mount

  // Chosen restore points per job (key: jobId -> point object)
  let chosenPoints = $state(new SvelteMap())
  // Track restore point fetch status per job (key: jobId -> { jobId, jobName, loading, error, points })
  let jobPointsStatus = $state(new SvelteMap())

  let loading = $state(false)
  let allItems = $state([])
  let storageList = $state([])
  let restorePoints = $state([])
  let destinationFilter = $state(0) // 0 = all destinations, else storage_dest_id
  let typeFilter = $state('all')
  // Restore Drill badges and actions on the Restore Points list (#793).
  const drills = new DrillTracker()

  // Per-unit settings keyed by job ID.
  let unitSettings = $state(new SvelteMap())
  // The selected item set of each job when its restore point was chosen, so
  // going back keeps the state of every job whose items did not change (#702).
  const recordedSignatures = new SvelteMap()
  // Says what the wizard reset, and why, after a change (#702).
  let stateNotice = $state('')
  let preflightRequestSeq = 0

  const DEFAULT_UNIT_SETTINGS = Object.freeze({
    restoreDestination: '',
    showDestOverride: false,
    // Off by default: clearing deletes files that are not in the backup (#925).
    cleanDestination: false,
    allowHostPrivileges: false,
    allowUnpinnedImage: false,
    acknowledgeContainerRemap: false,
    passphrase: '',
    // The passphrase as last entered: set when the field loses focus, on Enter
    // or when the checks run, never while typing (#926). The write-targets
    // lookup sends it, and the checks run again when it changes (#1013).
    committedPassphrase: '',
    // Flash Drive Backups (#797): startArray="no" in the extracted disk.cfg.
    disableAutostart: true,
    preflightResult: null,
    preflightRequestId: 0,
    preflightSig: '',
    // Whether the Deduplicated Destination is locked, from the last checks (#1013).
    repositoryLock: '',
    // The exact container and VM host paths (#716), fetched on entering
    // step 3 and whenever the request scope changes (#926):
    // { requestId, key, status: 'loading' | 'done' | 'failed', items }.
    writeTargets: null,
  })

  function getUnitSettings(jobId) {
    return unitSettings.get(jobId) || DEFAULT_UNIT_SETTINGS
  }

  function updateUnitSetting(jobId, patch) {
    const cur = unitSettings.get(jobId) || DEFAULT_UNIT_SETTINGS
    unitSettings.set(jobId, { ...cur, ...patch })
  }

  // Restore progress and live logs
  const progress = getProgress()
  let restoring = $state(false)
  let restoringJobId = $state(null)
  let restoreOutcome = $state(null)
  let restoreLogs = $state([])
  let restoreLogsRunId = $state(null)
  let selectedLogUnitJobId = $state(null)
  let logContainerEl = $state(null)

  // Track unit runs: jobId -> { jobId, jobName, state, runId, done, total, failed, error, sizeBytes }
  let unitRuns = $state(new SvelteMap())
  let restoreGeneration = 0
  let destroyed = false
  let adoptedRunId = $state(null)
  let pendingAdoptedRun = null
  const outcomeLookups = new SvelteSet()

  function unitIsPending(unit) {
    return unit?.state === 'queued' || unit?.state === 'running'
  }

  let isRestoreRunning = $derived(
    restoring ||
    Array.from(unitRuns.values()).some(unitIsPending) ||
    (progress.running && progress.activeRun?.run_type === 'restore' &&
      (!restoringJobId || progress.activeRun.job_id === restoringJobId ||
       Array.from(unitRuns.values()).some(u => u.jobId === progress.activeRun.job_id || (u.runId && u.runId === progress.activeRun.run_id))))
  )

  function scrollToLogBottom() {
    if (logContainerEl) {
      setTimeout(() => {
        if (logContainerEl) {
          logContainerEl.scrollTop = logContainerEl.scrollHeight
        }
      }, 50)
    }
  }

  // The Unraid time format, as the rest of the interface shows it (#928).
  function timeOnly(ts) {
    return formatTime(ts, { seconds: true })
  }

  function resetWizard() {
    clearFilterTimers()
    restoreGeneration += 1
    adoptedRunId = null
    pendingAdoptedRun = null
    restoringJobId = null
    step = 1
    selectedItems.clear()
    chosenPoints.clear()
    jobPointsStatus.clear()
    unitSettings.clear()
    recordedSignatures.clear()
    stateNotice = ''
    stoppingRunId = null
    stopError = ''
    retryError = ''
    picker.clear()
    unitRuns.clear()
    restorePoints = []
    restoreOutcome = null
    restoreLogs = []
    restoreLogsRunId = null
    selectedLogUnitJobId = null
    mountedSession = null
    mountError = null
  }

  function checkAllUnitsFinished() {
    const entries = Array.from(unitRuns.values())
    if (entries.length === 0) return
    const anyActive = entries.some(unitIsPending)
    if (anyActive) return

    restoring = false
    const anySuccess = entries.some(u => u.state === 'completed' || (u.state === 'partial' && u.done > 0))
    const anyFailure = entries.some(u => u.state !== 'completed')
    const anyCancelled = entries.some(u => u.state === 'cancelled')

    const totalDone = entries.reduce((s, u) => s + (u.done || 0), 0)
    const totalItems = entries.reduce((s, u) => s + (u.total || 0), 0)
    const totalFailed = entries.reduce((s, u) => {
      if (u.state === 'completed') return s
      return s + (u.failed ?? u.total ?? 0)
    }, 0)
    const totalSize = entries.reduce((s, u) => s + (u.sizeBytes || 0), 0)

    let finalStatus = 'completed'
    if (anyCancelled) {
      finalStatus = 'cancelled'
    } else if (!anySuccess) {
      finalStatus = 'failed'
    } else if (anyFailure) {
      finalStatus = 'partial'
    }

    restoreOutcome = {
      status: finalStatus,
      done: totalDone,
      total: totalItems,
      failed: totalFailed,
      sizeBytes: totalSize,
    }
  }

  function setUnitOutcome(unit, runId, outcome) {
    unitRuns.set(unit.jobId, {
      ...unit,
      runId: runId ?? unit.runId,
      state: outcome.status,
      done: outcome.done,
      failed: outcome.failed,
      total: outcome.total,
      sizeBytes: outcome.bytes,
    })
    checkAllUnitsFinished()
  }

  async function resolveRunOutcome(expected, adopted = false) {
    const { jobId, runId } = expected
    const generation = restoreGeneration
    const key = `${generation}:run:${runId}`
    if (outcomeLookups.has(key)) return
    outcomeLookups.add(key)
    const isCurrent = () => {
      if (destroyed || generation !== restoreGeneration) return false
      if (adopted) return pendingAdoptedRun === expected && unitRuns.size === 0
      const current = unitRuns.get(jobId)
      return unitIsPending(current) && matchesJobId(current.runId, runId)
    }
    try {
      const outcome = await waitForRestoreOutcome(api.getRun, expected, isCurrent)
      if (!outcome || !isCurrent()) return
      if (adopted) {
        pendingAdoptedRun = null
        restoreOutcome = { ...outcome, sizeBytes: outcome.bytes }
      } else {
        setUnitOutcome(unitRuns.get(jobId), runId, outcome)
      }
    } finally {
      outcomeLookups.delete(key)
    }
  }

  async function reconcileUnitOutcome(unit) {
    if (unit.runId != null) {
      await resolveRunOutcome(unit)
      return
    }
    const generation = restoreGeneration
    const key = `${generation}:job:${unit.jobId}`
    if (outcomeLookups.has(key)) return
    outcomeLookups.add(key)
    try {
      const runs = await api.getJobHistory(unit.jobId, 5)
      if (destroyed || generation !== restoreGeneration || !Array.isArray(runs)) return
      const current = unitRuns.get(unit.jobId)
      if (!unitIsPending(current) || current.runId != null) return
      const matching = runs.find(r => r.run_type === 'restore' && (!unit.submittedAt || new Date(r.started_at).getTime() >= unit.submittedAt - 10000))
      const outcome = outcomeFromRun(matching, { jobId: unit.jobId, runId: matching?.id })
      if (outcome) setUnitOutcome(current, matching.id, outcome)
    } catch {
      // A later poll can find the run by its exact ID once one is known.
    } finally {
      outcomeLookups.delete(key)
    }
  }

  function completeRestoreRun(msg) {
    const { job_id: jobId, run_id: runId } = msg
    const units = Array.from(unitRuns.values())
    const unit = units.find(u => runId != null && matchesJobId(u.runId, runId) && matchesJobId(u.jobId, jobId)) ??
      units.find(u => jobId != null && u.runId == null && matchesJobId(u.jobId, jobId))
    if (unit) {
      if (!unitIsPending(unit)) return
      const outcome = outcomeFromCompletion(msg, unit.total)
      if (outcome) {
        setUnitOutcome(unit, runId, outcome)
      } else if (runId != null) {
        if (unit.runId == null) unitRuns.set(unit.jobId, { ...unit, runId, state: 'running' })
        void resolveRunOutcome({ jobId: unit.jobId, runId })
      }
    } else if (unitRuns.size === 0 && matchesJobId(jobId, restoringJobId) &&
      (adoptedRunId == null || (runId != null && matchesJobId(runId, adoptedRunId)))) {
      restoring = false
      const outcome = outcomeFromCompletion(msg)
      if (outcome) {
        pendingAdoptedRun = null
        restoreOutcome = { ...outcome, sizeBytes: outcome.bytes }
      } else if (runId != null && jobId != null && !pendingAdoptedRun) {
        adoptedRunId = runId
        pendingAdoptedRun = { jobId, runId }
        void resolveRunOutcome(pendingAdoptedRun, true)
      }
    }
  }

  async function reconcileRestoring() {
    const generation = restoreGeneration
    try {
      const status = await api.getRunnerStatus()
      if (destroyed || generation !== restoreGeneration || adoptedRunId != null) return
      restoreFromStatus(status)
      const submittedJobIds = new Set(Array.from(unitRuns.keys()))
      if (status?.active && status.run_type === 'restore') {
        if (submittedJobIds.size === 0 || submittedJobIds.has(status.job_id)) {
          restoring = true
          restoringJobId = status.job_id
          const runEntry = unitRuns.get(status.job_id)
          if (runEntry) {
            unitRuns.set(status.job_id, {
              ...runEntry,
              state: 'running',
              runId: status.run_id || runEntry.runId,
            })
          } else {
            adoptedRunId = status.run_id ?? null
          }
          if (status.run_id && status.run_id !== restoreLogsRunId) {
            restoreLogsRunId = status.run_id
            api.getRunLogs(status.run_id, { limit: 500, tail: true }).then(res => {
              if (res?.entries) {
                restoreLogs = res.entries
                scrollToLogBottom()
              }
            }).catch(() => {})
          }
        }
      } else if (restoring && shouldClearOnSnapshot(status, submittedJobIds.size > 0 ? submittedJobIds : restoringJobId)) {
        restoring = false
      }
    } catch {
      // Leaves state unchanged on any API error
    }
  }

  // Pre-flight checks per unit
  function unitItemNames(unit) {
    return Array.from(new Set(unit.items.map(item => item.name)))
  }

  function unitItemTypes(unit) {
    const map = {}
    for (const item of unit.items) {
      const t = item.type === 'flash' ? 'folder' : (item.type || item.item_type)
      if (t) map[item.name] = t
    }
    return map
  }

  function getUnitRestoreSig(unit) {
    const s = getUnitSettings(unit.jobId)
    return JSON.stringify({
      r: unit?.point?.id ?? null,
      items: unit.items.map(item => `${item.type}:${item.name}`).sort(),
      p: s.passphrase,
      o: s.showDestOverride,
      d: s.showDestOverride ? s.restoreDestination : '',
    })
  }

  function isUnitPreflightFresh(unit) {
    const s = getUnitSettings(unit.jobId)
    return s.preflightResult != null && s.preflightSig === getUnitRestoreSig(unit)
  }

  function isUnitPreflightRunning(unit) {
    const s = getUnitSettings(unit.jobId)
    return s.preflightRequestId !== 0 && s.preflightSig === getUnitRestoreSig(unit)
  }

  // The scope the pre-flight, the write-targets lookup and the restore
  // request all send, so the paths shown are the paths the restore writes.
  function unitScopePayload(unit) {
    const s = getUnitSettings(unit.jobId)
    const payload = { items: unitItemNames(unit), item_types: unitItemTypes(unit) }
    if (s.showDestOverride && s.restoreDestination.trim()) payload.destination = s.restoreDestination.trim()
    if (s.passphrase) payload.passphrase = s.passphrase
    return payload
  }

  // Several items restored to one custom location each get a folder there,
  // which only the server names (#1037).
  function unitSharesLocation(unit) {
    const s = getUnitSettings(unit.jobId)
    return s.showDestOverride && !!s.restoreDestination.trim() && unitItemNames(unit).length > 1
  }

  function unitHasServerPaths(unit) {
    return unitSharesLocation(unit) || unit.items.some(item => item.type === 'container' || item.type === 'vm')
  }

  // Encrypted classic items cannot be restored without the passphrase. For
  // deduplicated items the pre-flight checks decide (#1013).
  function unitRequiresPassphrase(unit) {
    if (itemsAreDeduplicated(unit.point, unitItemNames(unit))) return false
    return unit.point?.encryption === 'age' || getUnitSettings(unit.jobId).repositoryLock === 'passphrase'
  }

  function unitOffersPassphrase(unit) {
    const lock = getUnitSettings(unit.jobId).repositoryLock
    if (lock === 'no_recovery_copy') return unitRequiresPassphrase(unit)
    return lock === 'passphrase' || unit.point?.encryption === 'age' || unit.point?.encryption === 'unknown'
  }

  // An encrypted Restore Point needs the Backup Passphrase before its
  // container and VM configuration can be read (#926).
  function unitNeedsPassphraseForPaths(unit) {
    return unitRequiresPassphrase(unit) && !getUnitSettings(unit.jobId).committedPassphrase
  }

  // Lets the write-targets lookup send the passphrase as typed so far.
  function commitPassphrase(jobId) {
    const s = getUnitSettings(jobId)
    if (s.committedPassphrase !== s.passphrase) updateUnitSetting(jobId, { committedPassphrase: s.passphrase })
  }

  // Leaving the field or pressing Enter runs checks that already ran again when
  // the passphrase changed. Typing never does: each check reads storage.
  function passphraseEntered(unit) {
    const s = getUnitSettings(unit.jobId)
    const changed = s.committedPassphrase !== s.passphrase
    commitPassphrase(unit.jobId)
    if (changed && s.preflightSig && (s.passphrase || !unitRequiresPassphrase(unit))) void runPreflight(unit)
  }

  // The write-targets request for a unit, or null when none is needed or
  // possible. `key` names the Restore Point and the exact body. It carries
  // the committed passphrase, so typing never sends a partial one.
  function writeTargetsRequest(unit) {
    if (!unit?.point || !unitHasServerPaths(unit) || (unitNeedsPassphraseForPaths(unit) && !unitSharesLocation(unit))) return null
    const payload = unitScopePayload(unit)
    delete payload.passphrase
    const committed = getUnitSettings(unit.jobId).committedPassphrase
    if (committed) payload.passphrase = committed
    return { payload, key: JSON.stringify([unit.point.id, payload]) }
  }

  // The unit's write targets when they answer its current request.
  function currentWriteTargets(unit) {
    const req = writeTargetsRequest(unit)
    const wt = getUnitSettings(unit.jobId).writeTargets
    return req && wt?.key === req.key ? wt : null
  }

  async function runPreflight(unit) {
    if (!unit?.point || isUnitPreflightRunning(unit)) return
    commitPassphrase(unit.jobId)
    const requestId = ++preflightRequestSeq
    updateUnitSetting(unit.jobId, {
      preflightRequestId: requestId,
      preflightResult: null,
      preflightSig: getUnitRestoreSig(unit),
    })
    const payload = unitScopePayload(unit)
    // A failed or missing path lookup is tried again beside the checks, never
    // awaited: a slow lookup must not hold up the checks.
    const wt = currentWriteTargets(unit)
    if (!wt || wt.status === 'failed') void loadWriteTargets(unit)
    let result
    try {
      result = await api.preflightRestore(unit.jobId, unit.point.id, payload)
    } catch (e) {
      result = { ok: false, checks: [{ id: 'error', label: 'Pre-flight could not run', status: 'fail', detail: e.message || 'request failed' }] }
    }
    if (!destroyed && unitSettings.get(unit.jobId)?.preflightRequestId === requestId) {
      const repositoryLock = repositoryLockAfter(result, getUnitSettings(unit.jobId).repositoryLock)
      updateUnitSetting(unit.jobId, { preflightResult: result, preflightRequestId: 0, repositoryLock })
    }
  }

  // Fetches the exact host paths a unit's restore writes (#716). A
  // failure only replaces them with the fallback sentence in step 3.
  async function loadWriteTargets(unit) {
    const req = writeTargetsRequest(unit)
    if (!req) return
    const { key, payload } = req
    const requestId = ++preflightRequestSeq
    updateUnitSetting(unit.jobId, { writeTargets: { requestId, key, status: 'loading', items: [] } })
    let next
    try {
      const res = await api.restoreWriteTargets(unit.jobId, unit.point.id, payload)
      next = { requestId, key, status: 'done', items: Array.isArray(res?.items) ? res.items : [] }
    } catch {
      next = { requestId, key, status: 'failed', items: [] }
    }
    if (!destroyed && unitSettings.get(unit.jobId)?.writeTargets?.requestId === requestId) {
      updateUnitSetting(unit.jobId, { writeTargets: next })
    }
  }

  // Step 3 reads the exact host paths on its own as soon as it opens, and
  // again when the restore location, Restore Point, items or committed
  // passphrase change (#926). Typing is debounced; the first lookup of a unit
  // is not.
  const WRITE_TARGETS_DEBOUNCE_MS = 400
  $effect(() => {
    if (step !== 3) return
    const pending = restoreUnits.filter(unit => {
      const req = writeTargetsRequest(unit)
      return req && getUnitSettings(unit.jobId).writeTargets?.key !== req.key
    })
    if (pending.length === 0) return
    const delay = pending.some(unit => getUnitSettings(unit.jobId).writeTargets) ? WRITE_TARGETS_DEBOUNCE_MS : 0
    const timer = setTimeout(() => {
      for (const unit of pending) void loadWriteTargets(unit)
    }, delay)
    return () => clearTimeout(timer)
  })

  async function runAllPreflights() {
    await Promise.all(restoreUnits.map(unit => runPreflight(unit)))
  }

  // Partial-restore file picker (Feature B + Issue #323).
  let picker = $state(new SvelteMap())

  function ensurePickerEntry(item) {
    const key = itemKey(item)
    if (!picker.has(key)) {
      picker.set(key, {
        contents: null,
        // A file-tree model (#703): selection, counts and expansion live in
        // it, and `rev` is bumped whenever it changes so the UI re-reads it.
        model: null,
        rev: 0,
        selectedCount: 0,
        totalFiles: 0,
        loading: false,
        error: '',
        errorStatus: 0,
        loadId: 0,
        searchInput: '',
        search: '',
        open: false,
      })
    }
    return picker.get(key)
  }

  function updateEntry(item, patch) {
    const key = itemKey(item)
    const cur = ensurePickerEntry(item)
    picker.set(key, { ...cur, ...patch })
  }

  function supportsFilePicker(type) {
    return type === 'container' || type === 'folder' || type === 'plugin'
  }

  // Open or close an item's file picker, loading its listing on first open.
  async function togglePickerOpen(item) {
    const cur = ensurePickerEntry(item)
    const willOpen = !cur.open
    updateEntry(item, { open: willOpen })
    if (willOpen && !cur.contents) await loadPickerContents(item)
  }

  // 404 (no index / incomplete chain / item missing) and 424 (encrypted index,
  // no passphrase) mean this point cannot be browsed. Anything else — a
  // timeout, network error or 5xx — is transient and worth a retry (#449).
  function isPickerUnavailable(entry) {
    return entry?.errorStatus === 404 || entry?.errorStatus === 424
  }

  // 410: the backup itself is gone, so restoring the whole item fails too (#1120).
  function isPickerGone(entry) {
    return entry?.errorStatus === 410
  }

  // Each load is tagged so a slow response that lands after the user changed
  // restore point (which clears or deletes the entry) is dropped instead of
  // filling the picker with the previous point's files.
  let pickerLoadSeq = 0

  async function loadPickerContents(item) {
    const key = itemKey(item)
    const cur = ensurePickerEntry(item)
    if (cur.loading) return
    const loadId = ++pickerLoadSeq
    updateEntry(item, { loading: true, error: '', errorStatus: 0, wholeItem: false, loadId })
    const isCurrent = () => picker.get(key)?.loadId === loadId
    try {
      const assignment = restorePlan.assignments.get(key)
      const point = assignment?.point
      if (!point) throw new Error('No restore point found for item')
      const contents = await api.getRestorePointContents(point.jobId, point.id, item.name)
      if (!isCurrent()) return
      const model = createFileTreeModel(contents?.files || [])
      updateEntry(item, { contents, model, totalFiles: model.totalLeaves, selectedCount: model.selectedCount(), loading: false, pointKey: pointKey(point) })
    } catch (e) {
      if (!isCurrent()) return
      updateEntry(item, { error: e?.message || 'failed to load file list', errorStatus: e?.status || 0, loading: false })
    }
  }

  // A file list loaded from one restore point must not follow the item to
  // another job's point: drop it when the item's assignment changes.
  $effect(() => {
    for (const [key, entry] of picker) {
      if (!entry?.model) continue
      const point = restorePlan.assignments.get(key)?.point
      if (!pickerMatchesPoint(entry, point)) picker.delete(key)
    }
  })

  // Re-reads the model after it changed, so counts and the tree update.
  function touchModel(item) {
    const entry = picker.get(itemKey(item))
    if (!entry?.model) return
    updateEntry(item, { rev: entry.rev + 1, selectedCount: entry.model.selectedCount() })
  }

  function selectAllFiles(item, value = true) {
    const entry = picker.get(itemKey(item))
    if (!entry?.model) return
    entry.model.setMatching(entry.search, value)
    touchModel(item)
  }

  function expandAllFolders(item, open = true) {
    const entry = picker.get(itemKey(item))
    if (!entry?.model) return
    if (open) entry.model.expandAll()
    else entry.model.collapseAll()
    touchModel(item)
  }

  // The filter applies after typing pauses, so each keystroke stays cheap (#703).
  const FILTER_DEBOUNCE_MS = 150
  const filterTimers = {}
  function clearFilterTimers() {
    for (const key of Object.keys(filterTimers)) {
      clearTimeout(filterTimers[key])
      delete filterTimers[key]
    }
  }
  function onFilterInput(item, value) {
    const key = itemKey(item)
    updateEntry(item, { searchInput: value })
    clearTimeout(filterTimers[key])
    filterTimers[key] = setTimeout(() => {
      delete filterTimers[key]
      if (picker.has(key)) updateEntry(item, { search: value })
    }, FILTER_DEBOUNCE_MS)
  }

  function switchLogUnit(unitRun) {
    selectedLogUnitJobId = unitRun.jobId
    if (unitRun.runId) {
      restoreLogsRunId = unitRun.runId
      api.getRunLogs(unitRun.runId, { limit: 500, tail: true }).then(res => {
        if (res?.entries) {
          restoreLogs = res.entries
          scrollToLogBottom()
        }
      }).catch(() => {})
    }
  }

  onMount(() => {
    reconcileRestoring()
    Promise.resolve(api.listStorage?.()).then((list) => {
      if (Array.isArray(list)) storageList = list
    }).catch(() => {})
    const unsub = onWsMessage((msg) => {
      if (drills.handle(msg)) return
      if (msg.type === 'job_run_started') {
        if (msg.run_type === 'restore') {
          const runEntry = unitRuns.get(msg.job_id)
          if (!runEntry && unitRuns.size === 0 && (!restoring || matchesJobId(msg.job_id, restoringJobId))) {
            restoring = true
            restoringJobId = msg.job_id
            adoptedRunId = msg.run_id ?? null
            pendingAdoptedRun = null
            restoreOutcome = null
            if (msg.run_id) {
              restoreLogsRunId = msg.run_id
              restoreLogs = []
            }
          } else if (runEntry) {
            restoring = true
            restoreOutcome = null
            unitRuns.set(msg.job_id, {
              ...runEntry,
              state: 'running',
              runId: msg.run_id ?? runEntry.runId,
              done: 0,
              failed: null,
              sizeBytes: 0,
              total: msg.items_total ?? runEntry.total,
            })
            const curSelected = selectedLogUnitJobId ? unitRuns.get(selectedLogUnitJobId) : null
            const curSelectedActive = curSelected && (curSelected.state === 'queued' || curSelected.state === 'running')
            if (!selectedLogUnitJobId || selectedLogUnitJobId === msg.job_id || !curSelectedActive) {
              selectedLogUnitJobId = msg.job_id
              restoreLogsRunId = msg.run_id
              restoreLogs = []
              if (msg.run_id) {
                api.getRunLogs(msg.run_id, { limit: 500, tail: true }).then(res => {
                  if (res?.entries) {
                    restoreLogs = res.entries
                    scrollToLogBottom()
                  }
                }).catch(() => {})
              }
            }
          }
        }
      } else if (msg.type === 'job_run_completed') {
        if (msg.run_type === 'restore') {
          completeRestoreRun(msg)

          if (restoreLogsRunId) {
            api.getRunLogs(restoreLogsRunId, { limit: 500, tail: true }).then(res => {
              if (res?.entries) {
                restoreLogs = res.entries
                scrollToLogBottom()
              }
            }).catch(() => {})
          }
        }
      } else if (msg.type === 'runner_status_snapshot') {
        const submittedJobIds = new Set(unitRuns.keys())
        if (shouldClearOnSnapshot(msg.status, submittedJobIds.size > 0 ? submittedJobIds : restoringJobId)) {
          if (unitRuns.size === 0) {
            restoring = false
          } else {
            for (const unit of unitRuns.values()) {
              if (unitIsPending(unit)) void reconcileUnitOutcome(unit)
            }
          }
        }
      } else if (msg.type === 'run_log' && msg.entry) {
        if (restoreLogsRunId && msg.entry.run_id === restoreLogsRunId) {
          if (!restoreLogs.some(e => e.id === msg.entry.id)) {
            restoreLogs = [...restoreLogs, msg.entry]
            scrollToLogBottom()
          }
        }
      }
    })
    return () => {
      destroyed = true
      clearFilterTimers()
      unsub()
    }
  })

  $effect(() => {
    const run = progress.activeRun
    if (run && run.run_type === 'restore' && run.run_id && run.run_id !== restoreLogsRunId) {
      const submittedJobIds = new Set(Array.from(unitRuns.keys()))
      const curSelected = selectedLogUnitJobId ? unitRuns.get(selectedLogUnitJobId) : null
      const curSelectedActive = curSelected && (curSelected.state === 'queued' || curSelected.state === 'running')
      if (
        (submittedJobIds.size === 0 || submittedJobIds.has(run.job_id)) &&
        (!selectedLogUnitJobId || selectedLogUnitJobId === run.job_id || !curSelectedActive)
      ) {
        selectedLogUnitJobId = run.job_id
        restoreLogsRunId = run.run_id
        api.getRunLogs(run.run_id, { limit: 500, tail: true }).then(res => {
          if (res?.entries) {
            restoreLogs = res.entries
            scrollToLogBottom()
          }
        }).catch(() => {})
      }
    }
  })

  function itemKey(item) {
    return `${effectiveItemType(item)}:${itemDisplayLabel(item)}`
  }

  // Gather all backed-up items across all jobs
  $effect(() => {
    gatherItems()
  })

  function gatherItems() {
    loading = true
    try {
      // Includes items only retained restore points still hold (#669).
      allItems = gatherRestorableItems(jobs)
      if (!autoSelectApplied && jobs.length > 0) {
        autoSelectApplied = true
        if (initialJobId) {
          const jid = Number(initialJobId)
          for (const item of allItems) {
            if (item.jobs.some(j => j.id === jid)) {
              selectedItems.set(itemKey(item), item)
            }
          }
        }
        if (initialType && initialName && selectedItems.size === 0) {
          const item = allItems.find(i =>
            `${i.type}:${i.name}` === `${initialType}:${initialName}` ||
            itemKey(i) === `${initialType}:${initialName}` ||
            (initialType === 'folder' && i.type === 'flash' && i.name === initialName)
          )
          if (item) selectedItems.set(itemKey(item), item)
        }
      }
    } catch { /* ignore */ } finally {
      loading = false
    }
  }

  let searchQuery = $state('')
  let sortBy = $state('alpha-asc')

  let filteredItems = $derived.by(() => {
    let items = typeFilter === 'all' ? allItems : allItems.filter(i => i.type === typeFilter)
    if (searchQuery.trim()) {
      const q = searchQuery.trim().toLowerCase()
      items = items.filter(i => {
        const label = itemDisplayLabel(i).toLowerCase()
        const name = (i.name || '').toLowerCase()
        const type = (i.type || '').toLowerCase()
        const jobNames = i.jobs.map(j => j.name || '').join(' ').toLowerCase()
        return label.includes(q) || name.includes(q) || type.includes(q) || jobNames.includes(q)
      })
    }
    const sorted = [...items]
    switch (sortBy) {
      case 'alpha-desc':
        sorted.sort((a, b) => itemDisplayLabel(b).localeCompare(itemDisplayLabel(a), undefined, { sensitivity: 'base' }) || b.type.localeCompare(a.type))
        break
      case 'type':
        sorted.sort((a, b) => a.type.localeCompare(b.type) || itemDisplayLabel(a).localeCompare(itemDisplayLabel(b), undefined, { sensitivity: 'base' }))
        break
      case 'jobs':
        sorted.sort((a, b) => b.jobs.length - a.jobs.length || itemDisplayLabel(a).localeCompare(itemDisplayLabel(b), undefined, { sensitivity: 'base' }) || a.type.localeCompare(b.type))
        break
      case 'alpha-asc':
      default:
        sorted.sort((a, b) => itemDisplayLabel(a).localeCompare(itemDisplayLabel(b), undefined, { sensitivity: 'base' }) || a.type.localeCompare(b.type))
        break
    }
    return sorted
  })

  let typeOptions = $derived.by(() => {
    const types = new Set(allItems.map(i => i.type))
    const canonicalOrder = ['all', 'container', 'vm', 'folder', 'flash', 'plugin', 'zfs']
    return canonicalOrder.filter(t => t === 'all' || types.has(t))
  })

  let selectedCount = $derived(selectedItems.size)
  let selectedItemsArray = $derived(Array.from(selectedItems.values()))

  let relevantJobs = $derived.by(() => {
    const map = new SvelteMap()
    for (const item of selectedItemsArray) {
      for (const j of (item.jobs || [])) {
        if (!map.has(j.id)) map.set(j.id, j)
      }
    }
    return Array.from(map.values())
  })

  let isMultiJob = $derived(relevantJobs.length > 1)
  let loadingPoints = $derived(Array.from(jobPointsStatus.values()).some(s => s.loading))

  let restorePlan = $derived(assignItemsToChosenPoints(selectedItemsArray, chosenPoints, itemKey))
  let restoreUnits = $derived(restorePlan.units)
  let planComplete = $derived(restorePlan.isComplete)

  // Backward compatibility alias for single unit
  let selectedPoint = $derived(restoreUnits[0]?.point ?? null)

  function toggleItem(item) {
    const key = itemKey(item)
    if (selectedItems.has(key)) {
      selectedItems.delete(key)
    } else {
      selectedItems.set(key, item)
    }
  }

  function isSelected(item) {
    return selectedItems.has(itemKey(item))
  }

  function selectAll() {
    for (const item of filteredItems) {
      selectedItems.set(itemKey(item), item)
    }
  }

  function clearSelection() {
    selectedItems.clear()
  }

  function updateRestorePointsList() {
    const all = []
    for (const status of jobPointsStatus.values()) {
      all.push(...status.points)
    }
    restorePoints = sortRestorePointsForDisplay(
      all.filter(p => getPointCoverage(p, selectedItemsArray).coverageCount > 0),
      jobs,
    )
    drills.load(relevantJobs.map(j => j.id))
  }

  let availableRestoreDestinations = $derived(
    collectRestorePointDestinations(restorePoints, storageList, jobs),
  )

  let filteredRestorePoints = $derived(
    destinationFilter === 0
      ? restorePoints
      : restorePoints.filter((p) => resolveRestorePointDestId(p, jobs) === destinationFilter),
  )

  $effect(() => {
    if (destinationFilter !== 0 && !availableRestoreDestinations.some((d) => d.id === destinationFilter)) {
      destinationFilter = 0
    }
  })

  async function retryJobFetch(jobId) {
    const cur = jobPointsStatus.get(jobId)
    if (!cur) return
    jobPointsStatus.set(jobId, { ...cur, loading: true, error: null })
    try {
      const job = jobs.find(j => j.id === jobId)
      const pts = (await api.getRestorePoints(jobId)) || []
      const enriched = enrichPoints(pts, job, jobId)
      jobPointsStatus.set(jobId, {
        ...cur,
        loading: false,
        error: null,
        points: enriched,
      })
    } catch (e) {
      jobPointsStatus.set(jobId, {
        ...cur,
        loading: false,
        error: e?.message || 'Failed to load restore points',
        points: [],
      })
    }
    updateRestorePointsList()
  }

  function jobNameFor(jobId) {
    return jobs.find(j => j.id === jobId)?.name || jobPointsStatus.get(jobId)?.jobName || `Job #${jobId}`
  }

  function listNames(names) {
    if (names.length <= 1) return names.join('')
    return `${names.slice(0, -1).join(', ')} and ${names[names.length - 1]}`
  }

  // Remember each chosen job's item set, so a later change can be detected.
  function recordChosenSignatures() {
    const signatures = jobItemSignatures(selectedItemsArray, itemKey)
    for (const jobId of chosenPoints.keys()) {
      if (signatures.has(jobId)) recordedSignatures.set(jobId, signatures.get(jobId))
    }
  }

  function enrichPoints(pts, job, jobId) {
    return pts.map((p) => ({
      ...p,
      jobName: job?.name || jobPointsStatus.get(jobId)?.jobName,
      jobId,
      encryption: pointEncryption(p, pts, job),
      storage_dest_id: p.storage_dest_id || job?.storage_dest_id || 0,
      isPrimaryDestination: isPrimaryRestorePoint(p, job),
    }))
  }

  async function proceedToStep2() {
    if (selectedItems.size === 0) return
    const { cleared, dropped, signatures } = reconcileJobState({ selected: selectedItemsArray, recorded: recordedSignatures, keyFn: itemKey })
    const clearedNames = []
    for (const jobId of [...cleared, ...dropped]) {
      if (cleared.includes(jobId) && (chosenPoints.has(jobId) || unitSettings.has(jobId))) clearedNames.push(jobNameFor(jobId))
      chosenPoints.delete(jobId)
      unitSettings.delete(jobId)
      recordedSignatures.delete(jobId)
    }
    for (const jobId of dropped) jobPointsStatus.delete(jobId)
    for (const key of Array.from(picker.keys())) {
      if (!selectedItems.has(key)) picker.delete(key)
    }
    for (const item of selectedItemsArray) {
      if (item.jobs.some(j => cleared.includes(j.id))) picker.delete(itemKey(item))
    }
    stateNotice = clearedNames.length > 0
      ? `The restore point and options for ${listNames(clearedNames)} were cleared because the items selected from ${clearedNames.length === 1 ? 'that job' : 'those jobs'} changed.`
      : ''
    step = 2

    const jobsMap = new SvelteMap()
    for (const item of selectedItemsArray) {
      for (const j of (item.jobs || [])) {
        if (signatures.has(j.id)) jobsMap.set(j.id, j)
      }
    }

    // Jobs whose points already loaded keep them; only new or failed ones fetch.
    const toFetch = Array.from(jobsMap.entries()).filter(([jobId]) => {
      const status = jobPointsStatus.get(jobId)
      return !status || status.error
    })
    for (const [jobId, job] of toFetch) {
      jobPointsStatus.set(jobId, {
        jobId,
        jobName: job.name || `Job #${jobId}`,
        loading: true,
        error: null,
        points: [],
      })
    }
    updateRestorePointsList()

    await Promise.all(toFetch.map(async ([jobId, job]) => {
      try {
        const pts = (await api.getRestorePoints(jobId)) || []
        jobPointsStatus.set(jobId, { jobId, jobName: job.name, loading: false, error: null, points: enrichPoints(pts, job, jobId) })
      } catch (err) {
        jobPointsStatus.set(jobId, { jobId, jobName: job.name, loading: false, error: err?.message || 'Failed to load restore points', points: [] })
      }
    }))
    updateRestorePointsList()
  }

  function goToStep3() {
    if (!planComplete) return
    recordChosenSignatures()
    step = 3
  }

  // A new restore point invalidates the job's file selection and checks; the
  // same point keeps them (#702).
  function resetJobForNewPoint(jobId) {
    let hadState = false
    for (const item of selectedItemsArray) {
      if (item.jobs.some(j => j.id === jobId) && picker.has(itemKey(item))) {
        hadState = hadState || !!picker.get(itemKey(item))?.contents
        picker.delete(itemKey(item))
      }
    }
    const s = unitSettings.get(jobId)
    if (s?.preflightResult || s?.preflightSig || s?.repositoryLock) {
      hadState = true
      updateUnitSetting(jobId, { preflightResult: null, preflightSig: '', preflightRequestId: 0, repositoryLock: '' })
    }
    stateNotice = hadState
      ? `Changing the restore point for ${jobNameFor(jobId)} reset its file selection and pre-flight checks.`
      : ''
  }

  function handlePointSelect(point) {
    const cov = getPointCoverage(point, selectedItemsArray)
    const prevPoint = chosenPoints.get(point.jobId)
    if (prevPoint && prevPoint.id !== point.id) resetJobForNewPoint(point.jobId)
    else if (!prevPoint) stateNotice = ''

    // Preserve immediate Step 3 navigation for fully covered single-job selection
    if (!isMultiJob && cov.coversAll) {
      chosenPoints.clear()
      chosenPoints.set(point.jobId, point)
      recordChosenSignatures()
      if (prevPoint?.id !== point.id) {
        mountedSession = null
        mountError = null
      }
      step = 3
      return
    }

    // Multi-job or partial coverage: record chosen point for this job
    if (prevPoint?.id !== point.id) {
      chosenPoints.set(point.jobId, point)
      recordChosenSignatures()
    }
  }

  function removeUncoveredItems() {
    for (const item of restorePlan.uncovered) {
      selectedItems.delete(itemKey(item))
      picker.delete(itemKey(item))
    }
    recordChosenSignatures()
    updateRestorePointsList()
  }

  let mounting = $state(false)
  let mountError = $state(null)
  let mountedSession = $state(null)

  let isDeduplicated = $derived.by(() => {
    const pt = restoreUnits[0]?.point
    if (!pt) return false
    if (pt.manifest_id) return true
    if (pt.metadata) {
      try {
        const meta = typeof pt.metadata === 'string' ? JSON.parse(pt.metadata) : pt.metadata
        if (meta?.item_manifests && Object.keys(meta.item_manifests).length > 0) return true
      } catch {
        // ignore parse errors
      }
    }
    return false
  })

  let mountCopy = $state('')
  async function copyMountPath() {
    mountCopy = await copyText(mountedSession.mount_path) ? 'copied' : 'failed'
  }

  async function doMount(unit) {
    const targetUnit = unit || restoreUnits[0]
    if (!targetUnit?.point) return
    const jobId = targetUnit.jobId
    const pointId = targetUnit.point.id

    mounting = true
    mountError = null
    mountCopy = ''
    try {
      const session = await api.mountRestorePoint(jobId, pointId)
      mountedSession = session
      if (onmount) {
        onmount(session)
      }
    } catch (err) {
      mountError = err.message
    } finally {
      mounting = false
    }
  }

  function parseMetadata(meta) {
    if (!meta) return {}
    try { return JSON.parse(meta) } catch { return {} }
  }

  function selectedRestoreSize(rp, items = selectedItemsArray) {
    const meta = parseMetadata(rp.metadata)
    const itemSizes = meta.item_sizes
    if (!itemSizes) return rp.size_bytes
    const selectedNames = new Set((items || []).map(i => i.name))
    let total = 0
    for (const [name, size] of Object.entries(itemSizes)) {
      if (selectedNames.has(name)) total += size
    }
    return total || rp.size_bytes
  }

  // Flash Drive Backups never go back onto the running boot drive (#797), so
  // a unit holding one must restore to a custom location.
  function unitFlashItems(unit) {
    return (unit?.items || []).filter(isFlashItem)
  }

  function unitMustChooseDestination(unit) {
    return unitNeedsDestination(unit) || unitFlashItems(unit).length > 0
  }

  // The one file picked in a Flash Drive item's file list, for a single-file
  // download, or null.
  function flashSelectedFile(unit, item) {
    const entry = picker.get(itemKey(item))
    if (!pickerMatchesPoint(entry, unit.point) || entry.selectedCount !== 1) return null
    const paths = entry.model.selectedPaths()
    return paths.length === 1 ? paths[0] : null
  }

  function unitHasPartialSelection(unit) {
    return unit.items.some(item => {
      const entry = picker.get(itemKey(item))
      return !!entry?.model && entry.selectedCount > 0 && entry.selectedCount < entry.totalFiles
    })
  }

  function unitHasEmptySelection(unit) {
    return unit.items.some(item => {
      const entry = picker.get(itemKey(item))
      return !!entry?.model && entry.totalFiles > 0 && entry.selectedCount === 0
    })
  }

  // An item whose file list is still loading or failed transiently would
  // submit without file_paths and restore in full. Block until the list
  // arrives or the user explicitly chooses the whole item (#449).
  function unitHasPendingFileList(unit) {
    return unit.items.some(item => {
      const entry = picker.get(itemKey(item))
      return entry?.loading || (entry?.error && !isPickerUnavailable(entry))
    })
  }

  // True when a restore unit is not ready to submit (empty or pending file
  // selection, broken chain, unacknowledged remap, missing passphrase).
  function isUnitBlocked(unit) {
    if (!unit) return true
    if (unit.items.length === 0 || unitHasEmptySelection(unit) || unitHasPendingFileList(unit)) return true
    if (unit.point?.chain_status === 'broken') return true
    const s = getUnitSettings(unit.jobId)
    const hasContainer = unit.items.some(i => i.type === 'container')
    if (hasContainer && s.showDestOverride && !s.acknowledgeContainerRemap) return true
    if (unitRequiresPassphrase(unit) && !s.passphrase) return true
    // A removed folder or ZFS item has no recorded original location (#669).
    if (unitMustChooseDestination(unit) && !(s.showDestOverride && s.restoreDestination.trim())) return true
    return false
  }

  let anyUnitBlocked = $derived(
    selectedItems.size === 0 ||
    restoreUnits.length === 0 ||
    restoreUnits.some(unit => isUnitBlocked(unit))
  )

  let allUnitsPreflightPassing = $derived(
    restoreUnits.length > 0 && restoreUnits.every(unit => {
      const s = getUnitSettings(unit.jobId)
      return s.preflightResult?.ok && isUnitPreflightFresh(unit)
    })
  )

  let anyUnitPreflightRunning = $derived(
    restoreUnits.some(isUnitPreflightRunning)
  )

  let allUnitsPreflightFresh = $derived(
    restoreUnits.length > 0 && restoreUnits.every(unit => isUnitPreflightFresh(unit))
  )

  let canStartRestore = $derived(
    !isRestoreRunning &&
    !anyUnitBlocked &&
    allUnitsPreflightPassing
  )

  let canRestoreAnyway = $derived(
    !isRestoreRunning &&
    !anyUnitBlocked &&
    allUnitsPreflightFresh &&
    !allUnitsPreflightPassing
  )

  let recommendedRpId = $derived(filteredRestorePoints.find((rp) => !rp.unavailable_reason)?.id ?? null)

  function chainDependencies(rp) {
    return Math.max(0, (rp?.chain_depth || 1) - 1)
  }

  function chainHealthTone(rp) {
    if (rp?.chain_status === 'broken') return 'text-danger'
    if (chainDependencies(rp) > 0) return 'text-info'
    // Standalone is neutral: green means Verified only (#932).
    return 'text-text'
  }

  function chainHealthLabel(rp) {
    if (!rp) return 'Unknown'
    if (rp.chain_status === 'broken') return 'Broken chain'
    if (chainDependencies(rp) > 0) return `Needs ${chainDependencies(rp)} earlier backup${chainDependencies(rp) === 1 ? '' : 's'}`
    return 'Standalone'
  }

  function retentionPreservedMessage(rp) {
    const count = rp?.retention_preserved_for || 0
    return `Kept because ${count} newer restore point${count === 1 ? '' : 's'} still depend on it.`
  }

  async function doRestore(overridePreflight = false) {
    if (!(overridePreflight ? canRestoreAnyway : canStartRestore)) return

    restoreGeneration += 1
    adoptedRunId = null
    pendingAdoptedRun = null
    restoringJobId = null
    restoring = true
    restoreOutcome = null
    restoreLogs = []
    restoreLogsRunId = null
    selectedLogUnitJobId = restoreUnits[0]?.jobId ?? null

    stoppingRunId = null
    stopError = ''
    // Start Restore becomes disabled, so move focus into the progress region (#701).
    tick().then(() => progressHeadingEl?.focus())

    const submissionTime = Date.now()
    // Capture the checked options before any request yields to the UI.
    const submissions = []
    unitRuns.clear()
    for (const unit of restoreUnits) {
      unitRuns.set(unit.jobId, {
        jobId: unit.jobId,
        jobName: unit.jobName,
        state: 'queued',
        runId: null,
        submittedAt: submissionTime,
        done: 0,
        total: unit.items.length,
        failed: null,
        error: null,
        sizeBytes: 0,
      })

      const s = getUnitSettings(unit.jobId)

      const payload = {
        restore_point_id: unit.point.id,
        ...unitScopePayload(unit),
        clean_destination: s.cleanDestination && !unitHasPartialSelection(unit),
      }
      if (s.allowHostPrivileges) payload.allow_host_privileges = true
      if (s.allowUnpinnedImage) payload.allow_unpinned_image = true
      if (unitFlashItems(unit).length > 0) payload.disable_autostart = s.disableAutostart

      const filePaths = {}
      for (const item of unit.items) {
        const entry = picker.get(itemKey(item))
        // Only paths from this unit's own restore point are sent with it.
        if (pickerMatchesPoint(entry, unit.point) && entry.selectedCount > 0 && entry.selectedCount < entry.totalFiles) {
          filePaths[item.name] = entry.model.selectedPaths()
        }
      }
      if (Object.keys(filePaths).length > 0) {
        payload.file_paths = filePaths
      }
      submissions.push({ jobId: unit.jobId, payload })
    }

    for (const { jobId, payload } of submissions) {
      try {
        const res = await onrestore(jobId, payload)
        if (res && res.ok === false) {
          const cur = unitRuns.get(jobId)
          if (cur) {
            unitRuns.set(jobId, {
              ...cur,
              state: 'rejected',
              error: res.error || 'Server rejected restore request',
            })
          }
        }
      } catch (err) {
        const cur = unitRuns.get(jobId)
        if (cur) {
          unitRuns.set(jobId, {
            ...cur,
            state: 'rejected',
            error: err?.message || 'Failed to submit restore request',
          })
        }
      }
    }
    checkAllUnitsFinished()
  }

  // Stopping and next steps for a running or finished restore (#701).
  let progressHeadingEl = $state(null)
  const canStopRestore = canApproveRestoreRequest()
  let stopTarget = $state(null)
  let sendingStop = $state(false)
  let stopError = $state('')
  let stoppingRunId = $state(null)
  let retrying = $state(false)
  let retryError = $state('')

  // The exact Restore Run this wizard is following right now.
  let activeRestoreRun = $derived.by(() => {
    for (const u of unitRuns.values()) {
      if (u.state === 'running' && u.runId != null) return { runId: u.runId, jobName: u.jobName }
    }
    const run = progress.activeRun
    if (progress.running && run?.run_type === 'restore' && run.run_id != null) {
      const ours = unitRuns.size > 0
        ? Array.from(unitRuns.values()).some(u => matchesJobId(u.jobId, run.job_id))
        : restoringJobId == null || matchesJobId(run.job_id, restoringJobId)
      if (ours) return { runId: run.run_id, jobName: run.job_name || jobNameFor(run.job_id) }
    }
    if (restoring && adoptedRunId != null) return { runId: adoptedRunId, jobName: jobNameFor(restoringJobId) }
    return null
  })

  let outcomeRuns = $derived.by(() => {
    const runs = Array.from(unitRuns.values()).filter(u => u.runId != null).map(u => ({ runId: u.runId, jobName: u.jobName }))
    if (runs.length === 0 && adoptedRunId != null) runs.push({ runId: adoptedRunId, jobName: jobNameFor(restoringJobId) })
    return runs
  })

  async function stopRestore() {
    const target = stopTarget
    if (!target || sendingStop) return
    sendingStop = true
    stopError = ''
    try {
      const result = await api.stopRestoreRun(target.runId)
      if (Number(result?.run_id) !== Number(target.runId)) throw new Error('Could not confirm the stop request.')
      if (result.status === 'stopping') stoppingRunId = target.runId
      else stopError = `Restore Run #${target.runId} is no longer running (${result.status}).`
    } catch (e) {
      stopError = `Could not stop Restore Run #${target.runId}: ${e?.message || 'request failed'}`
    } finally {
      sendingStop = false
      stopTarget = null
    }
  }

  // Narrows the selection to the items that did not restore and returns to
  // the options step with the same restore points and options.
  async function retryFailedItems() {
    if (retrying) return
    retrying = true
    retryError = ''
    try {
      const failedKeys = new SvelteSet()
      for (const unit of restoreUnits) {
        const run = unitRuns.get(unit.jobId)
        if (run?.state === 'completed') continue
        let names = null
        if (run?.runId != null && run.state !== 'rejected') {
          const record = await api.getRun(run.runId)
          names = failedRestoreItemNames(record)
        }
        for (const item of unit.items) {
          if (!names || names.has(item.name)) failedKeys.add(itemKey(item))
        }
      }
      if (failedKeys.size === 0) {
        retryError = 'Vault could not tell which items failed. Choose them again in step 1.'
        return
      }
      for (const key of Array.from(selectedItems.keys())) {
        if (!failedKeys.has(key)) {
          selectedItems.delete(key)
          picker.delete(key)
        }
      }
      recordChosenSignatures()
      // The location changed since the last checks, so they run again.
      for (const jobId of unitSettings.keys()) {
        updateUnitSetting(jobId, { preflightResult: null, preflightSig: '', preflightRequestId: 0 })
      }
      restoreGeneration += 1
      unitRuns.clear()
      restoreOutcome = null
      restoreLogs = []
      restoreLogsRunId = null
      adoptedRunId = null
      stoppingRunId = null
      stateNotice = `Selected the ${failedKeys.size} item${failedKeys.size === 1 ? '' : 's'} that did not restore. Run the checks again, then start the restore.`
    } catch (e) {
      retryError = `Could not load the run to find failed items: ${e?.message || 'request failed'}`
    } finally {
      retrying = false
    }
  }

  let confirmRestoreAnyway = $state(false)

  // Where each item of a unit is restored, and whether clearing deletes files there (#700).
  // The exact container and VM host paths the server resolved (#716) are
  // added once the write-targets lookup for the current scope answers (#926).
  function unitTargets(unit) {
    const s = getUnitSettings(unit.jobId)
    const custom = s.showDestOverride ? s.restoreDestination : ''
    const wt = currentWriteTargets(unit)
    const shared = unitSharesLocation(unit)
    const types = unitItemTypes(unit)
    return unit.items.map(item => {
      const configPaths = item.type === 'container' || item.type === 'vm'
      const needsPassphrase = configPaths && unitNeedsPassphraseForPaths(unit)
      const pathsFromServer = configPaths || shared
      let preview = null
      if (pathsFromServer && wt?.status === 'done') preview = wt.items.find(p => p.name === item.name && p.type === types[item.name]) || null
      else if (pathsFromServer && wt?.status === 'failed') preview = { status: 'unavailable', reason: 'request_failed' }
      return {
        key: itemKey(item),
        name: itemDisplayLabel(item),
        typeLabel: itemTypeSingularLabel(item.type),
        needsPassphrase,
        loadingPaths: pathsFromServer && !needsPassphrase && (!wt || wt.status === 'loading'),
        ...restoreTargetFor(item, custom, preview, shared),
      }
    })
  }

  function unitClears(unit) {
    return getUnitSettings(unit.jobId).cleanDestination && !unitHasPartialSelection(unit)
  }

  let clearingUnits = $derived(restoreUnits.filter(unitClears))

  // With clearing on, Start Restore asks for a typed RESTORE naming every
  // affected location; with it off, the restore stays one click (#700).
  let confirmClearingRestore = $state(false)
  let clearingRestoreContent = $derived(confirmClearingRestore
    ? clearingRestoreSummary(clearingUnits.map(unit => ({
      jobName: unit.jobName,
      pointDate: formatDate(unit.point.created_at),
      targets: unitTargets(unit),
    })))
    : { source: [], consequences: [] })

  function handleStartRestore() {
    if (!canStartRestore) return
    if (clearingUnits.length > 0) confirmClearingRestore = true
    else void doRestore()
  }

  function confirmClearingRestoreNow() {
    confirmClearingRestore = false
    void doRestore()
  }

  let restoreAnywayContent = $derived(confirmRestoreAnyway
    ? restoreAnywaySummary(restoreUnits.map(unit => {
      const s = getUnitSettings(unit.jobId)
      return {
        jobName: unit.jobName,
        pointDate: formatDate(unit.point.created_at),
        destination: (s.showDestOverride && s.restoreDestination.trim()) || 'Original location',
        cleanDestination: s.cleanDestination && !unitHasPartialSelection(unit),
        preflight: s.preflightResult,
      }
    }))
    : { source: [], consequences: [] })

  function handleRestoreAnyway() {
    if (canRestoreAnyway) confirmRestoreAnyway = true
  }

  function confirmRestoreAnywayNow() {
    confirmRestoreAnyway = false
    void doRestore(true)
  }

  // Going back keeps every chosen restore point and option (#702); the
  // next proceedToStep2 resets only jobs whose item set changed.
  function goBack() {
    if (step > 1) step -= 1
  }
</script>

<!-- Live Restore Progress Bar & Unit Rows -->
{#snippet restoreProgress()}
  {@const progressItems = Object.entries(progress.itemProgress)}
  {@const activeItemPct = progressItems.reduce((maxPct, [, info]) => info.status === 'running' ? Math.max(maxPct, info.percent || 0) : maxPct, 0)}
  {@const overallPct = progress.overallTotal > 0 ? Math.min(100, Math.round((((progress.overallDone + progress.overallFailed) + (activeItemPct / 100)) / progress.overallTotal) * 100)) : activeItemPct}
  {@const elapsedStr = progress.elapsedSec >= 3600 ? `${Math.floor(progress.elapsedSec / 3600)}h ${Math.floor((progress.elapsedSec % 3600) / 60)}m` : progress.elapsedSec >= 60 ? `${Math.floor(progress.elapsedSec / 60)}m ${progress.elapsedSec % 60}s` : `${progress.elapsedSec}s`}

  <section class="bg-surface-2 border border-vault/30 rounded-xl p-4 mt-5" aria-labelledby="rw-progress-heading" data-testid="restore-progress">
    <div class="flex items-center gap-2 mb-3 flex-wrap">
      <div aria-hidden="true" class="w-2.5 h-2.5 rounded-full bg-vault animate-pulse shrink-0"></div>
      <h3 id="rw-progress-heading" bind:this={progressHeadingEl} tabindex="-1" class="text-xs font-semibold uppercase tracking-wider text-text-muted outline-none">
        {stoppingRunId != null ? 'Stopping restore…' : 'Restore in progress'}
      </h3>
      {#if progress.activeRun?.job_name}
        <span class="text-xs px-2 py-0.5 rounded-full bg-vault/15 text-vault-text font-medium truncate max-w-[45%]">{progress.activeRun.job_name}</span>
      {/if}
      <!-- Stops the exact active Restore Run, never the job (#701, #643). -->
      {#if activeRestoreRun && stoppingRunId == null}
        {#if canStopRestore}
          <button type="button" onclick={() => { stopError = ''; stopTarget = activeRestoreRun }}
            class="ml-auto hit-target text-xs px-3 py-1.5 rounded-lg border border-danger/50 text-danger font-medium hover:bg-danger/10 transition-colors cursor-pointer">
            Stop restore
          </button>
        {:else}
          <span class="ml-auto text-xs text-text-muted">To stop this restore, open Vault from the signed-in Unraid page.</span>
        {/if}
      {/if}
    </div>
    {#if stopError}<p role="alert" class="text-xs text-danger mb-2">{stopError}</p>{/if}
    <div class="flex items-center justify-between text-xs text-text-muted mb-1.5">
      <span>Overall progress</span>
      <span class="font-mono text-text-dim tabular-nums font-medium">{overallPct}%</span>
    </div>
    <div class="w-full h-2.5 bg-surface-4 rounded-full overflow-hidden">
      <div class="h-full rounded-full transition-[width] duration-300 ease-[cubic-bezier(0.23,1,0.32,1)] {overallPct < 100 ? 'shimmer-bar' : 'bg-vault'}" style="width: {overallPct}%"></div>
    </div>
    <!-- Only the counts are live; the elapsed time changes every second
         and stays out of the live regions (#686). -->
    <div class="flex items-center justify-between text-xs text-text-dim mt-2 tabular-nums">
      <span><span role="status">{progress.overallDone}/{progress.overallTotal} items</span> · {elapsedStr}</span>
      <span role="status" class="text-danger font-medium">{#if progress.overallFailed > 0}{progress.overallFailed} failed{/if}</span>
    </div>
    {#if progress.currentItem}
      <p class="text-xs text-text-dim mt-2 truncate">
        Restoring: <span class="text-text font-medium">{progress.currentItem.name}</span>
        {#if progress.currentItem.item_type} <span class="text-text-muted">({itemTypeSingularLabel(progress.currentItem.item_type)})</span>{/if}
      </p>
      <ItemProgress item={progress.currentItem} runType="restore" size="md" />
    {/if}
    {#if progress.phaseMessage}
      <p class="text-xs text-warning animate-pulse mt-1.5">{progress.phaseMessage}</p>
    {/if}

    <!-- Per-unit status rows -->
    {#if restoreUnits.length > 1}
      <div class="mt-4 pt-3 border-t border-border space-y-2">
        {#each restoreUnits as unit (unit.jobId)}
          {@const run = unitRuns.get(unit.jobId)}
          <div class="flex items-center justify-between text-xs p-2.5 rounded-lg bg-surface-3">
            <div class="flex items-center gap-2 min-w-0">
              <span class="font-medium text-text truncate">{unit.jobName}</span>
              <span class="text-text-dim shrink-0">({unit.items.length} item{unit.items.length === 1 ? '' : 's'})</span>
            </div>
            <div class="flex items-center gap-2 shrink-0">
              {#if !run || run.state === 'queued'}
                <span class="px-2 py-0.5 rounded-full bg-surface-4 text-text-muted font-medium">Queued</span>
              {:else if run.state === 'running'}
                <span class="px-2 py-0.5 rounded-full bg-vault/20 text-vault-text font-medium animate-pulse">Running</span>
              {:else if run.state === 'completed'}
                <span class="px-2 py-0.5 rounded-full bg-success/20 text-success font-medium">Completed ({run.done}/{run.total})</span>
              {:else if run.state === 'partial'}
                <span class="px-2 py-0.5 rounded-full bg-warning/20 text-warning font-medium">Partial ({run.done}/{run.total})</span>
              {:else if run.state === 'cancelled'}
                <span class="px-2 py-0.5 rounded-full bg-warning/20 text-warning font-medium">Cancelled ({run.done}/{run.total})</span>
              {:else if run.state === 'failed' || run.state === 'rejected'}
                <span class="px-2 py-0.5 rounded-full bg-danger/20 text-danger font-medium" title={run.error || ''}>Failed</span>
              {/if}
            </div>
          </div>
        {/each}
      </div>
    {/if}
  </section>
{/snippet}

<div bind:this={wizardRoot}>
  <!-- Step indicator -->
  <div class="flex items-center gap-2 mb-6">
    {#each [1, 2, 3].map(n => ({ n, label: STEP_HEADINGS[n] })) as s (s.n)}
      <button type="button" aria-current={s.n === step ? 'step' : undefined} onclick={() => {
        if (s.n < step) step = s.n
      }}
        class="flex items-center gap-2">
        <div class="w-7 h-7 rounded-full flex items-center justify-center text-xs font-bold transition-colors {s.n < step ? 'bg-vault text-on-vault' : s.n === step ? 'bg-vault text-on-vault' : 'bg-surface-3 text-text-muted'}">
          {#if s.n < step}
            <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="3" d={ICONS.check}/></svg>
          {:else}
            {s.n}
          {/if}
        </div>
        <!-- Hidden visually at narrow widths, but kept as the button's name. -->
        <span class="text-xs font-medium {s.n === step ? 'text-text' : 'text-text-muted'} sr-only sm:not-sr-only">{s.label}</span>
      </button>
      {#if s.n < 3}
        <div class="flex-1 h-px {s.n < step ? 'bg-vault' : 'bg-border'}"></div>
      {/if}
    {/each}
  </div>

  <h2 data-step-heading tabindex="-1" class="text-base font-semibold text-text mb-4 outline-none">Step {step} of 3: {STEP_HEADINGS[step]}</h2>

  <!-- Says what a change reset (#702). The region stays mounted so updates are announced. -->
  <div role="status" aria-live="polite" class="empty:hidden mb-4">{#if stateNotice && step > 1}<p data-testid="restore-state-notice" class="flex items-start gap-2 rounded-xl border border-info/30 bg-info/10 p-3 text-xs text-text"><svg aria-hidden="true" class="w-4 h-4 text-info shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.info}/></svg><span>{stateNotice}</span></p>{/if}</div>

  <!-- A restore started before a reload, or in another tab, shows here too (#1041). -->
  {#if step < 3 && isRestoreRunning}<div class="mb-6">{@render restoreProgress()}</div>{/if}

  <!-- Step 1: What to restore (multi-select) -->
  {#if step === 1}
    {#if loading}
      <Spinner text="Loading backed-up items..." />
    {:else if allItems.length === 0}
      <div class="text-center py-12">
        <div class="mb-3 opacity-30"><svg aria-hidden="true" class="w-12 h-12 text-text-dim" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ITEM_TYPE_ICONS.container}/></svg></div>
        <p class="text-sm text-text-muted">No backed-up items found. Run a backup first.</p>
      </div>
    {:else}
      <!-- Type filter tabs + selection & search controls -->
      <div class="flex flex-col gap-3 mb-4">
        <div class="flex items-center justify-between flex-wrap gap-2">
          <!-- Type filter tabs -->
          <div role="group" aria-label="Filter by type" class="flex items-center gap-1.5 flex-wrap">
            {#each typeOptions as t (t)}
              <button type="button" onclick={() => typeFilter = t} aria-pressed={typeFilter === t}
                class="px-3 py-1.5 text-xs font-medium rounded-lg transition-colors flex items-center gap-1.5 {typeFilter === t ? 'bg-vault text-on-vault' : 'bg-surface-3 text-text-muted hover:text-text hover:bg-surface-4'}">
                {#if t !== 'all'}
                  <svg aria-hidden="true" class="w-3.5 h-3.5 {typeFilter === t ? 'text-on-vault' : itemTypeColor(t)}" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                    <path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={itemTypeIcon(t)}/>
                  </svg>
                {/if}
                {itemTypeLabel(t)}
              </button>
            {/each}
          </div>
          <!-- Select All / Clear -->
          <div class="flex items-center gap-2 shrink-0">
            <button type="button" onclick={selectAll}
              class="px-3 py-1.5 text-xs font-medium rounded-lg bg-surface-3 text-text-muted hover:text-text hover:bg-surface-4 transition-colors">
              Select All
            </button>
            {#if selectedCount > 0}
              <button type="button" onclick={clearSelection}
                class="px-3 py-1.5 text-xs font-medium rounded-lg bg-surface-3 text-text-muted hover:text-text hover:bg-surface-4 transition-colors">
                Clear ({selectedCount})
              </button>
            {/if}
          </div>
        </div>

        <!-- Search and Sort row -->
        <div class="flex items-center justify-between gap-3 flex-wrap sm:flex-nowrap">
          <div class="relative flex-1 min-w-[200px]">
            <svg aria-hidden="true" class="w-4 h-4 text-text-dim absolute left-3 top-1/2 -translate-y-1/2 pointer-events-none" fill="none" viewBox="0 0 24 24" stroke="currentColor">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.search}/>
            </svg>
            <input
              type="text"
              bind:value={searchQuery}
              placeholder="Search items or jobs..."
              aria-label="Search items or jobs"
              class="w-full pl-9 pr-8 py-1.5 text-xs bg-surface-2 border border-border rounded-lg text-text placeholder-text-muted focus:outline-none focus:border-vault max-lg:min-h-11"
            />
            {#if searchQuery}
              <button
                type="button"
                onclick={() => searchQuery = ''}
                class="absolute right-2.5 top-1/2 -translate-y-1/2 text-text-dim hover:text-text"
                title="Clear search"
              >
                <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                  <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.close}/>
                </svg>
              </button>
            {/if}
          </div>

          <div class="flex items-center gap-2 shrink-0 text-xs text-text-muted">
            <label for="rw-sort">Sort:</label>
            <select
              id="rw-sort"
              bind:value={sortBy}
              class="bg-surface-2 border border-border rounded-lg px-2.5 py-1.5 text-xs text-text focus:outline-none focus:border-vault cursor-pointer max-lg:min-h-11"
            >
              <option value="alpha-asc">Name (A → Z)</option>
              <option value="alpha-desc">Name (Z → A)</option>
              <option value="type">Type</option>
              <option value="jobs">Most Backed Up</option>
            </select>
          </div>
        </div>
      </div>

      {#if filteredItems.length === 0}
        <div class="text-center py-12 bg-surface-2 border border-border rounded-xl">
          <p class="text-sm text-text-muted">No items match your filter.</p>
        </div>
      {:else}
        <div class="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3 gap-2.5">
          {#each filteredItems as item (itemKey(item))}
            {@const selected = isSelected(item)}
            <button type="button" onclick={() => toggleItem(item)} aria-pressed={selected}
              class="bg-surface-2 border rounded-xl p-3 text-left hover:shadow-sm transition-all group
                {selected ? 'border-vault ring-1 ring-vault/30 bg-surface-2/90' : 'border-border hover:border-vault/40'}">
              <div class="flex items-center gap-2.5 mb-1.5">
                <!-- Checkbox indicator -->
                <div class="w-4.5 h-4.5 rounded border-2 flex items-center justify-center shrink-0 transition-colors
                  {selected ? 'bg-vault border-vault' : 'border-border group-hover:border-vault/40'}">
                  {#if selected}
                    <svg aria-hidden="true" class="w-3 h-3 text-on-vault" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="3" d={ICONS.check}/></svg>
                  {/if}
                </div>
                <ItemIcon type={item.type} name={item.name} hasIcon={item.has_icon} size="md" class="group-hover:bg-vault/10 transition-colors" />
                <div class="min-w-0 flex-1">
                  <p class="text-sm font-medium text-text truncate" title={itemDisplayLabel(item)}>{itemDisplayLabel(item)}</p>
                </div>
                <span class="px-1.5 py-0.5 text-xs font-medium rounded bg-surface-3 shrink-0 {itemTypeColor(item.type)}">
                  {itemTypeSingularLabel(item.type)}
                </span>
              </div>
              {#if item.historical}
                <p class="text-xs text-text-muted truncate pl-7">No longer in a job · restore points in {item.jobs.map(j => j.name).join(', ')}</p>
              {:else}
                <p class="text-2xs text-text-dim truncate pl-7">In {item.jobs.length} job{item.jobs.length !== 1 ? 's' : ''}: {item.jobs.map(j => j.name).join(', ')}</p>
                {#if item.latest}
                  <!-- Freshness of the newest Restore Point (#927). "Verified" is Verification only, never Proven Restorable. -->
                  <p data-freshness={item.latest.out_of_date ? 'out-of-date' : item.latest.verified ? 'verified' : 'unverified'} class="mt-1 pl-7 flex items-center gap-1 text-xs text-text-muted min-w-0">
                    <span class="truncate">Latest: {relTime(item.latest.created_at)} ·</span>
                    {#if item.latest.out_of_date}
                      <span class="inline-flex items-center gap-0.5 text-warning shrink-0">
                        <svg aria-hidden="true" class="w-3.5 h-3.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg>
                        older than its schedule
                      </span>
                      <span>·</span>
                    {/if}
                    {#if item.latest.verified}
                      <span class="inline-flex items-center gap-0.5 text-success font-medium shrink-0">
                        <svg aria-hidden="true" class="w-3.5 h-3.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2.5" d={ICONS.check}/></svg>
                        Verified
                      </span>
                    {:else}
                      <span class="shrink-0">Not verified</span>
                    {/if}
                  </p>
                {/if}
              {/if}
            </button>
          {/each}
        </div>
      {/if}

      <!-- Selection summary + Floating Next button -->
      <div class="sticky bottom-4 z-20 mt-6 p-3.5 bg-surface-2/95 backdrop-blur-md border border-border rounded-xl shadow-lg flex items-center justify-between transition-all">
        <div class="flex items-center gap-3">
          <div class="w-2.5 h-2.5 rounded-full {selectedCount > 0 ? 'bg-vault animate-pulse' : 'bg-text-dim'}"></div>
          <span class="text-sm font-medium text-text">
            {#if selectedCount > 0}
              <span class="text-vault-text font-semibold">{selectedCount}</span> item{selectedCount !== 1 ? 's' : ''} selected
            {:else}
              Select items to restore
            {/if}
          </span>
        </div>
        <button type="button" onclick={proceedToStep2} disabled={selectedCount === 0}
          class="px-5 py-2 text-sm font-semibold text-on-vault bg-vault hover:bg-vault-dark rounded-lg transition-colors vault-press shadow-sm disabled:opacity-40 disabled:cursor-not-allowed flex items-center gap-2 cursor-pointer">
          Next
          <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronRight}/></svg>
        </button>
      </div>
    {/if}

  <!-- Step 2: Which restore point -->
  {:else if step === 2}
    <div class="mb-4">
      <button type="button" onclick={goBack}
        class="flex items-center gap-1.5 text-xs text-text-muted hover:text-text transition-colors cursor-pointer">
        <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronLeft}/></svg>
        Back to items
      </button>
      <div class="flex items-center gap-3 mt-2 flex-wrap">
        {#each selectedItemsArray as item (itemKey(item))}
          <div class="flex items-center gap-1.5 px-2.5 py-1 bg-surface-3 rounded-lg min-w-0">
            <svg aria-hidden="true" class="w-4 h-4 shrink-0 {itemTypeColor(item.type)}" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={itemTypeIcon(item.type)}/></svg>
            <span class="text-xs font-medium text-text truncate max-w-[200px]" title={itemDisplayLabel(item)}>{itemDisplayLabel(item)}</span>
            <span class="text-xs text-text-muted shrink-0">({itemTypeSingularLabel(item.type)})</span>
          </div>
        {/each}
      </div>
      <p class="text-sm text-text-muted mt-3">
        {#if isMultiJob}
          Your selection comes from {relevantJobs.length} backup jobs. Choose one restore point for each job.
        {:else}
          Choose the restore point to restore from. Each one shows its backup size and the estimated size of the selected items. Choosing one continues to the next step.
        {/if}
      </p>
    </div>

    <!-- Job fetch error alerts with retry -->
    {#each Array.from(jobPointsStatus.values()).filter(s => s.error) as failedJob (failedJob.jobId)}
      <div class="bg-danger/10 border border-danger/30 rounded-xl p-3 mb-3 flex items-center justify-between gap-3 text-xs">
        <span class="text-danger">Failed to load restore points for <strong>{failedJob.jobName}</strong>: {failedJob.error}</span>
        <button type="button" onclick={() => retryJobFetch(failedJob.jobId)}
          class="px-2.5 py-1 rounded bg-surface-3 hover:bg-surface-4 text-text font-medium cursor-pointer">
          Retry
        </button>
      </div>
    {/each}

    <!-- Coverage summary & Recovery actions -->
    {#if isMultiJob || (chosenPoints.size > 0 && !planComplete)}
      <div class="bg-surface-2 border border-border rounded-xl p-4 mb-4">
        <div class="flex items-center justify-between flex-wrap gap-2 mb-2.5">
          <div>
            <h3 class="text-sm font-semibold text-text">Restore Plan Coverage</h3>
            <p class="text-xs text-text-muted mt-0.5">
              {isMultiJob ? `Items span ${relevantJobs.length} backup jobs.` : 'Items in current selection:'}
              Choose restore points below until all items are covered.
            </p>
          </div>
          {#if planComplete}
            <span class="text-xs px-2.5 py-1 rounded-full bg-surface-3 border border-border text-text font-medium flex items-center gap-1.5">
              <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2.5" d={ICONS.check}/></svg>
              Plan complete
            </span>
          {:else}
            <span class="text-xs px-2.5 py-1 rounded-full bg-hue-amber-bg/15 text-hue-amber font-medium">
              {restorePlan.uncovered.length} item{restorePlan.uncovered.length === 1 ? '' : 's'} not covered yet
            </span>
          {/if}
        </div>

        <!-- Items list with assigned restore point -->
        <div class="divide-y divide-border/50 border border-border/50 rounded-lg overflow-hidden bg-surface mb-3">
          {#each selectedItemsArray as item (itemKey(item))}
            {@const assignment = restorePlan.assignments.get(itemKey(item))}
            <div class="flex items-center justify-between p-2.5 text-xs">
              <div class="flex items-center gap-2 min-w-0">
                <svg aria-hidden="true" class="w-3.5 h-3.5 shrink-0 {itemTypeColor(item.type)}" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={itemTypeIcon(item.type)}/></svg>
                <span class="font-medium text-text truncate">{itemDisplayLabel(item)}</span>
                <span class="text-text-dim">({itemTypeSingularLabel(item.type)})</span>
              </div>
              <div class="shrink-0 text-right">
                {#if assignment}
                  <span class="text-text font-medium">
                    {assignment.point.jobName || `Job #${assignment.jobId}`} · {formatDate(assignment.point.created_at)}
                  </span>
                {:else}
                  <span class="text-hue-amber font-medium">Not covered yet</span>
                {/if}
              </div>
            </div>
          {/each}
        </div>

        <!-- Recovery actions if incomplete -->
        {#if !planComplete}
          <div class="flex items-center justify-between flex-wrap gap-2 text-xs">
            <p class="text-text-dim">Select a restore point from each job below, or remove uncovered items to proceed.</p>
            <div class="flex items-center gap-2">
              <button type="button" onclick={removeUncoveredItems}
                class="px-2.5 py-1.5 rounded-lg border border-border bg-surface-3 hover:bg-surface-4 text-text transition-colors cursor-pointer">
                Remove uncovered items from selection ({restorePlan.uncovered.length})
              </button>
            </div>
          </div>
        {/if}
      </div>
    {/if}

    {#if loadingPoints}
      <Spinner text="Loading restore points..." />
    {:else if restorePoints.length === 0}
      <div class="text-center py-12 bg-surface-2 border border-border rounded-xl">
        <div class="mb-3 opacity-30"><svg aria-hidden="true" class="w-12 h-12 text-text-dim" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ICONS.clock}/></svg></div>
        <p class="text-sm text-text-muted">No restore points found covering the selected items.</p>
        <p class="text-xs text-text-dim mt-1">Checked jobs: {relevantJobs.map(j => j.name).join(', ')}</p>
      </div>
    {:else}
      {#if availableRestoreDestinations.length > 1}
        <div class="flex items-center gap-2 flex-wrap mb-3" role="group" aria-label="Filter restore points by destination" data-rp-dest-filter>
          <span class="text-xs font-medium text-text-muted">Destination:</span>
          <button
            type="button"
            aria-pressed={destinationFilter === 0}
            onclick={() => { destinationFilter = 0 }}
            class="text-xs px-2.5 py-1 rounded-full font-medium transition-colors cursor-pointer {destinationFilter === 0 ? 'bg-vault text-on-vault' : 'bg-surface-2 border border-border text-text-muted hover:text-text'}"
          >
            All ({restorePoints.length})
          </button>
          {#each availableRestoreDestinations as dest (dest.id)}
            <button
              type="button"
              aria-pressed={destinationFilter === dest.id}
              onclick={() => { destinationFilter = dest.id }}
              class="text-xs px-2.5 py-1 rounded-full font-medium transition-colors cursor-pointer {destinationFilter === dest.id ? 'bg-vault text-on-vault' : 'bg-surface-2 border border-border text-text-muted hover:text-text'}"
            >
              {dest.name}{dest.isPrimary ? ' (Primary)' : ''}
            </button>
          {/each}
        </div>
      {/if}
      <RestorePointTimeline
        points={filteredRestorePoints}
        chosenPoints={chosenPoints}
        selectedId={selectedPoint?.id ?? null}
        recommendedId={recommendedRpId}
        onSelect={(rp) => handlePointSelect(rp)}
        sizeFor={selectedRestoreSize}
        itemType={commonItemType(selectedItemsArray)}
        selectedItems={selectedItemsArray}
        {drills}
        {storageList}
        {jobs}
      />
      <p class="text-xs text-text-dim mt-3 text-center">{filteredRestorePoints.length} restore point{filteredRestorePoints.length !== 1 ? 's' : ''}</p>
      <!-- Deleting a Restore Point lives with its Job, not in the restore flow (#936). -->
      <ul class="mt-2 flex flex-wrap justify-center gap-x-4 gap-y-1 text-xs" aria-label="Manage Restore Points">
        {#each relevantJobs as rj (rj.id)}
          <li>
            <a href={'#' + restorePointsLinkFor(rj.id)} class="inline-flex items-center min-h-6 text-vault-text hover:underline underline-offset-2">
              Manage Restore Points for {jobNameFor(rj.id)}<span aria-hidden="true">&nbsp;→</span>
            </a>
          </li>
        {/each}
      </ul>

      <!-- Step 2 Continue: a single job advances on choosing a point, so the
           button only appears once a plan is complete or several jobs need choices (#705). -->
      <div class="flex items-center justify-between gap-3 mt-6 flex-wrap">
        <button type="button" onclick={goBack}
          class="px-4 py-2 text-sm font-medium text-text-muted hover:text-text rounded-lg border border-border bg-surface-2 transition-colors cursor-pointer">
          Back
        </button>
        {#if planComplete || isMultiJob}
          <span class="flex items-center gap-3 flex-wrap justify-end">
            {#if !planComplete}
              <span id="rw-continue-hint" class="text-xs text-text-muted">Choose a restore point for each job to continue.</span>
            {/if}
            <button type="button" onclick={goToStep3} disabled={!planComplete}
              aria-describedby={planComplete ? undefined : 'rw-continue-hint'}
              class="px-5 py-2 text-sm font-semibold text-on-vault bg-vault hover:bg-vault-dark rounded-lg transition-colors vault-press shadow-sm disabled:opacity-40 disabled:cursor-not-allowed flex items-center gap-2 cursor-pointer">
              Continue
              <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronRight}/></svg>
            </button>
          </span>
        {/if}
      </div>
    {/if}

  <!-- Step 3: Restore options -->
  {:else if step === 3}
    <div class="mb-4">
      <button type="button" onclick={goBack}
        class="flex items-center gap-1.5 text-xs text-text-muted hover:text-text transition-colors cursor-pointer">
        <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronLeft}/></svg>
        Back to restore points
      </button>
    </div>

    <!-- Summary header -->
    <div class="bg-surface-2 border border-border rounded-xl p-5 mb-6">
      <h3 class="text-sm font-semibold text-text mb-3">
        {restoreUnits.length === 1 ? 'Restore Summary' : 'Multi-Job Restore Plan'}
      </h3>
      <div class="space-y-2 text-sm">
        <div class="flex justify-between">
          <span class="text-text-muted">Total Items</span>
          <span class="text-text font-medium">
            {selectedCount} item{selectedCount !== 1 ? 's' : ''} across {restoreUnits.length} backup {restoreUnits.length === 1 ? 'job' : 'jobs'}
          </span>
        </div>
        {#if restoreUnits.length === 1}
          {@const unit = restoreUnits[0]}
          <div class="flex justify-between">
            <span class="text-text-muted">Job</span>
            <span class="text-text font-medium">{unit.jobName}</span>
          </div>
          <div class="flex justify-between">
            <span class="text-text-muted">Restore Point</span>
            <span class="text-text">{formatDate(unit.point.created_at)}</span>
          </div>
          {#if resolveRestorePointDestName(unit.point, storageList, jobs)}
            <div class="flex justify-between">
              <span class="text-text-muted">Destination</span>
              <span class="text-text font-medium">{resolveRestorePointDestName(unit.point, storageList, jobs)}</span>
            </div>
          {/if}
          <div class="flex justify-between">
            <span class="text-text-muted">Size</span>
            <span class="text-text">{formatBytes(selectedRestoreSize(unit.point, unit.items))}</span>
          </div>
          <div class="flex justify-between">
            <span class="text-text-muted">Backup Type</span>
            <span class="text-text uppercase text-xs">{unit.point.backup_type}</span>
          </div>
          <div class="flex justify-between">
            <span class="text-text-muted">Chain Health</span>
            <span class="inline-flex items-center gap-1">
              <span class="text-xs font-medium {chainHealthTone(unit.point)}">{chainHealthLabel(unit.point)}</span>
              {#if unit.point?.chain_status !== 'broken' && chainDependencies(unit.point) > 0}
                <Tooltip label="Chain health" text="Chain length is {unit.point.chain_depth}. Restoring replays the base full backup plus intermediate backups in this chain." />
              {/if}
            </span>
          </div>
        {:else}
          <div class="grid grid-cols-1 sm:grid-cols-2 gap-2 mt-2">
            {#each restoreUnits as unit (unit.jobId)}
              <div class="bg-surface-3/50 border border-border/60 rounded-lg p-3 text-xs">
                <div class="flex items-center justify-between font-medium text-text mb-1">
                  <span>{unit.jobName}</span>
                  <span class="{chainHealthTone(unit.point)}">{chainHealthLabel(unit.point)}</span>
                </div>
                <div class="text-text-dim text-2xs">
                  {unit.items.length} item{unit.items.length !== 1 ? 's' : ''} · {formatDate(unit.point.created_at)} ({formatBytes(selectedRestoreSize(unit.point, unit.items))}){#if resolveRestorePointDestName(unit.point, storageList, jobs)} · {resolveRestorePointDestName(unit.point, storageList, jobs)}{/if}
                </div>
              </div>
            {/each}
          </div>
        {/if}
      </div>
    </div>

    <!-- Render configuration per unit -->
    {#each restoreUnits as unit (unit.jobId)}
      {@const s = getUnitSettings(unit.jobId)}
      {@const hasContainer = unit.items.some(item => item.type === 'container')}
      {@const needsDest = unitMustChooseDestination(unit)}
      {@const flashItems = unitFlashItems(unit)}
      {@const hasPartial = unitHasPartialSelection(unit)}
      {@const unitEmpty = unitHasEmptySelection(unit)}
      {@const unitPendingList = unitHasPendingFileList(unit)}
      {@const requiresPassphrase = unitRequiresPassphrase(unit)}
      {@const isBroken = unit.point?.chain_status === 'broken'}
      {@const fresh = isUnitPreflightFresh(unit)}
      {@const checking = isUnitPreflightRunning(unit)}
      {@const preflight = s.preflightResult}
      {@const targets = unitTargets(unit)}
      {@const clears = unitClears(unit)}
      {@const digestOnlyItems = getPointContainerImageInfo(unit.point, unit.items).digestItems}

      <div class="bg-surface-2 border border-border rounded-xl p-5 mb-6 space-y-5">
        {#if restoreUnits.length > 1}
          <div class="flex items-center justify-between border-b border-border pb-3 flex-wrap gap-2">
            <div class="flex items-center gap-2">
              <span class="text-sm font-bold text-text">{unit.jobName}</span>
              <span class="text-xs px-2 py-0.5 rounded-full bg-surface-3 text-text-muted font-medium uppercase">{unit.point.backup_type}</span>
              <span class="text-xs text-text-dim">({formatDate(unit.point.created_at)})</span>
            </div>
            <span class="text-xs font-medium {chainHealthTone(unit.point)}">{chainHealthLabel(unit.point)}</span>
          </div>
        {/if}

        {#if unit.point?.unavailable_reason}
          <InlineNotice>This backup was not found the last time Vault looked. {unit.point.unavailable_reason}</InlineNotice>
        {/if}

        <!-- Broken chain alert -->
        {#if isBroken}
          <div class="bg-danger/10 border border-danger/30 rounded-xl p-4 flex items-start gap-3">
            <svg aria-hidden="true" class="w-5 h-5 text-danger shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 9v2m0 4h.01m-7.938 4h15.876c1.54 0 2.502-1.667 1.732-3L13.732 4c-.77-1.333-2.694-1.333-3.464 0L2.33 16c-.77 1.333.192 3 1.732 3z"/>
            </svg>
            <div>
              <p class="text-sm font-medium text-danger">Restore chain is broken for {unit.jobName}</p>
              <p class="text-xs text-text-muted mt-0.5">{unit.point.chain_warning}</p>
              <button type="button" onclick={() => { step = 2 }}
                class="mt-2 text-xs font-semibold text-danger hover:underline cursor-pointer">
                ← Return to Step 2 to choose a different restore point for {unit.jobName}
              </button>
            </div>
          </div>
        {:else if chainDependencies(unit.point) > 0}
          <div class="bg-info/10 border border-info/30 rounded-xl p-4 flex items-start gap-3">
            <svg aria-hidden="true" class="w-5 h-5 text-info shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.info}/>
            </svg>
            <div>
              <p class="text-sm font-medium text-info">Restore will replay the full chain</p>
              <p class="text-xs text-text-muted mt-0.5">This point depends on {chainDependencies(unit.point)} earlier backup{chainDependencies(unit.point) === 1 ? '' : 's'} and Vault will stage them before restoring.</p>
              {#if unit.point?.base_full_created_at}
                <p class="text-xs text-text-muted mt-0.5">Based on the full backup from {formatDate(unit.point.base_full_created_at)}{unit.point.base_full_size_bytes ? ` (${formatBytes(unit.point.base_full_size_bytes)})` : ''}.</p>
              {/if}
            </div>
          </div>
        {/if}

        {#if unit.point?.retention_preserved}
          <div class="bg-warning/10 border border-warning/30 rounded-xl p-4 flex items-start gap-3">
            <svg aria-hidden="true" class="w-5 h-5 text-warning shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.clock}/>
            </svg>
            <div>
              <p class="text-sm font-medium text-warning">Retention is preserving this restore point</p>
              <p class="text-xs text-text-muted mt-0.5">{retentionPreservedMessage(unit.point)}</p>
            </div>
          </div>
        {/if}

        <!-- Assigned items pill badges -->
        <div>
          <p class="text-xs font-semibold text-text-muted uppercase tracking-wider mb-2">Items to restore</p>
          <div class="flex items-center gap-2 flex-wrap">
            {#each unit.items as item (itemKey(item))}
              {@const imgInfo = item.type === 'container' ? getItemImageInfo(unit.point, item.name) : null}
              <span class="inline-flex items-center gap-1.5 px-2.5 py-1 rounded-lg bg-surface-3 text-xs text-text font-medium">
                <svg aria-hidden="true" class="w-3.5 h-3.5 {itemTypeColor(item.type)}" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={itemTypeIcon(item.type)}/></svg>
                {itemDisplayLabel(item)}
                <span class="text-text-dim">({itemTypeSingularLabel(item.type)})</span>
                {#if imgInfo?.isDigestOnly}
                  <span class="text-2xs px-1.5 py-0.5 rounded-full bg-info/15 text-info font-medium" data-digest-only-badge>Digest-only</span>
                {/if}
              </span>
            {/each}
          </div>
        </div>

        {#if digestOnlyItems.length > 0}
          <div class="bg-info/10 border border-info/30 rounded-xl p-4 flex items-start gap-3" data-testid="wizard-digest-only-info">
            <svg aria-hidden="true" class="w-5 h-5 text-info shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.info}/>
            </svg>
            <div class="min-w-0 flex-1">
              <p class="text-sm font-medium text-info">Digest-only container backup</p>
              <p class="text-xs text-text-muted mt-0.5">
                No <code class="font-mono text-2xs">image.tar</code> archive was saved. Restore pins each recorded
                immutable digest from your local Docker cache or pulls it from the registry before modifying the
                container. If a digest is unavailable, enable <strong class="text-text">Use the image's current tag</strong> below.
              </p>
              {#if digestOnlyItems.some((d) => d.digest)}
                <dl class="mt-2 space-y-1 text-xs">
                  {#each digestOnlyItems.filter((d) => d.digest) as entry (entry.name)}
                    <div class="flex flex-col sm:flex-row sm:items-baseline sm:gap-2">
                      <dt class="text-text-muted shrink-0">{entry.name}</dt>
                      <dd class="font-mono text-2xs text-text break-all">{entry.digest}</dd>
                    </div>
                  {/each}
                </dl>
              {/if}
            </div>
          </div>
        {/if}

        {#each flashItems as item (itemKey(item))}
          <FlashRestorePanel
            pointId={unit.point.id}
            itemName={item.name}
            scope={flashScopeOfPoint(unit.point, item.name)}
            passphrase={s.passphrase}
            disableAutostart={s.disableAutostart}
            onautostartchange={(next) => updateUnitSetting(unit.jobId, { disableAutostart: next })}
            selectedFile={flashSelectedFile(unit, item)}
          />
        {/each}

        <!-- Where to restore. Destination means storage; this is the restore location (#932). -->
        <div>
          <p class="text-sm font-medium text-text-muted mb-2">Where to restore</p>
          <div class="space-y-2">
            <label class="flex items-center gap-2 cursor-pointer text-sm text-text">
              <input type="radio" name="rw_dest_{unit.jobId}" class="accent-vault" checked={!s.showDestOverride} disabled={needsDest}
                aria-describedby={needsDest ? `rw_dest_note_${unit.jobId}` : undefined}
                onchange={() => updateUnitSetting(unit.jobId, { showDestOverride: false, restoreDestination: '', acknowledgeContainerRemap: false })} />
              Restore to original location
            </label>
            <label class="flex items-center gap-2 cursor-pointer text-sm text-text">
              <input type="radio" name="rw_dest_{unit.jobId}" class="accent-vault" checked={s.showDestOverride}
                onchange={() => updateUnitSetting(unit.jobId, { showDestOverride: true })} />
              Custom location
            </label>
          </div>
          {#if flashItems.length > 0}
            <p id="rw_dest_note_{unit.jobId}" class="text-xs text-warning mt-2" data-flash-destination>
              {flashItems.map(i => i.name).join(', ')} cannot be restored to its original location, the running boot drive. Choose a staging or
              custom location under /mnt or /tmp, or download the ZIP above.
            </p>
          {:else if needsDest}
            <p id="rw_dest_note_{unit.jobId}" class="text-xs text-warning mt-2" data-needs-destination>
              {unit.items.filter(i => (i.type === 'folder' || i.type === 'zfs') && (i.historicalJobIds || []).includes(unit.jobId)).map(i => i.name).join(', ')}
              is no longer in {unit.jobName}, so its original location isn't recorded. Choose a custom location.
            </p>
          {/if}
          {#if s.showDestOverride}
            <div class="mt-2">
              <PathBrowser
                bind:value={() => s.restoreDestination, (v) => updateUnitSetting(unit.jobId, { restoreDestination: v })}
                onselect={(v) => updateUnitSetting(unit.jobId, { restoreDestination: v })}
                label="Custom restore location"
              />
              <p class="text-xs text-text-dim mt-1">Files for {unit.jobName} will be written under this path instead of their original location.{unitItemNames(unit).length > 1 ? ' Each item gets its own folder there.' : ''}</p>
            </div>
            {#if hasContainer}
              <div class="mt-3 bg-warning/10 border border-warning/30 rounded-xl p-4">
                <p class="text-sm font-medium text-warning">This also changes the live container</p>
                <p class="text-xs text-text-muted mt-1">
                  Restoring a container to a custom location stops it, removes it, and recreates it with its
                  volume mappings pointed at the new location. The Unraid template is rewritten to match.
                </p>
                <label class="flex items-start gap-2 cursor-pointer text-sm text-text mt-3">
                  <input type="checkbox" class="accent-vault mt-0.5" checked={s.acknowledgeContainerRemap}
                    onchange={(e) => updateUnitSetting(unit.jobId, { acknowledgeContainerRemap: e.target.checked })} />
                  <span>I understand the live container will be recreated and remapped</span>
                </label>
              </div>
            {/if}
          {/if}
        </div>

        <!-- Exact restore locations (#700) -->
        <div>
          <p class="text-sm font-medium text-text-muted mb-2">Restore location{targets.length === 1 ? '' : 's'}</p>
          <ul class="space-y-1.5" data-testid="restore-targets">
            {#each targets as t (t.key)}
              <li class="bg-surface border border-border rounded-lg p-2.5 text-xs">
                <span class="font-medium text-text">{t.name}</span>
                <span class="text-text-dim">({t.typeLabel})</span>
                {#if t.paths}
                  <span class="block mt-1 text-text-muted">{t.description}</span>
                  <ul class="mt-1.5 space-y-1.5" data-testid="restore-write-targets">
                    {#each t.paths as p, i (i)}
                      <li>
                        <span class="text-text-muted">{p.label}</span>
                        <code class="block font-mono text-text [overflow-wrap:anywhere]">{p.path}</code>
                        {#if p.effect === 'clearable' && clears}
                          <span class="flex items-center gap-1 text-danger font-medium">
                            <svg aria-hidden="true" class="w-3.5 h-3.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg>
                            Files here that are not in the backup will be deleted
                          </span>
                        {:else if p.effect === 'overwrite'}
                          <span class="block text-text-muted">Replaced with the backed-up copy</span>
                        {:else if p.effect === 'merge' && clears}
                          <span class="block text-text-muted">Too high in the folder tree to clear safely. Files here that are not in the backup are kept</span>
                        {:else}
                          <span class="block text-text-muted">Files here that are not in the backup are kept</span>
                        {/if}
                      </li>
                    {/each}
                    {#if t.domain}
                      <li>
                        <span class="text-text-muted">Domain definition</span>
                        <code class="block font-mono text-text [overflow-wrap:anywhere]">{t.domain}</code>
                        <span class="block text-text-muted">Replaced with the backed-up definition</span>
                      </li>
                    {/if}
                  </ul>
                {:else}
                  {#if t.path}
                    <code class="block mt-1 font-mono text-text [overflow-wrap:anywhere]">{t.path}</code>
                  {:else}
                    <span class="block mt-1 text-text-muted">{t.description}</span>
                  {/if}
                  {#if t.unresolved}
                    <span class="block mt-1 text-text-muted">{t.unresolved}</span>
                  {:else if t.needsPassphrase}
                    <span class="block mt-1 text-text-muted">{PASSPHRASE_FOR_PATHS}</span>
                  {:else if t.loadingPaths}
                    <span class="block mt-1 text-text-dim">Checking the exact host paths...</span>
                  {/if}
                  {#if clears}
                    <span class="mt-1 flex items-center gap-1 text-danger font-medium">
                      <svg aria-hidden="true" class="w-3.5 h-3.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg>
                      Files here that are not in the backup will be deleted
                    </span>
                  {:else}
                    <span class="block mt-1 text-text-muted">Files here that are not in the backup are kept</span>
                  {/if}
                {/if}
              </li>
            {/each}
          </ul>
        </div>

        <!-- Replace vs merge -->
        <div>
          <p class="text-sm font-medium text-text-muted mb-2">Existing files at the restore location</p>
          <label class="flex items-start gap-2 cursor-pointer text-sm text-text">
            <input type="checkbox" class="accent-vault mt-0.5" checked={s.cleanDestination}
              disabled={hasPartial}
              onchange={(e) => updateUnitSetting(unit.jobId, { cleanDestination: e.target.checked })} />
            <span>
              Clear the restore location first
              <span class="block text-xs text-text-dim mt-0.5">
                {#if hasPartial}
                  Not available for a partial restore — clearing the restore location would delete files you did not select.
                {:else if s.cleanDestination}
                  Anything at the restore location not in this backup is deleted, so the restored result matches the backup exactly.
                {:else}
                  The backup is written over existing files. Anything not in the backup stays, such as files the app created after the backup.
                {/if}
              </span>
            </span>
          </label>
        </div>

        {#if unit.items.some(i => i.type === 'container')}
          <!-- Approvals a container restore asks for; both stay off unless a restore was refused. -->
          <div>
            <p class="text-sm font-medium text-text-muted mb-2">Container approvals</p>
            <label class="flex items-start gap-2 cursor-pointer text-sm text-text">
              <input type="checkbox" class="accent-vault mt-0.5" checked={s.allowHostPrivileges}
                onchange={(e) => updateUnitSetting(unit.jobId, { allowHostPrivileges: e.target.checked })} />
              <span>
                Allow host-level access
                <span class="block text-xs text-text-dim mt-0.5">
                  Only needed when a restore stops because an imported or replicated backup asks for privileged mode, host networking, devices or host paths. Review what the error lists before enabling.
                </span>
              </span>
            </label>
            <label class="flex items-start gap-2 cursor-pointer text-sm text-text mt-2">
              <input type="checkbox" class="accent-vault mt-0.5" checked={s.allowUnpinnedImage}
                onchange={(e) => updateUnitSetting(unit.jobId, { allowUnpinnedImage: e.target.checked })} />
              <span>
                Use the image's current tag
                <span class="block text-xs text-text-dim mt-0.5">
                  Only needed when a deduplicated or digest-only backup's original image digest can't be found locally or pulled from the registry. The container then runs whatever its tag points to today.
                </span>
              </span>
            </label>
          </div>
        {/if}

        <!-- Passphrase if age encrypted, or the Deduplicated Destination is locked (#1013) -->
        {#if unitOffersPassphrase(unit)}
          <div>
            <label for="rw_passphrase_{unit.jobId}" class="block text-sm font-medium text-text-muted mb-2">Backup Passphrase ({unit.jobName})</label>
            <div class="w-full sm:w-96">
              <PasswordInput id="rw_passphrase_{unit.jobId}" value={s.passphrase}
                toggleLabel="Show passphrase"
                oninput={(e) => updateUnitSetting(unit.jobId, { passphrase: e.target.value })}
                onblur={() => passphraseEntered(unit)}
                onkeydown={(e) => { if (e.key === 'Enter') passphraseEntered(unit) }}
                placeholder={requiresPassphrase ? 'Enter the Backup Passphrase this backup was encrypted with' : 'Enter the Backup Passphrase'}
                class="w-full px-3 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text placeholder:text-text-muted focus:outline-none focus:ring-2 focus:ring-vault/50 focus:border-vault" />
            </div>
            <p class="text-xs text-text-dim mt-1">
              {#if requiresPassphrase}
                This backup is encrypted. Its Backup Passphrase is required.
              {:else if unit.point?.encryption === 'unknown' && !itemsAreDeduplicated(unit.point, unitItemNames(unit))}
                Needed only if this backup is encrypted. The checks below tell you.
              {:else if s.repositoryLock}
                Another Server Key made this Deduplicated Destination. Enter the Backup Passphrase that was set when its backups ran.
              {:else}
                Needed only when this server's key does not open the Deduplicated Destination. The checks below tell you.
              {/if}
            </p>
          </div>
        {/if}

        <!-- Partial file picker for items in this unit -->
        <div class="space-y-3 pt-2">
          {#each unit.items as item (itemKey(item))}
            {@const entry = picker.get(itemKey(item))}
            {@const sel = entry?.selectedCount || 0}
            {@const total = entry?.totalFiles || 0}
            {@const emptyContents = !!entry?.contents && total === 0}
            {#if !supportsFilePicker(item.type) || !pointSupports(unit.point, 'browse', storageList, jobs)}
              <div class="bg-surface border border-border rounded-xl p-3 text-sm flex items-center justify-between gap-3">
                <span class="flex items-center gap-2 min-w-0">
                  <span class="font-medium text-text truncate" title={itemDisplayLabel(item)}>{itemDisplayLabel(item)}</span>
                  <span class="text-xs text-text-dim shrink-0">({itemTypeSingularLabel(item.type)})</span>
                </span>
                <span class="text-xs text-text-muted shrink-0">
                  {item.type === 'vm' ? 'Restored in full (disk images, domain XML, NVRAM)' : 'Restored in full'}
                </span>
              </div>
            {:else}
              <details class="group bg-surface border border-border rounded-xl" open={entry?.open || false}>
                <summary class="flex items-center justify-between gap-3 cursor-pointer select-none p-3 text-sm"
                  onclick={(e) => { e.preventDefault(); togglePickerOpen(item) }}>
                  <span class="flex items-center gap-2 min-w-0">
                    <svg aria-hidden="true" class="w-4 h-4 transition-transform group-open:rotate-90 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronRight}/></svg>
                    <span class="font-medium text-text truncate" title={itemDisplayLabel(item)}>{itemDisplayLabel(item)}</span>
                    <span class="text-xs text-text-dim shrink-0">({itemTypeSingularLabel(item.type)})</span>
                  </span>
                  <span class="text-xs text-text-muted">
                    {#if total > 0}
                      {#if sel === total}
                        <span class="text-text font-medium">All {total.toLocaleString()} files selected</span>
                      {:else if sel > 0}
                        <span class="text-hue-amber font-medium">{sel.toLocaleString()} of {total.toLocaleString()} files selected</span>
                      {:else}
                        <span class="text-danger font-medium">0 of {total.toLocaleString()} files selected (none)</span>
                      {/if}
                    {:else if entry?.error}
                      <span class="text-danger">{entry.error}</span>
                    {:else if entry?.loading}
                      Loading…
                    {:else if emptyContents}
                      No restorable files
                    {:else if entry?.wholeItem}
                      Whole item will be restored
                    {:else}
                      Click to browse contents
                    {/if}
                  </span>
                </summary>
                {#if entry?.open}
                  <div class="border-t border-border p-3 space-y-2">
                    {#if entry.loading}
                      <p class="text-xs text-text-muted">Loading file list…</p>
                    {:else if entry.error && isPickerUnavailable(entry)}
                      <p class="text-xs text-danger">{entry.error}</p>
                      <p class="text-xs text-text-muted">If you continue without a file selection, the whole item is restored.</p>
                    {:else if entry.error}
                      <div class="bg-danger/10 border border-danger/30 rounded-lg p-2.5 flex items-center justify-between gap-3 text-xs">
                        <span class="text-danger">Could not load the file list: {entry.error}</span>
                        <span class="flex items-center gap-2 shrink-0">
                          <button type="button" onclick={() => loadPickerContents(item)}
                            class="px-2.5 py-1 rounded bg-surface-3 hover:bg-surface-4 text-text font-medium cursor-pointer">
                            Retry
                          </button>
                          {#if !isPickerGone(entry)}
                            <button type="button" onclick={() => updateEntry(item, { error: '', errorStatus: 0, open: false, wholeItem: true })}
                              class="px-2.5 py-1 rounded bg-surface-3 hover:bg-surface-4 text-text-muted hover:text-text cursor-pointer">
                              Restore whole item
                            </button>
                          {/if}
                        </span>
                      </div>
                      {#if isPickerGone(entry)}
                        <p class="text-xs text-text-muted">This Restore Point cannot restore {item.name}. Choose another Restore Point.</p>
                      {/if}
                    {:else if !entry.contents}
                      <p class="text-xs text-text-muted">No contents loaded.</p>
                    {:else if emptyContents}
                      <p class="text-xs text-text-muted">This backup captured no restorable files for this item.</p>
                    {:else}
                      <div class="flex flex-wrap items-center gap-2">
                        <input type="text" placeholder="Filter by path…" value={entry.searchInput} oninput={(e) => onFilterInput(item, e.currentTarget.value)} aria-label="Filter paths in {itemDisplayLabel(item)}"
                          class="flex-1 min-w-40 px-3 py-1.5 bg-surface-3 border border-border rounded-lg text-xs text-text placeholder-text-muted focus:outline-none focus:ring-1 focus:ring-vault max-lg:min-h-11" />
                        <button type="button" onclick={() => selectAllFiles(item)}
                          class="text-xs px-2.5 py-1.5 rounded bg-surface-3 hover:bg-surface-4 text-text-muted hover:text-text transition-colors cursor-pointer">Select all</button>
                        <button type="button" onclick={() => selectAllFiles(item, false)}
                          class="text-xs px-2.5 py-1.5 rounded bg-surface-3 hover:bg-surface-4 text-text-muted hover:text-text transition-colors cursor-pointer">Deselect all</button>
                        <button type="button" onclick={() => expandAllFolders(item)} title="Expand all folders"
                          class="text-xs px-2.5 py-1.5 rounded bg-surface-3 hover:bg-surface-4 text-text-muted hover:text-text transition-colors cursor-pointer">Expand all</button>
                        <button type="button" onclick={() => expandAllFolders(item, false)} title="Collapse all folders"
                          class="text-xs px-2.5 py-1.5 rounded bg-surface-3 hover:bg-surface-4 text-text-muted hover:text-text transition-colors cursor-pointer">Collapse all</button>
                      </div>
                      <FileTree
                        model={entry.model}
                        rev={entry.rev}
                        search={entry.search}
                        label="Files in {itemDisplayLabel(item)}"
                        onchange={() => touchModel(item)}
                      />
                      {#if sel === total && total > 0}
                        <p class="text-xs text-text-muted">All {total.toLocaleString()} files selected. Entire backup will be restored.</p>
                      {:else if sel > 0 && sel < total}
                        <p class="text-xs text-info">Partial restore: restoring {sel.toLocaleString()} of {total.toLocaleString()} selected files.</p>
                      {:else if sel === 0 && total > 0}
                        <p class="text-xs text-danger font-medium">No files selected. You must select at least one file to restore, or remove {item.name} from the restore in Step 1.</p>
                      {/if}
                    {/if}
                  </div>
                {/if}
              </details>
            {/if}
          {/each}
        </div>

        {#if unitEmpty}
          <p class="text-xs text-danger font-medium">One or more items have 0 files selected. Please select at least one file or remove the item in Step 1.</p>
        {/if}
        {#if unitPendingList}
          <p class="text-xs text-danger font-medium">
            {#if unit.items.some(item => isPickerGone(picker.get(itemKey(item))))}
              The backup of an item no longer exists. Choose another Restore Point.
            {:else}
              Wait for the file list to load, retry it, or choose to restore the whole item.
            {/if}
          </p>
        {/if}

        <!-- Preflight card per unit -->
        <div class="bg-surface border border-border rounded-xl p-4">
          <div class="flex items-center justify-between gap-3">
            <div>
              <p class="text-sm font-medium text-text">Pre-flight checks ({unit.jobName})</p>
              <p class="text-xs text-text-dim mt-0.5">Confirm backup can be restored before starting.</p>
            </div>
            <button type="button" onclick={() => runPreflight(unit)} disabled={checking || (requiresPassphrase && !s.passphrase)}
              class="text-xs px-3 py-1.5 rounded-lg border border-border text-text-muted hover:text-text hover:border-vault/40 transition-colors disabled:opacity-50 disabled:cursor-not-allowed cursor-pointer inline-flex items-center gap-1.5 shrink-0">
              {#if checking}
                <InlineSpinner size="xs" />
                Checking…
              {:else}
                {preflight && fresh ? 'Re-check' : 'Run checks'}
              {/if}
            </button>
          </div>
          {#if s.preflightSig && s.preflightSig !== getUnitRestoreSig(unit)}
            <p class="mt-3 text-xs text-text-dim">Inputs changed since the last check. Run the checks again.</p>
          {:else if preflight}
            <ul class="mt-3 space-y-1.5">
              {#each preflight.checks as c (c.id)}
                <li class="flex items-start gap-2 text-xs">
                  <span class="mt-0.5 shrink-0 {c.status === 'ok' ? 'text-success' : c.status === 'fail' ? 'text-danger' : c.status === 'warn' ? 'text-warning' : 'text-text-dim'}">
                    {#if c.status === 'ok'}
                      <svg class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor" aria-label="passed"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="3" d={ICONS.check}/></svg>
                    {:else if c.status === 'fail'}
                      <svg class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor" aria-label="failed"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2.5" d={ICONS.close}/></svg>
                    {:else if c.status === 'warn'}
                      <svg class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor" aria-label="warning"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg>
                    {:else}
                      <svg class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor" aria-label="skipped"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M18 12H6"/></svg>
                    {/if}
                  </span>
                  <span class="text-text">{c.label}</span>
                  {#if c.detail}<span class="text-text-dim">· {c.detail}</span>{/if}
                </li>
              {/each}
            </ul>
            {#if !preflight.ok}
              <p class="text-xs text-danger mt-2">Resolve the failing checks above, then re-check before restoring.</p>
            {/if}
          {/if}
        </div>
      </div>
    {/each}

    <!-- Warning banner: says plainly what the current clearing setting does (#700). -->
    <div class="bg-warning/10 border border-warning/30 rounded-xl p-4 mb-6 flex items-start gap-3" data-testid="restore-warning">
      <svg aria-hidden="true" class="w-5 h-5 text-warning shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/>
      </svg>
      <div>
        {#if clearingUnits.length > 0}
          <p class="text-sm font-medium text-warning">This will delete files that are not in the backup</p>
          <p class="text-xs text-text-muted mt-0.5">
            Restoring replaces current files for
            <strong class="text-text">{selectedCount} selected item{selectedCount !== 1 ? 's' : ''}</strong>
            with the backup. Files at the restore locations listed above that are not in the backup will be deleted
            {#if clearingUnits.length < restoreUnits.length}for {listNames(clearingUnits.map(u => u.jobName))}{/if}.
          </p>
        {:else}
          <p class="text-sm font-medium text-warning">This will overwrite existing data</p>
          <p class="text-xs text-text-muted mt-0.5">
            Restoring writes the backup over current files for
            <strong class="text-text">{selectedCount} selected item{selectedCount !== 1 ? 's' : ''}</strong>.
            Files that are not in the backup are kept.
          </p>
        {/if}
      </div>
    </div>

    <!-- Actions bar -->
    <div class="flex items-center gap-4 flex-wrap">
      <button type="button" onclick={handleStartRestore}
        disabled={!canStartRestore}
        class="w-full sm:w-auto px-6 py-2.5 text-sm font-medium text-on-vault bg-vault hover:bg-vault-dark rounded-lg transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center justify-center gap-2 cursor-pointer">
        {#if isRestoreRunning}
          <InlineSpinner size="sm" />
          Restoring...
        {:else}
          <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.refresh}/></svg>
          Start Restore {restoreUnits.length > 1 ? `(${restoreUnits.length} Jobs)` : ''}
        {/if}
      </button>

      {#if isDeduplicated && restoreUnits.length === 1 && pointSupports(restoreUnits[0].point, 'mount', storageList, jobs)}
        <button type="button" onclick={() => doMount(restoreUnits[0])} disabled={mounting || isRestoreRunning || !!mountedSession}
          class="w-full sm:w-auto px-4 py-2.5 text-sm font-medium text-text bg-surface-3 hover:bg-surface-4 border border-border rounded-lg transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center justify-center gap-2 cursor-pointer">
          {#if mounting}
            <InlineSpinner size="sm" />
            Mounting…
          {:else}
            <svg aria-hidden="true" class="w-4 h-4 text-vault" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.folder}/></svg>
            Mount as Filesystem
          {/if}
        </button>
      {/if}

      {#if allUnitsPreflightFresh && !allUnitsPreflightPassing && !isRestoreRunning && !restoreUnits.some(u => u.point?.chain_status === 'broken')}
        <button type="button"
          disabled={!canRestoreAnyway}
          onclick={handleRestoreAnyway}
          class="text-xs text-text-dim hover:text-text underline cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed disabled:no-underline">
          Restore anyway
        </button>
      {:else if !isRestoreRunning && !allUnitsPreflightFresh && !restoreUnits.some(u => u.point?.chain_status === 'broken')}
        <button type="button" onclick={runAllPreflights} disabled={anyUnitPreflightRunning}
          class="text-xs text-text-dim hover:text-text underline cursor-pointer">
          Run all pre-flight checks to enable Start Restore
        </button>
      {/if}
    </div>

    {#if mountedSession}
      <div class="bg-surface-2 border border-hue-emerald-bg/40 rounded-xl p-4 mt-4 flex items-start justify-between gap-3">
        <div class="flex items-start gap-3">
          <svg aria-hidden="true" class="w-5 h-5 text-hue-emerald shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.check}/>
          </svg>
          <div>
            <p class="text-sm font-medium text-text">Backup mounted read-only</p>
            <p class="text-xs text-text-muted mt-1">Available at <code class="text-text font-mono bg-surface-3 px-1.5 py-0.5 rounded select-all">{mountedSession.mount_path}</code></p>
            {#if mountedSession.error}<p class="text-xs text-warning mt-1 break-words" data-testid="mount-warning">{mountedSession.error}</p>{/if}
          </div>
        </div>
        <div class="flex items-center gap-2">
          <button type="button" onclick={copyMountPath}
            class="text-xs px-2.5 py-1.5 rounded-lg border border-border bg-surface-3 hover:bg-surface-4 text-text transition-colors cursor-pointer">
            {mountCopy === 'copied' ? 'Copied' : 'Copy Path'}
          </button>
          {#if mountCopy === 'failed'}<span role="alert" class="text-xs text-danger">Select the path and copy it.</span>{/if}
        </div>
      </div>
    {/if}
    {#if mountError}
      <p class="text-xs text-danger font-medium mt-2">{mountError}</p>
    {/if}

    {#if isRestoreRunning}{@render restoreProgress()}{/if}

    <!-- Outcome Banner -->
    {#if restoreOutcome}
      <div class="mt-5 p-4 rounded-xl border flex items-start justify-between gap-3
        {restoreOutcome.status === 'completed' ? 'bg-success/10 border-success/30' : ['partial', 'cancelled'].includes(restoreOutcome.status) ? 'bg-warning/10 border-warning/30' : 'bg-danger/10 border-danger/30'}">
        <div class="flex items-start gap-3">
          {#if restoreOutcome.status === 'completed'}
            <svg aria-hidden="true" class="w-5 h-5 text-success shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.check}/>
            </svg>
            <div>
              <p class="text-sm font-semibold text-success">Restore completed successfully</p>
              <p class="text-xs text-text-muted mt-0.5">{restoreOutcome.done}/{restoreOutcome.total} items restored{restoreOutcome.sizeBytes ? ` · ${formatBytes(restoreOutcome.sizeBytes)}` : ''}</p>
            </div>
          {:else if restoreOutcome.status === 'partial' || restoreOutcome.status === 'cancelled'}
            <svg aria-hidden="true" class="w-5 h-5 text-warning shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/>
            </svg>
            <div>
              {#if restoreOutcome.status === 'cancelled'}
                <p class="text-sm font-semibold text-warning">Restore cancelled</p>
                <p class="text-xs text-text-muted mt-0.5">The restore location may be partly restored.</p>
              {:else}
                <p class="text-sm font-semibold text-warning">Restore completed with errors</p>
                <p class="text-xs text-text-muted mt-0.5">{restoreOutcome.done}/{restoreOutcome.total} items restored, {restoreOutcome.failed} failed{restoreOutcome.sizeBytes ? ` · ${formatBytes(restoreOutcome.sizeBytes)}` : ''}</p>
              {/if}
            </div>
          {:else}
            <svg aria-hidden="true" class="w-5 h-5 text-danger shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.close}/>
            </svg>
            <div>
              <p class="text-sm font-semibold text-danger">Restore failed</p>
              <p class="text-xs text-text-muted mt-0.5">{restoreOutcome.failed} of {restoreOutcome.total} item{restoreOutcome.total === 1 ? '' : 's'} failed to restore</p>
            </div>
          {/if}
        </div>
        <div class="flex items-center gap-2 shrink-0 flex-wrap justify-end">
          <!-- Next steps (#701): the run in History, and a retry of what did not restore. -->
          {#each outcomeRuns as run (run.runId)}
            <a href="#/history?run={run.runId}" data-testid="view-run"
              class="hit-target text-xs px-3 py-1.5 rounded-lg bg-surface-3 hover:bg-surface-4 text-text font-medium transition-colors">
              View run{outcomeRuns.length > 1 ? ` (${run.jobName})` : ''}
            </a>
          {/each}
          {#if restoreOutcome.status !== 'completed'}
            <button type="button" onclick={retryFailedItems} disabled={retrying}
              class="hit-target text-xs px-3 py-1.5 rounded-lg bg-surface-3 hover:bg-surface-4 text-text font-medium transition-colors cursor-pointer disabled:opacity-50">
              {retrying ? 'Finding failed items…' : 'Retry failed items'}
            </button>
          {/if}
          <button type="button" onclick={resetWizard}
            class="text-xs px-3 py-1.5 rounded-lg bg-surface-3 hover:bg-surface-4 text-text font-medium transition-colors cursor-pointer">
            Done
          </button>
          <button type="button" onclick={() => { restoreOutcome = null }}
            title="Dismiss notification" aria-label="Dismiss notification"
            class="p-1 text-text-dim hover:text-text rounded transition-colors cursor-pointer">
            <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.close}/></svg>
          </button>
        </div>
      </div>
    {/if}

    <!-- Live Restore Logs -->
    {#if restoreLogs.length > 0 || Array.from(unitRuns.values()).some(u => u.runId)}
      <div class="bg-surface-2 border border-border rounded-xl p-4 mt-4">
        <div class="flex items-center justify-between mb-2.5 flex-wrap gap-2">
          <div class="flex items-center gap-2">
            <svg aria-hidden="true" class="w-4 h-4 text-text-dim" fill="none" viewBox="0 0 24 24" stroke="currentColor">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ICONS.terminal}/>
            </svg>
            <span class="text-xs font-semibold text-text">Restore Log</span>
            {#if restoreLogs.length > 0}
              <span class="text-2xs px-1.5 py-0.5 rounded-full bg-surface-3 text-text-muted font-medium tabular-nums">{restoreLogs.length}</span>
            {/if}
          </div>
          {#if isRestoreRunning}
            <span class="flex items-center gap-1.5 text-2xs text-vault-text font-medium">
              <span class="w-1.5 h-1.5 rounded-full bg-vault animate-ping"></span>
              Live
            </span>
          {/if}
        </div>

        {#if retryError}<p role="alert" class="text-xs text-danger mb-2">{retryError}</p>{/if}
        {#if restoreUnits.length > 1 && Array.from(unitRuns.values()).some(u => u.runId)}
          <div class="flex items-center gap-1.5 mb-3 flex-wrap border-b border-border/50 pb-2">
            <span class="text-2xs text-text-dim mr-1">Log source:</span>
            {#each Array.from(unitRuns.values()).filter(u => u.runId) as u (u.jobId)}
              <button type="button" onclick={() => switchLogUnit(u)}
                class="text-xs px-2.5 py-1 rounded-lg transition-colors cursor-pointer {selectedLogUnitJobId === u.jobId ? 'bg-vault text-on-vault font-medium' : 'bg-surface-3 text-text-muted hover:text-text'}">
                {u.jobName}
              </button>
            {/each}
          </div>
        {/if}

        <div bind:this={logContainerEl} class="max-h-56 overflow-y-auto bg-surface border border-border rounded-lg p-3 font-mono text-xs space-y-1.5 select-text">
          {#if restoreLogs.length === 0}
            <p class="text-text-dim">Waiting for logs…</p>
          {:else}
            {#each restoreLogs as entry (entry.id)}
              <div class="flex items-baseline gap-2">
                <span class="text-text-dim text-2xs shrink-0 tabular-nums">{timeOnly(entry.ts)}</span>
                <span class="text-2xs px-1 py-0.5 rounded uppercase font-semibold shrink-0 {entry.level === 'error' ? 'bg-danger/20 text-danger' : entry.level === 'warn' ? 'bg-warning/20 text-warning' : 'bg-surface-3 text-text-muted'}">{entry.level}</span>
                <span class="text-text-muted break-all flex-1 {entry.level === 'error' ? 'text-danger' : ''}">{entry.message}</span>
              </div>
            {/each}
          {/if}
        </div>
      </div>
    {/if}
  {/if}
</div>

<ConfirmDialog
  show={confirmRestoreAnyway}
  title="Restore Despite Failed Checks"
  message="Pre-flight checks did not all pass. Restore anyway?"
  confirmLabel="Restore Anyway"
  confirmWord="RESTORE"
  confirmDisabled={!canRestoreAnyway}
  source={restoreAnywayContent.source}
  consequences={restoreAnywayContent.consequences}
  onconfirm={confirmRestoreAnywayNow}
  oncancel={() => confirmRestoreAnyway = false}
/>

<ConfirmDialog
  show={confirmClearingRestore}
  title="Restore and Delete Extra Files"
  message="Clearing is on, so files at these locations that are not in the backup are deleted. Start the restore?"
  confirmLabel="Start Restore"
  confirmWord="RESTORE"
  confirmDisabled={!canStartRestore}
  source={clearingRestoreContent.source}
  consequences={clearingRestoreContent.consequences}
  onconfirm={confirmClearingRestoreNow}
  oncancel={() => { confirmClearingRestore = false }}
/>

<ConfirmDialog
  show={stopTarget != null}
  title={`Stop Restore Run #${stopTarget?.runId ?? ''}`}
  message="Stopping can leave the restore location partly restored."
  confirmLabel="Stop restore"
  busy={sendingStop}
  busyLabel="Stopping…"
  source={stopTarget ? [{ label: 'Job', value: stopTarget.jobName || 'Unknown job' }] : []}
  onconfirm={stopRestore}
  oncancel={() => { stopTarget = null }}
/>
