<script>
  import JobChannelPicker from '../components/notifications/JobChannelPicker.svelte'
  import JobDeadMansSwitch from '../components/deadMansSwitch/JobDeadMansSwitch.svelte'
  import { createStepFocus } from '../lib/dialog.js'
  import { onMount, tick, untrack } from 'svelte'
  import { SvelteSet } from 'svelte/reactivity'
  import { api } from '../lib/api.js'
  import { buildApiRequest } from '../lib/runtime-config.js'
  import { onWsMessage } from '../lib/ws.svelte.js'
  import { getProgress, handleProgressMessage, restoreFromStatus, markJobActiveOptimistically, CHECKING_DESTINATIONS_PHASE } from '../lib/progress.svelte.js'
  import { isJobRunningOrQueued } from '../lib/job-active.js'
  import { verifyCostWarning } from '../lib/verify-cost.js'
  import VerifyCostWarning from '../components/VerifyCostWarning.svelte'
  import { describeSchedule, relTimeUntil, itemDisplayLabel } from '../lib/utils.js'
  import Modal from '../components/Modal.svelte'
  import ConfirmDialog from '../components/ConfirmDialog.svelte'
  import Toast from '../components/Toast.svelte'
  import Skeleton from '../components/Skeleton.svelte'
  import LoadError from '../components/LoadError.svelte'
  import EmptyState from '../components/EmptyState.svelte'
  import AnomalyBadge from '../components/AnomalyBadge.svelte'
  import { onBaselineUpdated, getAnomalyCounts, formatAnomalyTooltip } from '../lib/anomalies.svelte.js'
  import { getAnomalyEnabled } from '../lib/settings.svelte.js'
  import ItemPicker from '../components/ItemPicker.svelte'
  import ScheduleBuilder from '../components/ScheduleBuilder.svelte'
  import BackupModeSelector from '../components/BackupModeSelector.svelte'
  import ContainerOrderOptions from '../components/ContainerOrderOptions.svelte'
  import VMShutdownOptions from '../components/VMShutdownOptions.svelte'
  import DrillScheduleOptions from '../components/DrillScheduleOptions.svelte'
  import DrillImageInput from '../components/DrillImageInput.svelte'
  import DrillTargetSelect from '../components/DrillTargetSelect.svelte'
  import ContainerItemOverrides from '../components/ContainerItemOverrides.svelte'
  import SQLiteBackupToggle from '../components/SQLiteBackupToggle.svelte'
  import DatabaseDumpToggle from '../components/DatabaseDumpToggle.svelte'
  import SnapshotResumeOption from '../components/SnapshotResumeOption.svelte'
  import AutoUpdateOption from '../components/AutoUpdateOption.svelte'
  import ContainerImageDigestOption from '../components/ContainerImageDigestOption.svelte'
  import ScriptBrowser from '../components/ScriptBrowser.svelte'
  import TypePicker from '../components/TypePicker.svelte'
  import Tooltip from '../components/Tooltip.svelte'
  import RetryDelaysEditor from '../components/RetryDelaysEditor.svelte'
  import StorageForm from '../components/StorageForm.svelte'
  import TypedConfirmField from '../components/TypedConfirmField.svelte'
  import { snapshot, isDirty, createDialogHistory, guardUnload } from '../lib/unsaved.js'
  import { classifyJobDestinations, configuredSections, sectionSummaries, retentionSummary, retentionLimit, numberErrors, readFormMode, writeFormMode, nameFieldError, parseEditLink, parseRestorePointsLink } from '../lib/jobForm.js'
  import { getRawHash } from '../lib/router.svelte.js'
  import InlineSpinner from '../components/InlineSpinner.svelte'
  import JobRestorePoints from '../components/JobRestorePoints.svelte'
  import { ICONS, PAGE_ICONS } from '../lib/icons.js'
  import { isImportedHistoryJob, isReadOnlyLegacyDestination } from '../lib/imported-history.js'
  import Switch from '../components/Switch.svelte'
  import FlashDriveOptions from '../components/FlashDriveOptions.svelte'
  import FlashEncryptionWarning from '../components/FlashEncryptionWarning.svelte'
  import SecondaryDestinationsSection from '../components/SecondaryDestinationsSection.svelte'
  import { flashUnencrypted, isFlashItem } from '../lib/flash.js'
  import { hasKeyfile } from '../lib/keyfile.js'
  import { anySupports, appliesRetention, encryptionRefusal, jobDestinations, jobRefusal, serverManagesRetention, supports, targetRefusal } from '../lib/supports.js'
  import {
    supportsSecondaryDestinations,
    hydrateSecondaryDestinations,
    reconcilePrimaryChange,
    normalizeSecondaryDestinations,
    jobUsesStorageDest,
    secondaryDestinationNames,
    restorePointsLeftBehind,
  } from '../lib/multi-dest.js'

  let loading = $state(true)
  let jobs = $state([])
  let storageList = $state([])
  // Flash Drive items per job, for the unencrypted-Destination warning (#796).
  let flashItemsByJob = $state({})
  let writableStorageList = $derived(storageList.filter(d => !isReadOnlyLegacyDestination(d)))
  let showModal = $state(false)
  let editing = $state(null)
  let saving = $state(false)
  let runningJob = $state(null)
  let confirmDelete = $state({ show: false, id: 0, name: '', deleteFiles: false })
  let toast = $state({ message: '', type: 'info', key: 0 })
  let nextRuns = $state({})
  let editingNameId = $state(null)
  let editName = $state('')
  let dataLoadId = 0

  // Anomaly / baseline per-job data
  /** @type {Record<number, {sample_count: number}|null>} */
  let baselines = $state({})

  // Stale-item remediation (#119): items whose underlying container/VM/folder
  // no longer exists on the system (persisted missing_since on the job item).
  let staleItems = $state({})          // jobId -> array of stale job items (persisted missing_since)
  let remediating = $state(null)       // the job currently shown in the remediation dialog (or null)
  let remediateBusy = $state(false)

  // Count open anomalies per job from shared state
  /** @type {(jobId: number) => { critical: number, warning: number, info: number }} */
  function jobAnomalyCounts(jobId) {
    return getAnomalyCounts({ scope_kind: 'job', scope_id: jobId })
  }

  function baselineSamples(jobId) {
    return baselines[jobId]?.sample_count ?? 0
  }

  function jobStaleCount(jobId) {
    return (staleItems[jobId] || []).length
  }

  // Find / filter / sort toolbar (Direction 3). All client-side over the
  // already-loaded jobs list, so no extra requests.
  let search = $state('')
  let statusFilter = $state('all') // 'all' | 'enabled' | 'disabled'
  let storageFilter = $state(0) // 0 = all destinations, else storage_dest_id
  let sortBy = $state('name') // 'name' | 'next' | 'created'

  let filtersActive = $derived(
    search.trim() !== '' || statusFilter !== 'all' || storageFilter !== 0
  )

  let filteredJobs = $derived.by(() => {
    const q = search.trim().toLowerCase()
    const out = jobs.filter(j => {
      if (isImportedHistoryJob(j)) return false
      if (statusFilter === 'enabled' && !j.enabled) return false
      if (statusFilter === 'disabled' && j.enabled) return false
      if (storageFilter !== 0 && !jobUsesStorageDest(j, storageFilter)) return false
      if (q && !(`${j.name} ${j.description || ''}`.toLowerCase().includes(q))) return false
      return true
    })
    const byName = (a, b) => a.name.localeCompare(b.name, undefined, { sensitivity: 'base' })
    out.sort((a, b) => {
      if (sortBy === 'created') return new Date(b.created_at) - new Date(a.created_at)
      if (sortBy === 'next') {
        const na = nextRuns[String(a.id)], nb = nextRuns[String(b.id)]
        if (!na && !nb) return byName(a, b)
        if (!na) return 1 // jobs without a next run sort last
        if (!nb) return -1
        return new Date(na) - new Date(nb)
      }
      return byName(a, b)
    })
    return out
  })

  function clearFilters() {
    search = ''
    statusFilter = 'all'
    storageFilter = 0
  }

  // Bulk selection. Selection and the select-all toggle operate on the
  // currently filtered set, so you can (e.g.) filter to Disabled and bulk
  // enable just those.
  let selectedJobs = $state(new SvelteSet())
  let bulkRunning = $state(false)

  let allSelected = $derived(
    filteredJobs.length > 0 && filteredJobs.every(j => selectedJobs.has(j.id))
  )
  // How many of the currently visible (filtered) jobs are selected — keeps the
  // "Select all (n/total)" numerator consistent with its filtered denominator.
  let selectedVisibleCount = $derived(filteredJobs.filter(j => selectedJobs.has(j.id)).length)

  function toggleSelectJob(id) {
    const next = new SvelteSet(selectedJobs)
    if (next.has(id)) next.delete(id)
    else next.add(id)
    selectedJobs = next
  }

  function toggleSelectAll() {
    if (allSelected) {
      selectedJobs = new SvelteSet()
    } else {
      selectedJobs = new SvelteSet(filteredJobs.map(j => j.id))
    }
  }

  // Runs one action on each Job and reports how many it changed. Jobs that
  // failed stay selected, and the list always shows what is left (#1052).
  async function bulkApply(ids, action, done) {
    bulkRunning = true
    try {
      const results = await Promise.allSettled(ids.map(action))
      const failed = ids.filter((_id, i) => results[i].status === 'rejected')
      const count = ids.length - failed.length
      confirmBulkDelete = false
      if (failed.length > 0) {
        const names = failed.map(id => jobs.find(j => j.id === id)?.name || `Job ${id}`).join(', ')
        const reason = results.find(r => r.status === 'rejected').reason?.message || 'unknown error'
        showToast(`${count} of ${ids.length} jobs ${done}. Failed: ${names} (${reason})`, 'error')
      } else {
        showToast(`${count} job${count !== 1 ? 's' : ''} ${done}`, 'success')
      }
      selectedJobs = new SvelteSet(failed)
      await loadData()
    } finally {
      bulkRunning = false
    }
  }

  function bulkEnable(enable) {
    const ids = jobs.filter(j => selectedJobs.has(j.id) && j.enabled !== enable).map(j => j.id)
    return bulkApply(ids, id => api.patchJob(id, { enabled: enable }), enable ? 'enabled' : 'disabled')
  }

  function bulkRun() {
    return bulkApply([...selectedJobs], id => api.runJob(id), 'queued')
  }

  let confirmBulkDelete = $state(false)

  function bulkDelete() {
    return bulkApply([...selectedJobs], id => api.deleteJob(id, false), 'deleted')
  }

  let bulkNames = $derived(jobs.filter(j => selectedJobs.has(j.id)).map(j => ({ name: j.name, hidden: !filteredJobs.includes(j) })))

  // Wizard step
  const WIZARD_STEPS = [{ n: 1, label: 'What' }, { n: 2, label: 'Where & when' }, { n: 3, label: 'How' }, { n: 4, label: 'Name & review' }]
  let step = $state(1)
  let wizardForm = $state(null)
  // Reset while closed, so the step a create/edit/duplicate opens on is not a change.
  const trackWizardStep = createStepFocus()
  $effect(() => {
    if (showModal && !expressMode) trackWizardStep(step, () => wizardForm)
    else trackWizardStep.reset()
  })
  const totalSteps = 4
  // The full form renders every option of the editor on one scrollable page,
  // section by section, for power users (#207, #712). The step-by-step wizard
  // stays the default for new jobs; the user's last choice is remembered.
  let expressMode = $state(false)

  function setFormMode(full) {
    expressMode = full
    writeFormMode(full ? 'full' : 'steps')
  }

  const uid = $props.id()

  // Validation hints wait until the user tries to move on (#688): an empty
  // step 1 is where every new job starts, not a mistake.
  let attempted = $state(false)
  $effect(() => {
    void step
    void expressMode
    attempted = false
  })

  // Inline error under Job Name for a server-side name problem (#688).
  let nameError = $state('')

  // The name follows the suggestion until the user types one (#715), so the
  // review step never shows a blank name behind a value-like placeholder.
  let nameTouched = $state(false)

  // ---- Unsaved changes (#687) ----
  let baseline = $state(null)
  let confirmDiscard = $state(false)
  const wizardHistory = createDialogHistory()

  function markClean() {
    invalidDrillImages.clear()
    baseline = null
    tick().then(() => { baseline = snapshot(form) })
  }

  let wizardDirty = $derived(showModal && isDirty(baseline, form))

  // Escape, the X, Cancel and Back all come here.
  function requestCloseWizard() {
    if (saving) return
    if (wizardDirty) {
      confirmDiscard = true
      return
    }
    showModal = false
  }

  // Close one at a time, so focus unwinds through both to the opener.
  async function discardWizard() {
    confirmDiscard = false
    await tick()
    showModal = false
  }

  function onWizardBack() {
    // Add Storage sits over the wizard: Back closes it first (#687).
    if (addingStorage) {
      wizardHistory.keepOpen(onWizardBack)
      requestCloseAddStorage()
      return
    }
    if (wizardDirty || saving) {
      // The entry is gone; put it back so the next Back still closes the dialog.
      wizardHistory.keepOpen(onWizardBack)
      if (!saving) confirmDiscard = true
      return
    }
    showModal = false
  }

  $effect(() => {
    if (showModal) wizardHistory.open(onWizardBack)
    else wizardHistory.close()
  })

  // Adding a destination from step 2 keeps the draft: the storage form opens
  // over the wizard instead of navigating away.
  let addingStorage = $state(false)
  let addStorageDirty = $state(false)
  let confirmDiscardStorage = $state(false)
  function requestCloseAddStorage() {
    if (addStorageDirty) {
      confirmDiscardStorage = true
      return
    }
    addingStorage = false
  }
  // Close one at a time, so focus unwinds through both to the opener.
  async function discardAddStorage() {
    confirmDiscardStorage = false
    addStorageDirty = false
    await tick()
    addingStorage = false
  }
  async function onStorageAdded(dest) {
    addStorageDirty = false
    addingStorage = false
    try {
      storageList = (await api.listStorage()) || storageList
    } catch {
      // The new destination is still selectable once the list reloads.
    }
    const refusal = dest ? targetRefusal(dest, 'primary', form) : ''
    if (dest?.id && !refusal) form.storage_dest_id = dest.id
    if (refusal) showToast(`Storage destination added, but this job cannot use it: it ${refusal}`, 'warning')
    else showToast('Storage destination added', 'success')
  }

  // Form state
  let form = $state(defaultForm())
  let canUseSecondaryDestinations = $derived(supportsSecondaryDestinations(editing))
  // Where the edited Job's Restore Points are stored, and the Destinations it
  // targeted when the form opened (#857): a change that drops one of those
  // warns that its Restore Points stay behind.
  let heldRestorePoints = $state({ jobId: 0, held: [], saved: [] })
  let restorePointsLeft = $derived(
    editing && editing.id === heldRestorePoints.jobId
      ? restorePointsLeftBehind(heldRestorePoints.held, form.storage_dest_id, form.secondary_destinations, storageList, heldRestorePoints.saved)
      : [],
  )

  // If the user switches Primary Destination to one already listed as a
  // Secondary Destination, drop that duplicate Secondary automatically (#803).
  $effect(() => {
    const primaryId = Number(form.storage_dest_id || 0)
    if (primaryId > 0 && Array.isArray(form.secondary_destinations) &&
        form.secondary_destinations.some((d) => Number(d?.storage_dest_id || 0) === primaryId)) {
      form.secondary_destinations = reconcilePrimaryChange(form.secondary_destinations, primaryId)
    }
  })

  // LTR retention preview state (Feature C). Recomputed via a debounced
  // effect whenever any keep_* field changes on an editing job. Inactive
  // for new-job mode (no restore points to preview against yet).
  let retentionPreview = $state(null)
  let retentionPreviewLoading = $state(false)
  let retentionPreviewError = $state('')
  let retentionPreviewTimer = null

  let ltrActive = $derived(
    (form.keep_latest || 0) + (form.keep_daily || 0) + (form.keep_weekly || 0) +
    (form.keep_monthly || 0) + (form.keep_yearly || 0) > 0
  )

  // Feature A: friendly verify schedule. The backend still stores a cron
  // string in form.verify_schedule (empty = disabled). The checkbox below
  // toggles between empty (off) and a sensible default (Sunday 04:00).
  let verifyEnabled = $derived((form.verify_schedule || '').trim() !== '')

  // Per-backup verification reads the backup back from the destination, which
  // is costly over the network (#457).
  let verifyCost = $derived(verifyCostWarning(storageList, form.storage_dest_id, form.verify_backup))
  // Advanced options start collapsed (#886), but the remote verification cost
  // warning must still be seen (#457): open its section when it appears.
  let verificationDetails = $state(/** @type {HTMLDetailsElement | undefined} */ (undefined))
  $effect(() => {
    if (verifyCost && verificationDetails) verificationDetails.open = true
  })
  function toggleVerifyEnabled(e) {
    if (e.currentTarget.checked) {
      form.verify_schedule = form.verify_schedule || '0 4 * * 0'
    } else {
      form.verify_schedule = ''
    }
  }

  // Scheduled full backups for incremental/differential chains (issue #322).
  // Same shape as the verify schedule: a cron string in the form, empty means
  // disabled. It only applies to a chain, so switching back to Full clears it
  // — the server drops it too, and leaving it set would misreport the job.
  let fullBackupEnabled = $derived((form.full_backup_schedule || '').trim() !== '')
  function toggleFullBackupEnabled(e) {
    if (e.currentTarget.checked) {
      form.full_backup_schedule = form.full_backup_schedule || '0 4 * * 0'
    } else {
      form.full_backup_schedule = ''
    }
  }

  $effect(() => {
    if (form.backup_type_chain === 'full' && form.full_backup_schedule) {
      form.full_backup_schedule = ''
    }
  })

  $effect(() => {
    // Re-trigger on any keep_* change.
    const policy = {
      keep_latest: form.keep_latest || 0,
      keep_daily: form.keep_daily || 0,
      keep_weekly: form.keep_weekly || 0,
      keep_monthly: form.keep_monthly || 0,
      keep_yearly: form.keep_yearly || 0,
    }
    if (!editing || !ltrActive) {
      retentionPreview = null
      retentionPreviewError = ''
      return
    }
    if (retentionPreviewTimer) clearTimeout(retentionPreviewTimer)
    retentionPreviewTimer = setTimeout(async () => {
      retentionPreviewLoading = true
      retentionPreviewError = ''
      try {
        retentionPreview = await api.getRetentionPreview(editing.id, policy)
      } catch (e) {
        retentionPreviewError = e?.message || 'request failed'
        retentionPreview = null
      } finally {
        retentionPreviewLoading = false
      }
    }, 300)
  })

  function defaultForm() {
    return {
      name: '',
      description: '',
      enabled: true,
      schedule: '0 2 * * *',
      backup_type_chain: 'full',
      retention_count: 5,
      retention_days: 30,
      keep_latest: 0,
      keep_daily: 0,
      keep_weekly: 0,
      keep_monthly: 0,
      keep_yearly: 0,
      verify_schedule: '',
      drill_schedule: '',
      full_backup_schedule: '',
      verify_mode: 'quick',
      compression: 'zstd',
      compression_level: '',
      container_mode: 'one_by_one',
      vm_mode: 'snapshot',
      pre_script: '',
      post_script: '',
      notify_on: 'failure',
      notification_channel_ids: [],
      verify_backup: true,
      adaptive_enabled: false,
      auto_include_containers: false,
      // Container orchestration (#798): new Jobs follow the Unraid Docker tab.
      container_order: 'unraid',
      respect_autostart_delays: true,
      default_stop_timeout_seconds: 0,
      // Snapshot-and-Resume is opt-in (#799).
      snapshot_resume: false,
      // Post-backup container auto-update is opt-in (#801).
      auto_update_containers: false,
      auto_update_observe_seconds: 30,
      // Digest-only container images for Classic Destinations is opt-in (#665).
      container_image_digest_only: false,
      // Cold VM backups (#836): wait 5 minutes, then force a power-off.
      vm_shutdown_timeout_seconds: 300,
      vm_shutdown_failure_policy: 'force',
      encryption: 'none',
      storage_dest_id: 0,
      secondary_destinations: [],
      retry_max_override: '',
      retry_delays_override: '',
      anomaly_sensitivity: '',
      max_parallel_uploads: 3,
      items: [],
      selectedTypes: [],
    }
  }

  // Retry-override JSON validation used to live here; the RetryDelaysEditor
  // component now handles parsing/serialising and only ever emits a valid
  // JSON array string (or '' for "use the global default"), so no client-side
  // validator is needed any more.

  const vmRestoreVerifyModes = [
    {
      value: 'running',
      label: 'Running State Only',
      description: 'Finish restore once libvirt reports the guest is running again.',
    },
    {
      value: 'guest_agent',
      label: 'QEMU Guest Agent',
      description: 'Wait for the guest agent to answer after the VM starts. Best when qemu-guest-agent is installed.',
    },
    {
      value: 'tcp',
      label: 'TCP Service',
      description: 'Wait for a TCP service such as SSH or Home Assistant to accept connections.',
    },
  ]

  function deriveTypesFromItems(items) {
    // eslint-disable-next-line svelte/prefer-svelte-reactivity -- local Set used only for de-duplication, not reactive state
    const types = new Set()
    for (const item of items) {
      if (item.item_type === 'container') types.add('containers')
      else if (item.item_type === 'vm') types.add('vms')
      else if (item.item_type === 'folder') {
        const s = parseItemSettings(item)
        if (s.preset === 'flash') types.add('flash')
        else types.add('folders')
      }
      else if (item.item_type === 'plugin') types.add('plugins')
      else if (item.item_type === 'zfs') types.add('zfs')
    }
    return [...types]
  }

  function parseItemSettings(item) {
    if (!item?.settings) return {}
    if (typeof item.settings === 'object') return item.settings
    try {
      return JSON.parse(item.settings)
    } catch {
      return {}
    }
  }

  function getVMRestoreVerifySettings(item) {
    const settings = parseItemSettings(item)
    return {
      mode: settings.restore_verify_mode || 'running',
      timeout: settings.restore_verify_timeout_seconds || 120,
      host: settings.restore_verify_tcp_host || '',
      port: settings.restore_verify_tcp_port ? String(settings.restore_verify_tcp_port) : '',
    }
  }

  function updateVMRestoreVerifySetting(itemName, key, rawValue) {
    form = {
      ...form,
      items: form.items.map((item) => {
        if (item.item_type !== 'vm' || item.item_name !== itemName) return item

        const settings = { ...parseItemSettings(item) }
        const value = rawValue == null ? '' : rawValue

        if (key === 'restore_verify_mode') {
          if (!value || value === 'running') {
            delete settings.restore_verify_mode
            delete settings.restore_verify_timeout_seconds
            delete settings.restore_verify_tcp_host
            delete settings.restore_verify_tcp_port
          } else {
            settings.restore_verify_mode = value
          }
        } else if (key === 'restore_verify_timeout_seconds') {
          if (value === '') delete settings.restore_verify_timeout_seconds
          else settings.restore_verify_timeout_seconds = Number.parseInt(value, 10)
        } else if (key === 'restore_verify_tcp_port') {
          if (value === '') delete settings.restore_verify_tcp_port
          else settings.restore_verify_tcp_port = Number.parseInt(value, 10)
        } else if (key === 'restore_verify_tcp_host') {
          if (!String(value).trim()) delete settings.restore_verify_tcp_host
          else settings.restore_verify_tcp_host = String(value).trim()
        }

        return { ...item, settings: JSON.stringify(settings) }
      }),
    }
  }

  function getVMRestoreVerifyError(item) {
    const verify = getVMRestoreVerifySettings(item)
    if (!['running', 'guest_agent', 'tcp'].includes(verify.mode)) {
      return `${item.item_name}: unsupported VM restore verification mode`
    }
    if (verify.mode !== 'running') {
      const timeout = Number.parseInt(String(verify.timeout), 10)
      if (!Number.isInteger(timeout) || timeout < 1) {
        return `${item.item_name}: verification timeout must be at least 1 second`
      }
    }
    if (verify.mode === 'tcp') {
      const port = Number.parseInt(String(verify.port), 10)
      if (!Number.isInteger(port) || port < 1 || port > 65535) {
        return `${item.item_name}: TCP readiness requires a port between 1 and 65535`
      }
    }
    return ''
  }

  // Reads the disk-format capability a VM item carries from discovery.
  // supportsIncremental is only true when the backend positively detected
  // qcow2 disks; a known non-qcow2 format ('raw'/'mixed') blocks incremental.
  // Missing/'unknown' formats (legacy items, detection failures) do NOT block —
  // the engine still downgrades to full safely.
  function getVMDiskFormat(item) {
    const settings = parseItemSettings(item)
    const format = settings.disk_format || 'unknown'
    const supportsIncremental = settings.supports_incremental === true
    return {
      format, // display only
      supportsIncremental,
      // Trust the backend's incremental-support decision; only skip the
      // restriction when the format is genuinely unknown (legacy items or a
      // detection failure) so we don't over-restrict a capable VM.
      blocksIncremental: format !== 'unknown' && !supportsIncremental,
    }
  }

  function getExclusionPaths(item) {
    const settings = parseItemSettings(item)
    return Array.isArray(settings.exclude_paths) ? settings.exclude_paths : []
  }

  // Exclusions the backend recommends for a folder item (e.g. .Recycle.Bin when
  // the Unraid Recycle Bin plugin is detected). Only fresh discovery carries these.
  function getRecommendedExclusions(item) {
    const settings = parseItemSettings(item)
    return Array.isArray(settings.recommended_exclusions) ? settings.recommended_exclusions : []
  }

  function getDatabaseDump(item) {
    return parseItemSettings(item).database_dump === true
  }

  // Vault reports which containers it recognises as a database server during
  // discovery, so the toggle only appears where a dump can actually be taken.
  function isDatabaseContainer(item) {
    const kind = parseItemSettings(item).database_kind
    return typeof kind === 'string' && kind !== ''
  }

  function getDatabaseKind(item) {
    return parseItemSettings(item).database_kind || ''
  }

  function updateDatabaseDump(itemType, itemName, enabled) {
    form = {
      ...form,
      items: form.items.map((item) => {
        if (item.item_type !== itemType || item.item_name !== itemName) return item
        const settings = { ...parseItemSettings(item) }
        if (enabled) {
          settings.database_dump = true
        } else {
          delete settings.database_dump
          invalidDrillImages.delete(itemName)
        }
        return { ...item, settings: JSON.stringify(settings) }
      }),
    }
  }

  // Per-container orchestration overrides (#798). A null value removes the
  // key so the Job default applies.
  // Containers whose Restore Drill image field holds text that is not an
  // image name (#855). The field keeps the stored image until it is fixed, so
  // saving is refused rather than silently keeping the old one.
  const invalidDrillImages = new SvelteSet()
  function setDrillImageValidity(itemName, valid) {
    if (valid) invalidDrillImages.delete(itemName)
    else invalidDrillImages.add(itemName)
  }
  let drillImageError = $derived.by(() => {
    const bad = form.items.find((i) => i.item_type === 'container' && invalidDrillImages.has(i.item_name) && parseItemSettings(i).database_dump)
    return bad ? `Fix the Restore Drill image for ${bad.item_name}: use an image name such as postgres:16, or an image ID` : ''
  })

  // Designated Drill Targets (#856), offered per database container item.
  let drillTargets = $state(/** @type {Array<{ container_name: string, db_kind: string }>} */ ([]))
  // Why the targets could not be loaded: a failed load is not "no targets".
  let drillTargetsError = $state('')
  function loadDrillTargets() {
    drillTargetsError = ''
    return api.getRecoveryDrills?.()
      .then((r) => { drillTargets = r?.drill_targets || [] })
      .catch((/** @type {any} */ e) => { drillTargetsError = e?.message || 'request failed' })
  }
  // A Drill Target cannot be a Job item: drills replace its data (#856).
  const drillTargetBlocks = $derived(Object.fromEntries(drillTargets.map((t) => [
    t.container_name,
    'Drill target: Restore Drills replace its data, so a Job cannot back it up. Remove it as a drill target in Disaster Recovery first.',
  ])))

  function updateContainerOverrides(itemName, patch) {
    form = {
      ...form,
      items: form.items.map((item) => {
        if (item.item_type !== 'container' || item.item_name !== itemName) return item
        const settings = { ...parseItemSettings(item) }
        for (const [key, value] of Object.entries(patch)) {
          if (value === null || value === false) delete settings[key]
          else settings[key] = value
        }
        return { ...item, settings: JSON.stringify(settings) }
      }),
    }
  }

  // SQLite Online Backup (#791). null returns the item to its default (on for
  // a container kept running, off otherwise); true/false store an override.
  function updateSQLiteBackup(itemType, itemName, value) {
    form = {
      ...form,
      items: form.items.map((item) => {
        if (item.item_type !== itemType || item.item_name !== itemName) return item
        const settings = { ...parseItemSettings(item) }
        if (value === null) delete settings.sqlite_online_backup
        else settings.sqlite_online_backup = value
        return { ...item, settings: JSON.stringify(settings) }
      }),
    }
  }

  function updateExclusionPaths(itemType, itemName, paths) {
    form = {
      ...form,
      items: form.items.map((item) => {
        if (item.item_type !== itemType || item.item_name !== itemName) return item

        const settings = { ...parseItemSettings(item) }
        if (paths.length === 0) {
          delete settings.exclude_paths
        } else {
          settings.exclude_paths = paths
        }

        return { ...item, settings: JSON.stringify(settings) }
      }),
    }
  }

  function showToast(message, type = 'info') {
    toast = { message, type, key: toast.key + 1 }
  }

  onMount(() => {
    loadData().then(openEditFromLink).then(openRestorePointsFromLink)
    loadDrillTargets()
    // Feed the shared progress store so the per-row Cancel control knows
    // which job is running/queued even when Dashboard was never opened.
    api.getRunnerStatus().then(s => restoreFromStatus(s)).catch(() => {})
    let configReload
    const unsubWs = onWsMessage((msg) => {
      handleProgressMessage(msg)
      if (msg.type === 'job_run_started' || msg.type === 'job_run_completed' || msg.type === 'import_completed' || msg.type === 'stale_items_detected') {
        loadData()
      } else if (msg.type === 'config_changed') {
        // A bulk change sends one event per Job.
        clearTimeout(configReload)
        configReload = setTimeout(loadData, 250)
      } else if (msg.type === 'job_cleanup_complete') {
        // Outcome of the background backup-file sweep after delete-with-files (#111).
        const left = [msg.kept && `${msg.kept} kept on Proxmox Backup Server`, msg.not_found && `${msg.not_found} not found there`].filter(Boolean)
        showToast(left.length
          ? `Cleanup for "${msg.job_name}" finished: ${left.join(', ')} (see Activity Log)`
          : `Backup files for "${msg.job_name}" deleted`, left.length ? 'warning' : 'success')
      } else if (msg.type === 'job_cleanup_failed') {
        showToast(`Failed to delete backup files for "${msg.job_name}" – files may remain on storage (see Activity Log)`, 'error')
      }
    })
    const unsubBaseline = onBaselineUpdated((data) => {
      if (data?.job_id && data?.baseline) {
        baselines = { ...baselines, [data.job_id]: data.baseline }
      }
    })
    const stopUnloadGuard = guardUnload(() => wizardDirty)
    return () => { clearTimeout(configReload); unsubWs(); unsubBaseline(); stopUnloadGuard(); wizardHistory.destroy() }
  })

  // Silent refresh: keep the existing table on screen while data reloads in
  // the background. Only the very first load (empty table) shows skeletons —
  // every later refresh updates the keyed rows in place, so a Run Now click
  // never blanks the page into a skeleton flash.
  let loadError = $state('')

  async function loadData() {
	const loadId = ++dataLoadId
    loading = jobs.length === 0
    try {
      const [details, s, nr] = await Promise.all([api.listJobs(true), api.listStorage(), api.getNextRuns()])
	  if (loadId !== dataLoadId) return
      loadError = ''
      const baselineMap = {}
      const staleMap = {}
      const flashMap = {}
      jobs = (details || [])
        .filter((job) => !isImportedHistoryJob(job))
        .map(({ items = [], baseline, ...job }) => {
          baselineMap[job.id] = baseline || { job_id: job.id, sample_count: 0 }
          staleMap[job.id] = items.filter(item => item.missing_since)
          flashMap[job.id] = items.filter(isFlashItem)
          return job
        })
	  storageList = s || []
	  nextRuns = nr || {}
      baselines = baselineMap
      staleItems = staleMap
      flashItemsByJob = flashMap
    } catch (e) {
	  if (loadId === dataLoadId) {
        loadError = e.message || 'Request failed'
        showToast(e.message, 'error')
      }
    } finally {
	  if (loadId === dataLoadId) loading = false
	}
  }

  function openRemediate(job) {
    remediating = job
  }

  async function refreshStaleForJob(jobId) {
    try {
      const d = await api.getJob(jobId)
      staleItems = { ...staleItems, [jobId]: (d.items || []).filter((it) => it.missing_since) }
    } catch { /* ignore */ }
  }

  async function removeStaleItem(job, item) {
    remediateBusy = true
    try {
      await api.deleteJobItem(job.id, item.id)
      await refreshStaleForJob(job.id)
      showToast(`Removed ${item.item_name} from ${job.name}`, 'success')
      if (jobStaleCount(job.id) === 0) remediating = null
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      remediateBusy = false
    }
  }

  async function removeAllStale(job) {
    remediateBusy = true
    try {
      const res = await api.removeStaleItems(job.id)
      await refreshStaleForJob(job.id)
      showToast(`Removed ${res?.count ?? 0} missing item(s) from ${job.name}`, 'success')
      remediating = null
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      remediateBusy = false
    }
  }

  function openCreate() {
    editing = null
    form = defaultForm()
    // Fresh session: let recommended exclusions auto-apply again for re-added items.
    autoAppliedRecommended.clear()
    form.storage_dest_id = writableStorageList.find((d) => supports(d, 'primary'))?.id ?? 0
    step = 1
    expressMode = readFormMode() === 'full'
    nameError = ''
    nameTouched = false
    lastSuggested = ''
    showModal = true
    markClean()
  }

  // A link such as #/jobs?edit=12&item=plex, from a History error that suggests
  // excluding a path, opens that job's editor at the item's exclusions (#711).
  async function openEditFromLink() {
    const link = parseEditLink(getRawHash())
    if (!link) return
    history.replaceState(history.state, '', '#/jobs')
    if (!jobs.some((j) => j.id === link.jobId)) {
      showToast('That job no longer exists', 'warning')
      return
    }
    await openEdit(link.jobId)
    if (!link.item) return
    // Exclusions render on the full form, whatever layout the user prefers;
    // this shows it for this edit only and leaves the saved preference alone.
    expressMode = true
    await tick()
    const field = document.getElementById(`${uid}-cexcl-${link.item}`) ?? document.getElementById(`${uid}-fexcl-${link.item}`)
    if (!field) {
      showToast(`${link.item} is no longer in this job`, 'warning')
      return
    }
    const section = field.closest('details')
    if (section) section.open = true
    field.scrollIntoView({ block: 'center' })
    field.focus()
  }

  // Jobs whose Restore Points list is open (#936). A link such as
  // #/jobs?restore-points=12, from restore wizard step 2, opens one.
  let restorePointsOpen = $state(new SvelteSet())

  function toggleRestorePoints(id) {
    if (restorePointsOpen.has(id)) restorePointsOpen.delete(id)
    else restorePointsOpen.add(id)
  }

  async function openRestorePointsFromLink() {
    const link = parseRestorePointsLink(getRawHash())
    if (!link) return
    history.replaceState(history.state, '', '#/jobs')
    if (!jobs.some((j) => j.id === link.jobId)) {
      showToast('That job no longer exists', 'warning')
      return
    }
    restorePointsOpen.add(link.jobId)
    await tick()
    document.getElementById(`${uid}-rp-${link.jobId}`)?.scrollIntoView({ block: 'start' })
  }

  async function openEdit(id) {
    try {
      const data = await api.getJob(id)
      editing = data.job
      heldRestorePoints = {
        jobId: data.job.id,
        held: data.restore_point_destinations || [],
        saved: [data.job.storage_dest_id, ...(data.job.secondary_destinations || []).map((d) => d.storage_dest_id)],
      }
      form = {
        name: data.job.name || '',
        description: data.job.description || '',
        enabled: data.job.enabled ?? true,
        // An empty schedule is a manual-only job and must stay empty (#682).
        schedule: data.job.schedule ?? '',
        backup_type_chain: data.job.backup_type_chain || 'full',
        retention_count: data.job.retention_count ?? 5,
        retention_days: data.job.retention_days ?? 30,
        keep_latest: data.job.keep_latest || 0,
        keep_daily: data.job.keep_daily || 0,
        keep_weekly: data.job.keep_weekly || 0,
        keep_monthly: data.job.keep_monthly || 0,
        keep_yearly: data.job.keep_yearly || 0,
        verify_schedule: data.job.verify_schedule || '',
        drill_schedule: data.job.drill_schedule || '',
        full_backup_schedule: data.job.full_backup_schedule || '',
        verify_mode: data.job.verify_mode || 'quick',
        compression: data.job.compression || 'zstd',
        compression_level: data.job.compression_level || '',
        container_mode: data.job.container_mode || 'one_by_one',
        // Read the saved VM backup mode so editing a job preserves the user's
        // choice (snapshot vs cold). Falls back to 'snapshot' for jobs created
        // before this column existed.
        vm_mode: data.job.vm_mode || 'snapshot',
        pre_script: data.job.pre_script || '',
        post_script: data.job.post_script || '',
        notify_on: data.job.notify_on || 'failure',
        notification_channel_ids: [...(data.job.notification_channel_ids || [])],
        verify_backup: data.job.verify_backup ?? true,
        adaptive_enabled: data.job.adaptive_enabled ?? false,
        auto_include_containers: data.job.auto_include_containers ?? false,
        container_order: data.job.container_order || 'custom',
        respect_autostart_delays: data.job.respect_autostart_delays ?? false,
        default_stop_timeout_seconds: data.job.default_stop_timeout_seconds || 0,
        snapshot_resume: data.job.snapshot_resume ?? false,
        auto_update_containers: data.job.auto_update_containers ?? false,
        auto_update_observe_seconds: data.job.auto_update_observe_seconds || 30,
        container_image_digest_only: data.job.container_image_digest_only ?? false,
        vm_shutdown_timeout_seconds: data.job.vm_shutdown_timeout_seconds || 300,
        vm_shutdown_failure_policy: data.job.vm_shutdown_failure_policy || 'force',
        encryption: data.job.encryption || 'none',
        storage_dest_id: data.job.storage_dest_id || 0,
        secondary_destinations: hydrateSecondaryDestinations(data.job),
        // Backend uses null to mean "fall back to the global default". The
        // form keeps them as strings so the inputs bind cleanly; we round
        // trip them back to null on save when blank.
        retry_max_override: data.job.retry_max_override == null ? '' : String(data.job.retry_max_override),
        retry_delays_override: data.job.retry_delays_override == null ? '' : String(data.job.retry_delays_override),
        anomaly_sensitivity: data.job.anomaly_sensitivity || '',
        max_parallel_uploads: data.job.max_parallel_uploads || 3,
        items: data.items || [],
        selectedTypes: deriveTypesFromItems(data.items || []),
      }
      // Edit session: mark every already-saved folder item as already-applied so
      // the auto-load effect never re-derives recommended exclusions over the
      // user's saved choices (recommended_exclusions can persist verbatim in an
      // item's settings, so a removed .Recycle.Bin must not snap back on edit).
      autoAppliedRecommended.clear()
      for (const it of (data.items || [])) {
        if (it.item_type === 'folder') autoAppliedRecommended.add(it.item_name)
      }
      step = 1
      // Editing opens on the full form, so one change is one scroll away
      // (#712), unless the user prefers the step-by-step view.
      expressMode = readFormMode() !== 'steps'
      nameError = ''
      nameTouched = true
      showModal = true
      markClean()
    } catch (e) {
      showToast(e.message, 'error')
    }
  }

  // The other advisories have their own notice in the editor.
  function scriptWarnings(saved) {
    return (saved?.advisories || []).filter((a) => a.code === 'script_unusable').map((a) => a.message)
  }

  // Set when the Job was saved elsewhere since this editor opened (#1046).
  let saveConflict = $state(null)

  async function saveJob(andRun = false, overwrite = false) {
    saving = true
    saveConflict = null
    try {
      const payload = { ...form }
      delete payload.selectedTypes
      if (canUseSecondaryDestinations) {
        payload.secondary_destinations = normalizeSecondaryDestinations(
          form.secondary_destinations,
          form.storage_dest_id,
        )
      } else {
        delete payload.secondary_destinations
      }
      // Normalise retry overrides: blank → null so the backend falls back
      // to the global default; otherwise coerce the max to an int and pass
      // the delays JSON through verbatim (already validated above).
      // An emptied Keep Last / Keep For binds as null; the daemon reads 0 as
      // no limit, so send that explicitly (#899).
      payload.retention_count = retentionLimit(payload.retention_count)
      payload.retention_days = retentionLimit(payload.retention_days)
      const retryMaxStr = String(payload.retry_max_override ?? '').trim()
      payload.retry_max_override = retryMaxStr === '' ? null : Number.parseInt(retryMaxStr, 10)
      const retryDelaysStr = String(payload.retry_delays_override ?? '').trim()
      payload.retry_delays_override = retryDelaysStr === '' ? null : retryDelaysStr
      let jobId
      let warnings = []
      if (editing) {
        if (!overwrite) payload.if_updated_at = editing.updated_at
        warnings = scriptWarnings(await api.updateJob(editing.id, payload))
        jobId = editing.id
        showToast('Job updated successfully', 'success')
      } else {
        const result = await api.createJob(payload)
        warnings = scriptWarnings(result)
        jobId = result?.id
        showToast('Job created successfully', 'success')
      }
      if (andRun && jobId) {
        try {
          await api.runJob(jobId)
          showToast('Job queued for execution', 'success')
        } catch (e) {
          showToast(`Job saved but failed to start: ${e.message}`, 'warning')
        }
      }
      if (warnings.length > 0) showToast(`Job saved. ${warnings.join(' ')}`, 'warning')
      baseline = null
      showModal = false
      await loadData()
    } catch (e) {
      if (editing && !overwrite && e.status === 409 && e.message.startsWith('this job was changed')) {
        saveConflict = { andRun }
        return
      }
      const fieldMsg = nameFieldError(e.message)
      if (fieldMsg) {
        // Show it under Job Name and take the user there.
        nameError = fieldMsg
        if (!expressMode) step = 4
        await tick()
        document.getElementById('name')?.focus()
      } else {
        showToast(e.message, 'error')
      }
    } finally {
      saving = false
    }
  }

  // Deleting the backup files too needs the typed word (#689).
  let deleteWord = $state('')
  // Destinations that hold Restore Points of the Job, also former ones.
  let deleteHeld = $state(/** @type {{ jobId: number, ids: number[] }} */ ({ jobId: 0, ids: [] }))
  async function deleteJob(id, name) {
    deleteWord = ''
    deleteHeld = { jobId: id, ids: [] }
    confirmDelete = { show: true, id, name, deleteFiles: false }
    try {
      const data = await api.getJob(id)
      if (deleteHeld.jobId === id) deleteHeld.ids = (data.restore_point_destinations || []).map((d) => d.storage_dest_id)
    } catch { /* the dialog then knows only the current Destinations */ }
  }

  let deleteDestinations = $derived.by(() => {
    const current = jobDestinations(jobs.find((j) => j.id === confirmDelete.id), storageList)
    return [...current, ...storageList.filter((d) => deleteHeld.ids.includes(d.id) && !current.includes(d))]
  })
  // Destinations where Proxmox Backup Server keeps the backups of a deleted Job.
  let serverManagedDeletes = $derived(deleteDestinations.filter(serverManagesRetention))
  let canDeleteJobFiles = $derived(
    deleteDestinations.every((d) => supports(d, 'delete_backups')) &&
    (deleteDestinations.length === 0 || serverManagedDeletes.length < deleteDestinations.length),
  )

  async function doDeleteJob() {
    const { id, deleteFiles } = confirmDelete
    if (deleteFiles && deleteWord !== 'DELETE') return
    confirmDelete = { show: false, id: 0, name: '', deleteFiles: false }
    try {
      await api.deleteJob(id, deleteFiles)
      showToast(deleteFiles ? 'Job and backup files deleted' : 'Job deleted (backup files kept)', 'success')
      await loadData()
    } catch (e) {
      showToast(e.message, 'error')
    }
  }

  async function toggleEnabled(job) {
    try {
      await api.patchJob(job.id, { enabled: !job.enabled })
      await loadData()
      showToast(`Job ${!job.enabled ? 'enabled' : 'disabled'}`, 'success')
    } catch (e) {
      showToast(e.message, 'error')
    }
  }

  async function duplicateJob(job) {
    try {
      const data = await api.getJob(job.id)
      const fullJob = data.job
      form = {
        ...defaultForm(),
        name: `${fullJob.name} (copy)`,
        description: fullJob.description || '',
        schedule: fullJob.schedule ?? '',
        storage_dest_id: fullJob.storage_dest_id || 0,
        secondary_destinations: hydrateSecondaryDestinations(fullJob),
        compression: fullJob.compression || 'zstd',
        compression_level: fullJob.compression_level || '',
        encryption: fullJob.encryption || 'none',
        container_mode: fullJob.container_mode || 'one_by_one',
        vm_mode: fullJob.vm_mode || 'snapshot',
        backup_type_chain: fullJob.backup_type_chain || 'full',
        retention_count: fullJob.retention_count ?? 5,
        retention_days: fullJob.retention_days ?? 30,
        keep_latest: fullJob.keep_latest || 0,
        keep_daily: fullJob.keep_daily || 0,
        keep_weekly: fullJob.keep_weekly || 0,
        keep_monthly: fullJob.keep_monthly || 0,
        keep_yearly: fullJob.keep_yearly || 0,
        verify_schedule: fullJob.verify_schedule || '',
        drill_schedule: fullJob.drill_schedule || '',
        full_backup_schedule: fullJob.full_backup_schedule || '',
        verify_mode: fullJob.verify_mode || 'quick',
        pre_script: fullJob.pre_script || '',
        post_script: fullJob.post_script || '',
        notify_on: fullJob.notify_on || 'failure',
        notification_channel_ids: [...(fullJob.notification_channel_ids || [])],
        verify_backup: fullJob.verify_backup ?? true,
        adaptive_enabled: fullJob.adaptive_enabled ?? false,
        auto_include_containers: fullJob.auto_include_containers ?? false,
        container_order: fullJob.container_order || 'custom',
        respect_autostart_delays: fullJob.respect_autostart_delays ?? false,
        default_stop_timeout_seconds: fullJob.default_stop_timeout_seconds || 0,
        snapshot_resume: fullJob.snapshot_resume ?? false,
        auto_update_containers: fullJob.auto_update_containers ?? false,
        auto_update_observe_seconds: fullJob.auto_update_observe_seconds || 30,
        container_image_digest_only: fullJob.container_image_digest_only ?? false,
        vm_shutdown_timeout_seconds: fullJob.vm_shutdown_timeout_seconds || 300,
        vm_shutdown_failure_policy: fullJob.vm_shutdown_failure_policy || 'force',
        retry_max_override: fullJob.retry_max_override == null ? '' : String(fullJob.retry_max_override),
        retry_delays_override: fullJob.retry_delays_override == null ? '' : String(fullJob.retry_delays_override),
        anomaly_sensitivity: fullJob.anomaly_sensitivity || '',
        max_parallel_uploads: fullJob.max_parallel_uploads || 3,
        enabled: false,
        items: (data.items || []).map(i => ({
          item_type: i.item_type,
          item_name: i.item_name,
          item_id: i.item_id,
          settings: i.settings,
          sort_order: i.sort_order,
        })),
        // Mirror openEdit: derive the type selection from the copied items, else
        // step 1 is invalid and the duplicated job can't advance/save (#dupbug).
        selectedTypes: deriveTypesFromItems(data.items || []),
      }
      editing = null
      step = 2
      expressMode = readFormMode() === 'full'
      nameError = ''
      nameTouched = true
      showModal = true
      markClean()
    } catch (e) {
      showToast(e.message, 'error')
    }
  }

  function startNameEdit(job) {
    editingNameId = job.id
    editName = job.name
  }

  async function saveJobName(job) {
    // Enter and blur can both fire this; the first clears editingNameId so the
    // second is a no-op (otherwise the rename PATCH fires twice on stale state).
    if (editingNameId !== job.id) return
    const trimmed = editName.trim()
    editingNameId = null
    if (!trimmed || trimmed === job.name) return
    try {
      await api.patchJob(job.id, { name: trimmed })
      await loadData()
      showToast('Job renamed', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    }
  }

  async function runNow(job) {
    runningJob = job.id
    try {
      await api.runJob(job.id)
      // Flip the row to Cancel immediately — don't wait for the
      // job_run_started WebSocket event to make the round trip. The run
      // watchdog (started inside) reconciles against /runner/status if that
      // event is ever dropped.
      markJobActiveOptimistically(job.id, job.name)
      showToast(`"${job.name}" queued for execution`, 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      runningJob = null
    }
  }

  const progress = getProgress()

  async function cancelRun(job) {
    try {
      await api.cancelJob(job.id)
      showToast(`Cancelling "${job.name}"…`, 'info')
    } catch (e) {
      showToast(e.message, 'error')
    }
  }

  function jobFlashUnencrypted(job) {
    const destIds = [
      job.storage_dest_id,
      ...(job.secondary_destinations || []).map((sd) => sd.storage_dest_id),
    ].filter((id) => Number(id) > 0)
    return destIds.some((id) =>
      flashUnencrypted({ encryption: job.encryption, items: flashItemsByJob[job.id] }, storageList.find((s) => s.id === id)),
    )
  }

  function replaceFormItem(next) {
    form = {
      ...form,
      items: form.items.map((item) => (item.item_type === next.item_type && item.item_name === next.item_name ? next : item)),
    }
  }

  function getStorageName(id) {
    return storageList.find(s => s.id === id)?.name || 'Unknown'
  }

  // Why each mounted schedule picker cannot be saved, or '' (#1048).
  let scheduleErrors = $state({ backup: '', verify: '', full: '', drill: '' })
  const SCHEDULE_LABELS = { backup: 'Schedule', verify: 'Scheduled verification', full: 'Scheduled full backup', drill: 'Restore Drill schedule' }
  let scheduleProblem = $derived.by(() => {
    const key = Object.keys(scheduleErrors).find((k) => scheduleErrors[k])
    return key ? `${SCHEDULE_LABELS[key]}: ${scheduleErrors[key]}` : ''
  })
  // What the selected Destinations do not support (#1123).
  let formDestinations = $derived(jobDestinations(form, storageList))
  // The Destinations of the form that encrypt with a PBS keyfile of their own (#1126).
  const keyfileNames = $derived(formDestinations.filter(hasKeyfile).map((d) => d.name).join(', '))
  const usesPassphrase = $derived(formDestinations.length === 0 || formDestinations.some((d) => supports(d, 'encryption')))
  const noEncryption = $derived(formDestinations.map((d) => [d.name, encryptionRefusal(d)]).find(([, why]) => why)?.join(' '))
  // The Destinations of the form that lack an action, to say so.
  const namesWithout = (action) => formDestinations.filter((d) => !supports(d, action)).map((d) => d.name).join(', ')
  let noRetentionNames = $derived(formDestinations.filter((d) => !appliesRetention(d)).map((d) => d.name).join(', '))
  let unverifiedNames = $derived(namesWithout('verification'))
  let nothingToVerify = $derived(!anySupports(formDestinations, 'verification'))
  let alwaysFullNames = $derived(namesWithout('incremental'))
  let undrilledNames = $derived(namesWithout('restore_drills'))
  let destinationProblem = $derived(jobRefusal(form, storageList))
  let numberProblems = $derived(numberErrors(form))
  let settingProblem = $derived(scheduleProblem || Object.values(numberProblems)[0] || '')

  // Wizard validation. 4 steps, each merging what used to be separate screens:
  // 1 What (type + items) · 2 Where & when (storage + schedule) ·
  // 3 How (mode/type/compression/encryption + Advanced accordions) ·
  // 4 Name & review (name/description + summary).
  let canNext = $derived.by(() => {
    if (step === 1) return form.selectedTypes.length > 0 && form.items.length > 0
    if (step === 2) return form.storage_dest_id > 0 && !destinationProblem && !scheduleErrors.backup
    if (step === 3) return vmRestoreVerifyErrors.length === 0 && !settingProblem
    return true
  })

  let stepHint = $derived.by(() => {
    if (step === 1 && form.selectedTypes.length === 0) return 'Select at least one backup type'
    if (step === 1 && form.items.length === 0) return 'Select at least one item to back up'
    if (step === 2 && form.storage_dest_id === 0) return 'Select a storage destination'
    if (step === 2 && destinationProblem) return destinationProblem
    if (step === 3 && vmRestoreVerifyErrors.length > 0) return vmRestoreVerifyErrors[0]
    if (step === 2 && scheduleErrors.backup) return scheduleProblem
    if (step === 3 && settingProblem) return settingProblem
    // Review step: the final save needs every requirement, so name the first
    // unmet one (a jumped stepper can reach here with an earlier step blank).
    if (step === 4) {
      if (form.selectedTypes.length === 0) return 'Select at least one backup type'
      if (form.items.length === 0) return 'Select at least one item to back up'
      if (form.storage_dest_id === 0) return 'Select a storage destination'
      if (destinationProblem) return destinationProblem
      if (vmRestoreVerifyErrors.length > 0) return vmRestoreVerifyErrors[0]
      if (!form.name.trim()) return 'Enter a job name to continue'
    }
    return ''
  })

  // The first unmet requirement for saving, wherever it lives in the editor.
  let saveHint = $derived.by(() => {
    if (form.selectedTypes.length === 0) return 'Select at least one backup type'
    if (form.items.length === 0) return 'Select at least one item to back up'
    if (form.storage_dest_id === 0) return 'Select a storage destination'
    if (destinationProblem) return destinationProblem
    if (vmRestoreVerifyErrors.length > 0) return vmRestoreVerifyErrors[0]
    if (drillImageError) return drillImageError
    if (settingProblem) return settingProblem
    if (!form.name.trim()) return 'Enter a job name to continue'
    return ''
  })

  let navHint = $derived(!expressMode && step < totalSteps ? stepHint : saveHint)

  // Combined gate for the express one-page form: every required field at once.
  let canSaveExpress = $derived(
    form.selectedTypes.length > 0 &&
    form.items.length > 0 &&
    form.storage_dest_id > 0 &&
    !destinationProblem &&
    form.name.trim().length > 0 &&
    vmRestoreVerifyErrors.length === 0 &&
    !drillImageError &&
    !settingProblem
  )
  let navBlocked = $derived(!expressMode && step < totalSteps ? !canNext : !canSaveExpress)

  // Auto-suggest job name based on selected types
  let suggestedName = $derived.by(() => {
    if (form.selectedTypes.length === 0) return ''
    const labels = { containers: 'Containers', vms: 'VMs', folders: 'Folders', flash: 'Flash', plugins: 'Plugins', zfs: 'ZFS' }
    return form.selectedTypes.map(t => labels[t] || t).join(' + ') + ' Backup'
  })

  // Tracks only the suggestion, never the field itself, so typing can't race it.
  let lastSuggested = ''
  $effect(() => {
    const suggestion = suggestedName
    if (!showModal) return
    untrack(() => {
      if (nameTouched) return
      if (form.name !== '' && form.name !== lastSuggested) {
        nameTouched = true // the user typed their own name
        return
      }
      form.name = suggestion
      lastSuggested = suggestion
    })
  })

  let configured = $derived(configuredSections(form))
  let summaries = $derived(sectionSummaries(form))

  // Stepper: a later step can only be entered when the current one is valid.
  let stepBlocked = $state('')
  function goToStep(n) {
    if (n <= step || canNext) {
      step = n
      stepBlocked = ''
      return
    }
    attempted = true
    stepBlocked = `Step ${n} isn't available yet. ${stepHint}`
  }
  $effect(() => {
    void step
    stepBlocked = ''
  })

  function tryNext() {
    if (!canNext) {
      attempted = true
      return
    }
    step++
  }

  function trySave(andRun = false) {
    if (saving) return
    if (!canSaveExpress) {
      attempted = true
      return
    }
    saveJob(andRun)
  }

  const FULL_SECTIONS = [
    { id: 'what', label: 'What' },
    { id: 'where', label: 'Where & when' },
    { id: 'how', label: 'How' },
    { id: 'advanced', label: 'Advanced' },
    { id: 'name', label: 'Name & review' },
  ]
  function jumpTo(id) {
    const el = document.getElementById(`${uid}-section-${id}`)
    if (!el) return
    el.scrollIntoView({ block: 'start', behavior: matchMedia('(prefers-reduced-motion: reduce)').matches ? 'auto' : 'smooth' })
    el.focus({ preventScroll: true })
  }

  let hasContainers = $derived(form.items.some(i => i.item_type === 'container'))
  let showAutoInclude = $derived(form.selectedTypes.includes('containers') || form.selectedTypes.includes('container') || hasContainers || form.auto_include_containers)
  let jobDestinationModes = $derived(classifyJobDestinations(form.storage_dest_id, form.secondary_destinations, storageList))

  // Snapshot-and-Resume hint (#799): ask once, when a Job first has
  // containers, whether the appdata share is on a ZFS or btrfs pool.
  let snapshotFilesystem = $state('')
  let snapshotFsAsked = false
  $effect(() => {
    if (!hasContainers || snapshotFsAsked) return
    snapshotFsAsked = true
    api.getAppdataPath()
      .then((r) => { snapshotFilesystem = r?.snapshot_filesystem || '' })
      .catch(() => {})
  })
  let hasVMs = $derived(form.items.some(i => i.item_type === 'vm'))
  let hasFolders = $derived(form.items.some(i => i.item_type === 'folder' && parseItemSettings(i).preset !== 'flash'))
  let hasFlash = $derived(form.items.some(i => i.item_type === 'folder' && parseItemSettings(i).preset === 'flash'))
  let formFlashUnencrypted = $derived.by(() => {
    const destIds = [
      form.storage_dest_id,
      ...(form.secondary_destinations || []).map((sd) => sd.storage_dest_id),
    ].filter((id) => Number(id) > 0)
    return destIds.some((id) => flashUnencrypted(form, storageList.find((s) => s.id === id)))
  })
  let hasPlugins = $derived(form.items.some(i => i.item_type === 'plugin'))
  let hasZFS = $derived(form.items.some(i => i.item_type === 'zfs'))
  let selectedVMItems = $derived(form.items.filter(i => i.item_type === 'vm'))
  let selectedContainerItems = $derived(form.items.filter(i => i.item_type === 'container'))
  // Container Group names already used in this Job, offered as suggestions (#800).
  let jobContainerGroups = $derived(
    [...new Set(selectedContainerItems.map((i) => parseItemSettings(i).group).filter((g) => typeof g === 'string' && g.trim()).map((g) => g.trim()))].sort((a, b) =>
      a.localeCompare(b),
    ),
  )
  let selectedFolderItems = $derived(form.items.filter(i => i.item_type === 'folder'))
  let vmRestoreVerifyErrors = $derived(selectedVMItems.map(getVMRestoreVerifyError).filter(Boolean))

  // Selected VMs whose disks don't support libvirt checkpoints (raw/mixed), so
  // incremental/differential backups aren't available for this job.
  let incrementalBlockedVMs = $derived(
    selectedVMItems.filter(vm => getVMDiskFormat(vm).blocksIncremental)
  )
  let vmDiskFormatRestriction = $derived(incrementalBlockedVMs.length > 0)
  let incrementalBlockedSummary = $derived(
    incrementalBlockedVMs.map(vm => `${vm.item_name} (${getVMDiskFormat(vm).format})`).join(', ')
  )

  // Coerce away an unavailable backup type when the selection only supports full
  // (e.g. a raw-disk VM or a Destination without Backup Chains was just chosen
  // while incremental was selected).
  $effect(() => {
    if ((vmDiskFormatRestriction || !anySupports(formDestinations, 'incremental')) && form.backup_type_chain !== 'full') {
      form.backup_type_chain = 'full'
    }
  })

  // Folder items already auto-loaded with their backend-recommended exclusions.
  // Guards the effect below so it applies exactly once per item — after that the
  // user can freely remove the entry in the textarea without it snapping back.
  let autoAppliedRecommended = new SvelteSet()

  // Auto-load backend-recommended exclusions (e.g. .Recycle.Bin from the Unraid
  // Recycle Bin plugin) into a newly-added folder item so they persist on save.
  $effect(() => {
    for (const item of selectedFolderItems) {
      const recommended = getRecommendedExclusions(item)
      if (recommended.length === 0 || autoAppliedRecommended.has(item.item_name)) continue

      const current = getExclusionPaths(item)
      const merged = [...current, ...recommended.filter(p => !current.includes(p))]
      // Mark before mutating: the write feeds back through selectedFolderItems.
      autoAppliedRecommended.add(item.item_name)
      if (merged.length !== current.length) {
        updateExclusionPaths('folder', item.item_name, merged)
      }
    }
  })

  let containerPresets = $state({})
  // Advisory notes/warnings per container (e.g. the Immich database caveat),
  // keyed by container name. Kept separate from containerPresets so the
  // exclusion-path logic stays a plain array.
  let containerPresetMeta = $state({})
  let presetsAbortController = null

  async function fetchContainerPresets(items) {
    if (presetsAbortController) {
      presetsAbortController.abort()
    }
    presetsAbortController = new AbortController()
    const signal = presetsAbortController.signal

    const newPresets = {}
    const newMeta = {}
    for (const item of items) {
      const settings = parseItemSettings(item)
      const image = settings.image || ''
      const containerName = item.item_name || ''
      if (!image && !containerName) continue
      try {
        // eslint-disable-next-line svelte/prefer-svelte-reactivity -- local request builder, never read by the template.
        const params = new URLSearchParams()
        if (image) params.set('image', image)
        if (containerName) params.set('container', containerName)
        const { url, options } = buildApiRequest('GET', `/presets/exclusions?${params.toString()}`)
        const res = await fetch(url, { ...options, signal })
        if (!res.ok) continue
        const data = await res.json()
        if (data.paths && data.paths.length > 0) {
          newPresets[item.item_name] = data.paths
        }
        if ((data.notes && data.notes.length) || (data.warnings && data.warnings.length)) {
          newMeta[item.item_name] = { notes: data.notes || [], warnings: data.warnings || [] }
        }
      } catch {
        // Silently ignore preset fetch failures and aborts.
      }
    }
    if (signal.aborted) return
    containerPresets = newPresets
    containerPresetMeta = newMeta
  }

  $effect(() => {
    if (selectedContainerItems.length > 0) {
      fetchContainerPresets(selectedContainerItems)
    }
  })

  // Per-container bind mounts keyed by container name, used to render the
  // include/exclude toggles. Auto-skipped mounts (per the backup engine's
  // heuristics) are surfaced as disabled with their reason.
  let containerMounts = $state({})
  let mountsAbortController = null

  async function fetchContainerMounts(names) {
    if (mountsAbortController) {
      mountsAbortController.abort()
    }
    mountsAbortController = new AbortController()
    const signal = mountsAbortController.signal

    // Fetch every selected container's mounts concurrently. A failed or
    // unavailable fetch records null (not undefined, not []) so the UI stops
    // spinning on "Loading…" without claiming the container genuinely has no
    // mounts — that claim comes with a promise about what is backed up
    // instead, and it must only be made when the query actually succeeded
    // (issue #305).
    const entries = await Promise.all(
      names.filter(Boolean).map(async (name) => {
        try {
          const { url, options } = buildApiRequest('GET', `/containers/${encodeURIComponent(name)}/mounts`)
          const res = await fetch(url, { ...options, signal })
          if (!res.ok) return [name, null]
          const data = await res.json()
          if (!data.available || !Array.isArray(data.mounts)) return [name, null]
          return [name, data.mounts]
        } catch {
          return [name, null]
        }
      })
    )
    // A newer fetch aborted this one – discard its results.
    if (signal.aborted) return
    containerMounts = Object.fromEntries(entries)
  }

  // Stable key of selected container names so mounts are only re-fetched when
  // the selection changes – not on every exclusion/toggle edit to form.items.
  let selectedContainerNamesKey = $derived(
    selectedContainerItems.map((i) => i.item_name).filter(Boolean).join('\n')
  )

  $effect(() => {
    const key = selectedContainerNamesKey
    if (!key) return
    fetchContainerMounts(key.split('\n'))
  })

  function getExcludedMounts(item) {
    const settings = parseItemSettings(item)
    return Array.isArray(settings.excluded_mounts) ? settings.excluded_mounts : []
  }

  function updateExcludedMounts(itemName, mounts) {
    form = {
      ...form,
      items: form.items.map((item) => {
        if (item.item_type !== 'container' || item.item_name !== itemName) return item

        const settings = { ...parseItemSettings(item) }
        if (mounts.length === 0) {
          delete settings.excluded_mounts
        } else {
          settings.excluded_mounts = mounts
        }

        return { ...item, settings: JSON.stringify(settings) }
      }),
    }
  }

  function getIncludedMounts(item) {
    const settings = parseItemSettings(item)
    return Array.isArray(settings.included_mounts) ? settings.included_mounts : []
  }

  function updateIncludedMounts(itemName, mounts) {
    form = {
      ...form,
      items: form.items.map((item) => {
        if (item.item_type !== 'container' || item.item_name !== itemName) return item

        const settings = { ...parseItemSettings(item) }
        if (mounts.length === 0) {
          delete settings.included_mounts
        } else {
          settings.included_mounts = mounts
        }

        return { ...item, settings: JSON.stringify(settings) }
      }),
    }
  }

  function getItemByName(itemName) {
    return form.items.find((i) => i.item_type === 'container' && i.item_name === itemName)
  }

  // Normalise a path for whole-mount comparison: trim and drop a trailing slash.
  function cleanMountPath(p) {
    const t = (p || '').trim()
    return t === '/' ? '/' : t.replace(/\/+$/, '')
  }

  // A mount is shown as excluded (unchecked) when its whole destination is
  // excluded via either mechanism: the checkbox-driven excluded_mounts, or an
  // exact-path entry in the free-text exclude_paths (e.g. a pre-existing
  // /rootfs exclusion). Subpath/glob patterns leave the mount checked – the
  // mount is still backed up, just filtered.
  function isMountWholeExcluded(item, destination) {
    const dest = cleanMountPath(destination)
    if (getExcludedMounts(item).some((d) => cleanMountPath(d) === dest)) return true
    return getExclusionPaths(item).some((p) => cleanMountPath(p) === dest)
  }

  function isMountForceIncluded(item, destination) {
    const dest = cleanMountPath(destination)
    return getIncludedMounts(item).some((d) => cleanMountPath(d) === dest)
  }

  function toggleExcludedMount(itemName, destination, included) {
    const item = getItemByName(itemName)
    const dest = cleanMountPath(destination)
    if (included) {
      // Include the mount: drop it from excluded_mounts and remove any exact
      // whole-mount entry from exclude_paths so re-checking actually re-includes.
      updateExcludedMounts(itemName, getExcludedMounts(item).filter((d) => cleanMountPath(d) !== dest))
      updateExclusionPaths('container', itemName, getExclusionPaths(item).filter((p) => cleanMountPath(p) !== dest))
    } else {
      updateExcludedMounts(itemName, [...new Set([...getExcludedMounts(item), destination])])
    }
  }

  function toggleForceIncludeMount(itemName, destination, included) {
    const item = getItemByName(itemName)
    const dest = cleanMountPath(destination)
    if (included) {
      updateIncludedMounts(itemName, [...new Set([...getIncludedMounts(item), destination])])
      updateExcludedMounts(itemName, getExcludedMounts(item).filter((d) => cleanMountPath(d) !== dest))
      updateExclusionPaths('container', itemName, getExclusionPaths(item).filter((p) => cleanMountPath(p) !== dest))
    } else {
      updateIncludedMounts(itemName, getIncludedMounts(item).filter((d) => cleanMountPath(d) !== dest))
    }
  }

  // describeSchedule and relTimeUntil imported from utils.js
</script>

<Toast message={toast.message} type={toast.type} key={toast.key} />

<div>
  <div class="flex items-center justify-between gap-3 mb-6">
    <div>
      <h1 class="text-2xl font-bold text-text">Backup Jobs</h1>
      <p class="text-sm text-text-muted mt-1">Manage your backup job configurations</p>
    </div>
    {#if !loading && jobs.length > 0}
      <button onclick={openCreate} class="btn btn-primary flex items-center gap-2 whitespace-nowrap shrink-0">
        <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.plus}/></svg>
        New Job
      </button>
    {/if}
  </div>

  {#if !loading && jobs.length > 0}
    <!-- Find / filter / sort toolbar -->
    <div class="flex flex-wrap items-center gap-2 mb-3">
      <div class="relative flex-1 min-w-[12rem]">
        <svg aria-hidden="true" class="w-4 h-4 absolute left-2.5 top-1/2 -translate-y-1/2 text-text-dim pointer-events-none" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.search}/></svg>
        <input type="search" bind:value={search} placeholder="Search jobs"
          aria-label="Search jobs by name or description"
          class="w-full pl-8 pr-3 py-1.5 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text placeholder-text-muted focus:outline-none focus:ring-1 focus:ring-vault focus:border-vault" />
      </div>
      <!-- Status segmented control -->
      <div role="group" aria-label="Filter by status" class="flex items-center rounded-lg border border-border bg-surface-3 p-0.5 text-xs">
        {#each [['all', 'All'], ['enabled', 'Enabled'], ['disabled', 'Disabled']] as [val, label] (val)}
          <button type="button" onclick={() => statusFilter = val} aria-pressed={statusFilter === val}
            class="px-2.5 py-1 max-lg:min-h-11 rounded-md font-medium transition-colors cursor-pointer {statusFilter === val ? 'bg-vault text-on-vault' : 'text-text-muted hover:text-text'}">
            {label}
          </button>
        {/each}
      </div>
      <select bind:value={storageFilter} aria-label="Filter by storage destination"
        class="px-2.5 py-1.5 bg-surface-3 border border-border rounded-lg text-xs text-text focus:outline-none focus:ring-1 focus:ring-vault focus:border-vault cursor-pointer max-lg:min-h-11">
        <option value={0}>All storage</option>
        {#each writableStorageList as s (s.id)}
          <option value={s.id}>{s.name}</option>
        {/each}
      </select>
      <select bind:value={sortBy} aria-label="Sort jobs"
        class="px-2.5 py-1.5 bg-surface-3 border border-border rounded-lg text-xs text-text focus:outline-none focus:ring-1 focus:ring-vault focus:border-vault cursor-pointer max-lg:min-h-11">
        <option value="name">Name (A–Z)</option>
        <option value="next">Next run</option>
        <option value="created">Recently created</option>
      </select>
    </div>
    <div class="flex items-center gap-3 mb-3">
      <label class="hit-target flex items-center gap-2 text-xs text-text-muted cursor-pointer select-none">
        <input type="checkbox" checked={allSelected} onchange={toggleSelectAll}
          class="accent-vault w-3.5 h-3.5" />
        Select all ({selectedVisibleCount}/{filteredJobs.length})
      </label>
      <span class="text-xs text-text-dim">
        Showing {filteredJobs.length} of {jobs.length}
      </span>
      {#if filtersActive}
        <button type="button" onclick={clearFilters}
          class="text-xs text-vault-text hover:underline cursor-pointer">Clear filters</button>
      {/if}
    </div>
  {/if}

  {#if loading}
    <Skeleton variant="card" count={3} />
  {:else if jobs.length === 0 && loadError}
    <LoadError title="The jobs could not be loaded" message={loadError} onretry={loadData} />
  {:else if jobs.length === 0}
    <EmptyState title="No backup jobs" subtitle="Step 1: Set up a job" description="Create your first backup job to get started." actionLabel="Create Job" onaction={() => openCreate()}>
      {#snippet iconSlot()}
        <svg aria-hidden="true" class="w-12 h-12 text-text-dim" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={PAGE_ICONS['/jobs']}/></svg>
      {/snippet}
    </EmptyState>
  {:else if filteredJobs.length === 0}
    <div class="text-center py-12">
      <div class="mb-3 opacity-30 flex justify-center"><svg aria-hidden="true" class="w-12 h-12 text-text-dim" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ICONS.search}/></svg></div>
      <p class="text-sm text-text-muted">No jobs match these filters.</p>
      <button type="button" onclick={clearFilters} class="mt-2 text-sm text-vault-text hover:underline cursor-pointer">Clear filters</button>
    </div>
  {:else}
    <div class="space-y-3">
      {#each filteredJobs as job (job.id)}
        {@const secNames = secondaryDestinationNames(job, storageList)}
        <div class="bg-surface-2 border border-border rounded-xl p-5 hover:border-vault/30 hover:shadow-sm transition-all {selectedJobs.has(job.id) ? 'ring-1 ring-vault/40' : ''}">
          <div class="flex flex-col sm:flex-row sm:items-start sm:justify-between gap-3 sm:gap-0">
            <div class="flex-1 min-w-0">
              <div class="flex flex-wrap items-center gap-x-3 gap-y-1">
                <!-- Bulk checkbox -->
                <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_noninteractive_element_interactions -->
                <label class="inline-flex items-center justify-center min-w-6 min-h-6 max-lg:min-w-11 max-lg:min-h-11 shrink-0 cursor-pointer" onclick={(e) => e.stopPropagation()}>
                  <input
                    type="checkbox"
                    checked={selectedJobs.has(job.id)}
                    onchange={() => toggleSelectJob(job.id)}
                    onclick={(e) => e.stopPropagation()}
                    aria-label="Select {job.name}"
                    class="accent-vault w-3.5 h-3.5 cursor-pointer"
                  />
                </label>
                <!-- Toggle switch -->
                <Switch
                  checked={job.enabled}
                  onchange={() => toggleEnabled(job)}
                  stopPropagation
                  label="Enable {job.name}"
                  class="justify-center max-lg:min-w-11 max-lg:min-h-11"
                />
                <!-- Inline editable name -->
                {#if editingNameId === job.id}
                  <!-- svelte-ignore a11y_autofocus -->
                  <input
                    type="text" bind:value={editName}
                    aria-label="Rename {job.name}"
                    onkeydown={(e) => { if (e.key === 'Enter') saveJobName(job); if (e.key === 'Escape') editingNameId = null }}
                    onblur={() => saveJobName(job)}
                    class="text-sm font-semibold bg-transparent border-b border-vault outline-none text-text w-full max-w-xs"
                    autofocus
                  />
                {:else}
                  <h2 ondblclick={() => startNameEdit(job)} class="text-sm font-semibold truncate cursor-text min-w-0 {job.enabled ? 'text-text' : 'text-text-muted'}" title="Double-click to rename">
                    {job.name}
                  </h2>
                  <button
                    type="button"
                    onclick={() => startNameEdit(job)}
                    aria-label="Rename {job.name}"
                    title="Rename job"
                    class="hit-target p-1 rounded text-text-dim hover:text-text hover:bg-surface-3 transition-colors shrink-0"
                  >
                    <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M15.232 5.232l3.536 3.536m-2.036-5.036a2.5 2.5 0 113.536 3.536L6.5 21.036H3v-3.572L16.732 3.732z"/></svg>
                  </button>
                {/if}
                <!-- Anomaly badge for this job (hidden when anomaly detection is off) -->
                {#if getAnomalyEnabled()}
                  {@const counts = jobAnomalyCounts(job.id)}
                  {#if counts.critical > 0 || counts.warning > 0 || counts.info > 0}
                    <Tooltip text={formatAnomalyTooltip(counts)}>
                      <span class="inline-flex items-center gap-1">
                        {#each ['critical', 'warning', 'info'] as sev (sev)}
                          {#if counts[sev] > 0}
                            <AnomalyBadge count={counts[sev]} severity={sev} />
                          {/if}
                        {/each}
                      </span>
                    </Tooltip>
                  {/if}
                {/if}
                <!-- Missing-item remediation pill (#119) -->
                {#if jobStaleCount(job.id) > 0}
                  <button
                    type="button"
                    onclick={() => openRemediate(job)}
                    class="flex items-center gap-1 text-2xs px-2 py-0.5 rounded-full bg-hue-amber-bg/15 text-hue-amber font-medium shrink-0 hover:bg-hue-amber-bg/25 transition-colors"
                    title="Some items in this job no longer exist on the system"
                  >
                    <svg aria-hidden="true" class="w-3 h-3" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg>
                    {jobStaleCount(job.id)} missing
                  </button>
                {/if}
                <!-- Baseline learning indicator (hidden when anomaly detection is off) -->
                {#if getAnomalyEnabled() && baselineSamples(job.id) < 10}
                  <span class="text-2xs px-2 py-0.5 rounded-full bg-surface-4 text-text-muted font-medium shrink-0">
                    Learning baseline ({baselineSamples(job.id)}/10)
                  </span>
                {/if}
              </div>
              {#if job.description}
                <p class="text-xs text-text-dim mt-1">{job.description}</p>
              {/if}
              {#if jobFlashUnencrypted(job)}
                <p class="mt-1"><FlashEncryptionWarning compact /></p>
              {/if}
              <div class="flex flex-wrap gap-x-4 gap-y-1 mt-2 text-xs text-text-muted">
                <span class="flex items-center gap-1" class:text-text-dim={!job.schedule}>
                  <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.clock}/></svg>
                  {describeSchedule(job.schedule)}
                </span>
                {#if nextRuns[String(job.id)]}
                  <span class="flex items-center gap-1 text-text-muted font-medium">
                    <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.bolt}/></svg>
                    Next: {relTimeUntil(nextRuns[String(job.id)])}
                  </span>
                {/if}
                <span class="flex items-center gap-1 flex-wrap">
                  <svg aria-hidden="true" class="w-3.5 h-3.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={PAGE_ICONS['/storage']}/></svg>
                  <span>{getStorageName(job.storage_dest_id)}</span>
                  {#if secNames.length > 0}
                    <span
                      class="text-2xs px-1.5 py-0.5 rounded-full bg-surface-3 text-text-muted font-medium max-w-60 truncate"
                      title={`Secondary destinations: ${secNames.join(', ')}`}
                      data-job-secondary-badge
                    >
                      +{secNames.length} secondary · {secNames.join(', ')}
                    </span>
                  {/if}
                </span>
                <span class="flex items-center gap-1">
                  <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.shield}/></svg>
                  {job.compression || 'none'} · {job.backup_type_chain || 'full'}{#if job.encryption === 'age'} · <svg aria-hidden="true" class="w-3 h-3 inline-block align-text-bottom text-vault" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.lock}/></svg>{/if}
                </span>
              </div>
            </div>
            <div class="flex flex-wrap items-center gap-1 shrink-0 sm:ml-4 max-sm:pt-2 max-sm:border-t max-sm:border-border/60">
              {#if isJobRunningOrQueued(progress, job.id)}
                {@const isActive = progress.activeRun?.job_id === job.id}
                <span class="inline-flex items-center gap-1.5 text-xs px-3 py-1.5 max-lg:min-h-11 rounded-lg font-medium bg-info/15 text-info whitespace-nowrap mr-1">
                  <InlineSpinner size="xs" />
                  <span>{isActive ? (progress.activeRun?.phase === CHECKING_DESTINATIONS_PHASE ? 'Checking destinations' : 'Running') : 'Queued'}</span>
                </span>
                <button
                  onclick={() => cancelRun(job)}
                  disabled={progress.cancelling && isActive}
                  class="inline-flex items-center justify-center p-2 max-lg:min-h-11 max-lg:min-w-11 text-danger hover:bg-danger/10 rounded-lg transition-colors disabled:opacity-50"
                  title={isActive ? 'Cancel running backup' : 'Cancel queued backup'}
                  aria-label="Cancel backup: {job.name}"
                >
                  <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M21 12a9 9 0 11-18 0 9 9 0 0118 0z"/><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 9h6v6H9z"/></svg>
                </button>
              {:else}
                <!-- Same Run Now treatment as the Dashboard (#699, #749): enabled
                     jobs carry the amber action tint; disabled jobs stay neutral. -->
                <button
                  onclick={() => runNow(job)}
                  disabled={runningJob === job.id}
                  class="flex items-center gap-1.5 text-xs px-3 py-1.5 max-lg:min-h-11 rounded-lg font-medium transition-colors vault-press disabled:opacity-50 mr-1 whitespace-nowrap {job.enabled ? 'bg-vault/10 text-vault-text hover:bg-vault/20' : 'bg-surface-3 text-text-muted hover:bg-surface-4 hover:text-text'}"
                  aria-label="Run Now: {job.name}"
                >
                  {#if runningJob === job.id}
                    <InlineSpinner size="xs" />
                    <span>Running…</span>
                  {:else}
                    <svg aria-hidden="true" class="w-3.5 h-3.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.play}/></svg>
                    <span>Run Now</span>
                  {/if}
                </button>
              {/if}
              <button type="button" onclick={() => toggleRestorePoints(job.id)}
                aria-expanded={restorePointsOpen.has(job.id)}
                aria-controls="{uid}-rp-{job.id}"
                aria-label="Restore Points: {job.name}"
                class="inline-flex items-center gap-1 px-2.5 py-1.5 max-lg:min-h-11 text-xs font-medium rounded-lg transition-colors whitespace-nowrap {restorePointsOpen.has(job.id) ? 'text-text bg-surface-3' : 'text-text-muted hover:text-text hover:bg-surface-3'}">
                <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.clock}/></svg>
                Restore Points
              </button>
              <button onclick={() => duplicateJob(job)} class="inline-flex items-center justify-center p-2 max-lg:min-h-11 max-lg:min-w-11 text-text-muted hover:text-vault-text hover:bg-vault/10 rounded-lg transition-colors" title="Duplicate" aria-label="Duplicate job: {job.name}">
                <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.copy}/></svg>
              </button>
              <button onclick={() => openEdit(job.id)} class="inline-flex items-center gap-1 px-2.5 py-1.5 max-lg:min-h-11 text-xs font-medium text-text-muted hover:text-text hover:bg-surface-3 rounded-lg transition-colors whitespace-nowrap" title="Edit" aria-label="Edit job: {job.name}">
                <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.edit}/></svg>
                Edit
              </button>
              <!-- Set apart from the other actions so it isn't hit by mistake (#699). -->
              <span class="w-px h-5 bg-border mx-1.5" aria-hidden="true"></span>
              <button onclick={() => deleteJob(job.id, job.name)} class="inline-flex items-center justify-center p-2 max-lg:min-h-11 max-lg:min-w-11 text-text-muted hover:text-danger hover:bg-danger/10 rounded-lg transition-colors" title="Delete" aria-label="Delete job: {job.name}">
                <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.trash}/></svg>
              </button>
            </div>
          </div>
          {#if restorePointsOpen.has(job.id)}
            <section id="{uid}-rp-{job.id}" aria-label="Restore Points for {job.name}" class="mt-4 pt-4 border-t border-border scroll-mt-4">
              <JobRestorePoints {job} {storageList} {jobs} />
            </section>
          {/if}
        </div>
      {/each}
    </div>
  {/if}
</div>

<!-- Bulk action bar -->
{#if selectedJobs.size > 0}
  <div role="region" aria-label="Bulk actions" class="fixed bottom-6 max-lg:bottom-20 left-1/2 -translate-x-1/2 z-50 w-max max-w-[calc(100vw-2rem)] bg-surface-2 border border-border rounded-xl shadow-2xl px-3 sm:px-5 py-3 flex flex-wrap items-center justify-center gap-x-4 gap-y-2">
    <span class="text-sm font-medium text-text">{selectedJobs.size} selected</span>
    <div class="w-px h-6 bg-border max-sm:hidden" aria-hidden="true"></div>
    <button
      onclick={() => bulkEnable(true)}
      disabled={bulkRunning}
      class="flex items-center gap-1.5 px-3 py-1.5 max-lg:min-h-11 text-xs font-medium text-success hover:bg-success/10 rounded-lg transition-colors disabled:opacity-40"
    >
      <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.check}/></svg>
      Enable
    </button>
    <button
      onclick={() => bulkEnable(false)}
      disabled={bulkRunning}
      class="flex items-center gap-1.5 px-3 py-1.5 max-lg:min-h-11 text-xs font-medium text-warning hover:bg-warning/10 rounded-lg transition-colors disabled:opacity-40"
    >
      <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M18.364 18.364A9 9 0 005.636 5.636m12.728 12.728A9 9 0 015.636 5.636m12.728 12.728L5.636 5.636"/></svg>
      Disable
    </button>
    <button
      onclick={bulkRun}
      disabled={bulkRunning}
      class="flex items-center gap-1.5 px-3 py-1.5 max-lg:min-h-11 text-xs font-medium text-vault-text hover:bg-vault/10 rounded-lg transition-colors disabled:opacity-40"
    >
      <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.play}/></svg>
      Run
    </button>
    <button
      onclick={() => { confirmBulkDelete = true }}
      disabled={bulkRunning}
      class="flex items-center gap-1.5 px-3 py-1.5 max-lg:min-h-11 text-xs font-medium text-danger hover:bg-danger/10 rounded-lg transition-colors disabled:opacity-40"
    >
      <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.trash}/></svg>
      Delete
    </button>
    <div class="w-px h-6 bg-border max-sm:hidden" aria-hidden="true"></div>
    <button
      onclick={() => { selectedJobs = new SvelteSet() }}
      class="px-3 py-1.5 max-lg:min-h-11 text-xs text-text-muted hover:text-text transition-colors"
    >
      Clear
    </button>
  </div>
{/if}
<Modal show={showModal} title={editing ? 'Edit Job' : 'Create Backup Job'} size="lg" onclose={requestCloseWizard}>
  {#snippet stepper()}
    <!-- Step indicator – rendered outside the scrollable body so it stays always visible -->
    <div class="space-y-3">
      <!-- Mode toggle on its own row so it never collides with the 7-step rail -->
      <div class="flex items-center justify-between gap-3">
        <span class="text-xs font-medium text-text-dim">{expressMode ? 'Full form' : `Step ${step} of ${totalSteps}`}</span>
        <button type="button" onclick={() => setFormMode(!expressMode)}
          class="hit-target-touch inline-flex items-center min-h-6 text-xs font-medium text-vault-text hover:underline whitespace-nowrap shrink-0">
          {expressMode ? 'Switch to step-by-step' : 'Switch to full form'}
        </button>
      </div>
      {#if !expressMode}
        <div class="flex items-center gap-1 sm:gap-2 overflow-x-auto">
          {#each WIZARD_STEPS as s (s.n)}
            <!-- Every step is named at every width, with its state (#683). -->
            <button
              type="button"
              onclick={() => goToStep(s.n)}
              aria-current={s.n === step ? 'step' : undefined}
              aria-label="Step {s.n}: {s.label}{s.n < step ? ', completed' : ''}"
              aria-describedby={stepBlocked ? `${uid}-step-blocked` : undefined}
              class="flex items-center gap-2 max-lg:min-h-11 shrink-0"
            >
              <div aria-hidden="true" class="w-7 h-7 rounded-full flex items-center justify-center text-xs font-bold transition-colors {s.n < step ? 'bg-vault text-on-vault' : s.n === step ? 'bg-vault text-on-vault' : 'bg-surface-3 text-text-muted'}">
                {#if s.n < step}
                  <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="3" d={ICONS.check}/></svg>
                {:else}
                  {s.n}
                {/if}
              </div>
              <span aria-hidden="true" class="text-xs font-medium {s.n === step ? 'text-text' : 'text-text-muted'} hidden sm:inline">{s.label}</span>
            </button>
            {#if s.n < totalSteps}
              <div class="flex-1 min-w-2 h-px {s.n < step ? 'bg-vault' : 'bg-border'}"></div>
            {/if}
          {/each}
        </div>
        <p id="{uid}-step-blocked" role="status" class="text-xs text-warning">{stepBlocked}</p>
      {:else}
        <!-- Jump list for the full form (#712) -->
        <nav aria-label="Jump to section" class="flex flex-wrap gap-x-1 gap-y-1 -mx-2">
          {#each FULL_SECTIONS as sec (sec.id)}
            <button type="button" onclick={() => jumpTo(sec.id)}
              class="px-2 py-1 max-lg:min-h-11 text-xs font-medium text-text-muted hover:text-text hover:bg-surface-3 rounded-md transition-colors">
              {sec.label}
            </button>
          {/each}
        </nav>
      {/if}
    </div>
  {/snippet}

  {#snippet footer()}
    <!-- Navigation buttons: in the Modal's sticky footer, outside the form, so
         the submit buttons name it through the form attribute (#883). -->
    <div class="flex flex-col gap-3">
      <!-- Polite live region, linked to the buttons it explains (#688). Shown
           only after an attempt to continue, never on first render. -->
      <p id="{uid}-step-hint" role="status" class="text-xs text-warning flex items-center gap-1.5">
        {#if attempted && navBlocked && navHint}
          <svg aria-hidden="true" class="w-3.5 h-3.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg>
          {navHint}
        {/if}
      </p>
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div>
          {#if !expressMode && step > 1}
            <button type="button" onclick={() => step--} class="px-4 py-2 max-lg:min-h-11 text-sm font-medium text-text-muted hover:text-text bg-surface-3 hover:bg-surface-4 rounded-lg transition-colors">
              Back
            </button>
          {:else}
            <button type="button" onclick={requestCloseWizard} class="px-4 py-2 max-lg:min-h-11 text-sm font-medium text-text-muted hover:text-text bg-surface-3 hover:bg-surface-4 rounded-lg transition-colors">
              Cancel
            </button>
          {/if}
        </div>
        <div class="flex gap-2">
          {#if !expressMode && step < totalSteps}
            <button
              type="submit"
              form="{uid}-wizard-form"
              aria-disabled={!canNext}
              aria-describedby="{uid}-step-hint"
              class="px-5 py-2 max-lg:min-h-11 text-sm font-medium text-on-vault bg-vault hover:bg-vault-dark rounded-lg transition-colors aria-disabled:opacity-40 aria-disabled:cursor-not-allowed"
            >
              Next
            </button>
          {:else}
            <!-- Final save is gated by the full validation (canSaveExpress), not
                 just the current step, so jumping the stepper straight to Review
                 can't save a job with a missing name/item/storage. -->
            <button
              type="button"
              disabled={saving}
              aria-disabled={!canSaveExpress}
              aria-describedby="{uid}-step-hint"
              onclick={() => trySave(true)}
              class="px-4 py-2 max-lg:min-h-11 text-sm font-medium text-vault-text border border-vault/50 hover:bg-vault/10 rounded-lg transition-colors disabled:opacity-40 aria-disabled:opacity-40"
            >
              {editing ? 'Save & Run' : 'Create & Run Now'}
            </button>
            <button
              type="submit"
              form="{uid}-wizard-form"
              disabled={saving}
              aria-disabled={!canSaveExpress}
              aria-describedby="{uid}-step-hint"
              class="px-5 py-2 max-lg:min-h-11 text-sm font-medium text-on-vault bg-vault hover:bg-vault-dark rounded-lg transition-colors disabled:opacity-40 aria-disabled:opacity-40"
            >
              {#if saving}Saving...{:else}{editing ? 'Save Changes' : 'Create Job'}{/if}
            </button>
          {/if}
        </div>
      </div>
    </div>
  {/snippet}

  <form id="{uid}-wizard-form" bind:this={wizardForm} novalidate onsubmit={(e) => {
    e.preventDefault()
    if (!expressMode && step < totalSteps) tryNext()
    else trySave()
  }}>
    {#if !expressMode}
    <h3 data-step-heading tabindex="-1" class="text-sm font-semibold text-text mb-4 outline-none">{WIZARD_STEPS[step - 1]?.label}</h3>
    {/if}
    <!-- Step 1 · What — backup types then the items for those types -->
    {#if expressMode}
      <h3 id="{uid}-section-what" tabindex="-1" class="text-sm font-semibold text-text mb-4 outline-none scroll-mt-4">What</h3>
    {/if}
    {#if expressMode || step === 1}
      <div class="space-y-4">
        <TypePicker bind:selectedTypes={form.selectedTypes} />
      </div>
    {/if}
    {#if expressMode || step === 1}
      <div class="space-y-4 mt-6">
        <p class="text-sm text-text-muted">Select the specific items to include in this backup job.</p>
        <ItemPicker bind:items={form.items} allowedTypes={form.selectedTypes} blockedContainers={drillTargetBlocks} />
      </div>
    {/if}

    <!-- Step 2 · Where & when — storage destination + schedule -->
    {#if expressMode}
      <h3 id="{uid}-section-where" tabindex="-1" class="text-sm font-semibold text-text mb-4 outline-none scroll-mt-4 mt-8 pt-6 border-t border-border">Where &amp; when</h3>
    {/if}
    {#if expressMode || step === 2}
      <div class="space-y-5">
        <div>
          <span class="block text-sm font-medium text-text-muted mb-1.5">Schedule</span>
          <ScheduleBuilder bind:value={form.schedule} allowManual onerror={(msg) => (scheduleErrors.backup = msg)} />
        </div>

        <div>
          <div class="flex items-center justify-between gap-2 mb-1.5">
            <label for="storage" class="block text-sm font-medium text-text-muted">Storage Destination</label>
            {#if canUseSecondaryDestinations}
              <span class="text-xs text-text-dim">Primary</span>
            {/if}
          </div>
          <select id="storage" bind:value={form.storage_dest_id}
            class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text">
            <option value={0}>– Select –</option>
            {#each writableStorageList as s (s.id)}
              {@const refusal = targetRefusal(s, 'primary', form)}
              <option value={s.id} disabled={!!refusal}>{s.name} ({s.type}){refusal ? ` – ${refusal}` : ''}</option>
            {/each}
          </select>
          {#if destinationProblem}
            <p class="text-xs text-danger mt-1" role="alert">{destinationProblem}.</p>
          {/if}
          {#if writableStorageList.length === 0}
            <div class="mt-2 bg-vault/5 border border-vault/30 rounded-lg p-4">
              <div class="flex items-start gap-3">
                <svg aria-hidden="true" class="w-5 h-5 text-vault shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.info}/></svg>
                <div>
                  <p class="text-sm font-medium text-text">No storage destinations configured</p>
                  <p class="text-xs text-text-muted mt-0.5">You need at least one storage destination before creating a backup job. Your choices so far are kept.</p>
                  <button
                    type="button"
                    onclick={() => { addingStorage = true }}
                    class="mt-2 inline-flex items-center gap-1.5 px-3 py-1.5 text-xs font-medium text-on-vault bg-vault hover:bg-vault-dark rounded-lg transition-colors"
                  >
                    <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.plus}/></svg>
                    Add storage
                  </button>
                </div>
              </div>
            </div>
          {/if}
        </div>

        {#if canUseSecondaryDestinations && writableStorageList.length > 0}
          <SecondaryDestinationsSection
            primaryDestId={form.storage_dest_id}
            {writableStorageList}
            job={form}
            bind:secondaryDestinations={form.secondary_destinations}
            jobRetentionDefaults={{ retention_count: form.retention_count, retention_days: form.retention_days }}
          />
        {/if}

        {#if restorePointsLeft.length > 0}
          <div role="status" class="bg-warning/10 border border-warning/30 rounded-lg p-3" data-restore-points-left-warning>
            <ul class="space-y-1">
              {#each restorePointsLeft as left (left.id)}
                <li class="text-sm text-warning font-medium flex items-center gap-1.5"><svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg> {left.count} Restore Point{left.count === 1 ? ' stays' : 's stay'} on {left.name}</li>
              {/each}
            </ul>
            <p class="text-xs text-text-dim mt-1">This Job will no longer back up there. Vault can still restore from them, and this Job's retention policy still applies there.</p>
          </div>
        {/if}
      </div>

    {/if}

    <!-- Step 3 · How — mode/type/compression/encryption, then Advanced accordions -->
    {#if expressMode}
      <h3 id="{uid}-section-how" tabindex="-1" class="text-sm font-semibold text-text mb-4 outline-none scroll-mt-4 mt-8 pt-6 border-t border-border">How</h3>
    {/if}
    {#if expressMode || step === 3}
      <div class="space-y-5">
        <div>
          <span class="block text-sm font-medium text-text-muted mb-1.5">Backup Mode</span>
          <BackupModeSelector
            bind:containerMode={form.container_mode}
            bind:vmMode={form.vm_mode}
            {hasContainers}
            {hasVMs}
          />
        </div>

        {#if hasContainers}
          <ContainerOrderOptions
            bind:containerOrder={form.container_order}
            bind:respectAutostartDelays={form.respect_autostart_delays}
            bind:defaultStopTimeout={form.default_stop_timeout_seconds}
          />
          <SnapshotResumeOption
            bind:enabled={form.snapshot_resume}
            {snapshotFilesystem}
            containerMode={form.container_mode}
          />
          <AutoUpdateOption
            bind:enabled={form.auto_update_containers}
            bind:observeSeconds={form.auto_update_observe_seconds}
          />
          <ContainerImageDigestOption
            bind:enabled={form.container_image_digest_only}
            hasClassicDestination={jobDestinationModes.hasClassic}
            allDedupDestinations={jobDestinationModes.allDedup}
            hasPBSDestination={jobDestinationModes.hasPBS}
          />
        {/if}

        <div class="grid grid-cols-1 sm:grid-cols-2 gap-4">
          <div>
            <label for="backup_type" class="block text-sm font-medium text-text-muted mb-1.5">Backup Type</label>
            <select id="backup_type" bind:value={form.backup_type_chain}
              class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text">
              <option value="full">Full</option>
              {#if !vmDiskFormatRestriction}
                {@const noChains = !anySupports(formDestinations, 'incremental')}
                <option value="incremental" disabled={noChains}>Incremental{noChains ? ' – not supported by this Destination' : ''}</option>
                <option value="differential" disabled={noChains}>Differential{noChains ? ' – not supported by this Destination' : ''}</option>
              {/if}
            </select>
            <p class="text-xs text-text-dim mt-1">
              {form.backup_type_chain === 'full' ? 'Backs up everything every time. Largest but most reliable.' :
               form.backup_type_chain === 'incremental' ? 'Only backs up changes since last backup. Fastest and smallest. The first run is automatically a full backup.' :
               form.backup_type_chain === 'differential' ? 'Backs up changes since last full backup. Balance of speed and safety. The first run is automatically a full backup.' : ''}
            </p>
            {#if alwaysFullNames && form.backup_type_chain !== 'full'}
              <p class="text-xs text-text-dim mt-1">{alwaysFullNames} always gets a full backup, so every item is staged in full. The other Destinations store only the changes.</p>
            {/if}
            {#if vmDiskFormatRestriction}
              <p class="text-xs text-warning mt-1">Incremental and differential backups require qcow2 disks. {incrementalBlockedSummary} don't, so only Full is available.</p>
            {/if}
          </div>
          <div>
            <label for="compression" class="block text-sm font-medium text-text-muted mb-1.5">Compression</label>
            <select id="compression" bind:value={form.compression}
              onchange={() => { if (form.compression === 'none') form.compression_level = '' }}
              class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text">
              <option value="none">None</option>
              <option value="gzip">Gzip</option>
              <option value="zstd">Zstandard (recommended)</option>
            </select>
            <p class="text-xs text-text-dim mt-1">
              {form.compression === 'none' ? 'No compression – fastest backup with zero CPU overhead but largest size. Best for pre-compressed content like media files or already-encrypted blobs.' :
               form.compression === 'gzip' ? 'Universal compatibility, moderate compression ratio and speed. Good when archives need to be opened by other tools.' :
               form.compression === 'zstd' ? 'Best all-rounder: better compression than gzip and roughly 3–5× faster. Recommended for container images and large volumes.' : ''}
            </p>
          </div>
          {#if form.compression !== 'none'}
            <div>
              <label for="compression_level" class="block text-sm font-medium text-text-muted mb-1.5">Compression level</label>
              <select id="compression_level" bind:value={form.compression_level}
                class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text">
                <option value="">Default (balanced)</option>
                <option value="fastest">Fastest — least CPU, larger archive</option>
                <option value="better">Better — smaller archive, more CPU</option>
                <option value="best">Best — smallest archive, slowest</option>
              </select>
              <p class="text-xs text-text-dim mt-1">Trade backup time for archive size. Applies to gzip and zstd.</p>
            </div>
          {/if}
          <div>
            <label for="encryption" class="block text-sm font-medium text-text-muted mb-1.5">Encryption</label>
            <select id="encryption" bind:value={form.encryption}
              class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text">
              <option value="none">None</option>
              <option value="age" disabled={!!noEncryption}>{usesPassphrase ? 'Age Encryption' : 'PBS keyfile'}{noEncryption ? ' – not available' : ''}</option>
            </select>
            {#if noEncryption}
              <p class="text-xs text-text-dim mt-1">{noEncryption}.{noEncryption.includes('PBS keyfile') ? ' Import one under Storage to encrypt this Job.' : ''}</p>
            {:else if form.encryption === 'age' && usesPassphrase}
              <p class="text-xs text-text-dim mt-1">Requires a global encryption passphrase in Settings.</p>
            {/if}
            {#if keyfileNames}
              <p class="text-xs text-text-dim mt-1">{keyfileNames} encrypts all backups with its own PBS keyfile, not with the Backup Passphrase{form.encryption === 'age' ? '' : ', also when this is set to None'}.</p>
            {/if}
            {#if formFlashUnencrypted}
              <FlashEncryptionWarning id="{uid}-flash-unencrypted" />
            {/if}
          </div>
        </div>
      </div>

    {/if}

    <!-- Step 3 (cont.) · Advanced options — same accordions, now hosted under How -->
    {#if expressMode || step === 3}
      <div class="space-y-5 mt-6 pt-6 border-t border-border">
        <div class="flex items-center gap-2">
          <h3 id="{uid}-section-advanced" tabindex="-1" class="text-sm font-semibold text-text outline-none scroll-mt-4">Advanced options</h3>
          <span class="text-xs text-text-muted">optional — sensible defaults applied</span>
        </div>
        <!-- Grouped by purpose, each collapsed with its current value on the summary row (#886). -->
        <section aria-labelledby="{uid}-adv-retention" class="space-y-3">
          <h4 id="{uid}-adv-retention" class="text-xs font-semibold uppercase tracking-wide text-text-dim">Retention &amp; verification</h4>
          <!-- Advanced: Retention -->
          <div class="relative">
            {@render summaryTip("Retention Policy", "'Keep Last N' retains only the most recent N backups. 'Keep For N Days' removes backups older than N days. Both limits apply – whichever triggers first will prune old backups. Leave a field empty or at 0 for no limit.")}
            <details class="group">
              {@render sectionSummary('retention', 'Retention Policy')}
              {@render noRetentionNote()}
              <div class="grid grid-cols-1 sm:grid-cols-2 gap-4 mt-3 pl-6">
                <div>
                  <label for="retention_count" class="block text-xs font-medium text-text-muted mb-1">Keep Last</label>
                  <div class="flex items-center gap-2">
                    <input id="retention_count" type="number" bind:value={form.retention_count} aria-invalid={numberProblems.retention_count ? 'true' : undefined} aria-describedby={numberProblems.retention_count ? `${uid}-number-retention` : undefined} min="0" placeholder="No limit"
                      class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text" />
                    <span class="text-xs text-text-dim shrink-0">backups</span>
                  </div>
                </div>
                <div>
                  <label for="retention_days" class="block text-xs font-medium text-text-muted mb-1">Keep For</label>
                  <div class="flex items-center gap-2">
                    <input id="retention_days" type="number" bind:value={form.retention_days} aria-invalid={numberProblems.retention_days ? 'true' : undefined} aria-describedby={numberProblems.retention_days ? `${uid}-number-retention` : undefined} min="0" placeholder="No limit"
                      class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text" />
                    <span class="text-xs text-text-dim shrink-0">days</span>
                  </div>
                </div>
              </div>
              {@render numberProblem('retention', ['retention_count', 'retention_days'])}
            </details>
          </div>

          <!-- Advanced: Long-Term Retention (LTR) -->
          <div class="relative">
            {@render summaryTip("Long-Term Retention (LTR)", "Keep N latest, plus the most recent backup per day/week/month/year. A single backup can fill multiple buckets. If any of these is > 0, the simple Retention Policy above is ignored for this job.")}
            <details class="group">
              {@render sectionSummary('ltr', 'Long-Term Retention (LTR)')}
              {@render noRetentionNote()}
              <div class="grid grid-cols-2 sm:grid-cols-5 gap-3 mt-3 pl-6">
                <div>
                  <label for="keep_latest" class="block text-xs font-medium text-text-muted mb-1">Latest</label>
                  <input id="keep_latest" type="number" bind:value={form.keep_latest} aria-invalid={numberProblems.keep_latest ? 'true' : undefined} aria-describedby={numberProblems.keep_latest ? `${uid}-number-ltr` : undefined} min="0" placeholder="0"
                    class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text" />
                </div>
                <div>
                  <label for="keep_daily" class="block text-xs font-medium text-text-muted mb-1">Daily</label>
                  <input id="keep_daily" type="number" bind:value={form.keep_daily} aria-invalid={numberProblems.keep_daily ? 'true' : undefined} aria-describedby={numberProblems.keep_daily ? `${uid}-number-ltr` : undefined} min="0" placeholder="0"
                    class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text" />
                </div>
                <div>
                  <label for="keep_weekly" class="block text-xs font-medium text-text-muted mb-1">Weekly</label>
                  <input id="keep_weekly" type="number" bind:value={form.keep_weekly} aria-invalid={numberProblems.keep_weekly ? 'true' : undefined} aria-describedby={numberProblems.keep_weekly ? `${uid}-number-ltr` : undefined} min="0" placeholder="0"
                    class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text" />
                </div>
                <div>
                  <label for="keep_monthly" class="block text-xs font-medium text-text-muted mb-1">Monthly</label>
                  <input id="keep_monthly" type="number" bind:value={form.keep_monthly} aria-invalid={numberProblems.keep_monthly ? 'true' : undefined} aria-describedby={numberProblems.keep_monthly ? `${uid}-number-ltr` : undefined} min="0" placeholder="0"
                    class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text" />
                </div>
                <div>
                  <label for="keep_yearly" class="block text-xs font-medium text-text-muted mb-1">Yearly</label>
                  <input id="keep_yearly" type="number" bind:value={form.keep_yearly} aria-invalid={numberProblems.keep_yearly ? 'true' : undefined} aria-describedby={numberProblems.keep_yearly ? `${uid}-number-ltr` : undefined} min="0" placeholder="0"
                    class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text" />
                </div>
              </div>
              {@render numberProblem('ltr', ['keep_latest', 'keep_daily', 'keep_weekly', 'keep_monthly', 'keep_yearly'])}
              {#if ltrActive}
                <p class="mt-2 pl-6 text-xs text-warning">Long-Term Retention is active – the simple Retention Policy above is ignored for this job.</p>
                {#if editing}
                  <div class="mt-3 pl-6 text-xs">
                    {#if retentionPreviewLoading}
                      <span class="text-text-muted">Calculating preview…</span>
                    {:else if retentionPreview && Array.isArray(retentionPreview.kept_with_ancestors) && Array.isArray(retentionPreview.kept_directly) && Array.isArray(retentionPreview.would_delete)}
                      <div class="bg-surface-3/50 border border-border rounded-lg p-3">
                        <p class="text-text font-medium">
                          Would keep {retentionPreview.kept_with_ancestors.length} of {retentionPreview.total_restore_points} current restore points
                        </p>
                        <p class="text-text-muted mt-1">
                          {retentionPreview.would_delete.length} would be pruned · {retentionPreview.kept_directly.length} kept directly · {retentionPreview.kept_with_ancestors.length - retentionPreview.kept_directly.length} kept as chain ancestors
                        </p>
                        {#if retentionPreview.server_managed?.length > 0}
                          <p class="text-text-muted mt-1">
                            {retentionPreview.server_managed.length} of the kept ones {retentionPreview.server_managed.length === 1 ? 'is' : 'are'} on Proxmox Backup Server, which manages the retention there. Its prune jobs can delete them.
                          </p>
                        {/if}
                      </div>
                    {:else if retentionPreviewError}
                      <span class="text-danger">Preview unavailable: {retentionPreviewError}</span>
                    {/if}
                  </div>
                {:else}
                  <p class="mt-2 pl-6 text-xs text-text-dim">Save the job first to see how many existing restore points this policy would keep.</p>
                {/if}
              {/if}
            </details>
          </div>

          <!-- Advanced: Verification -->
          <div class="relative">
            {@render summaryTip("Backup Verification", "Right after each backup, re-reads the archive and checksums it to confirm nothing was corrupted in transit. Adds time but catches problems while you can still re-run. Recommended: on for important jobs.")}
            <details class="group" bind:this={verificationDetails}>
              {@render sectionSummary('verification', 'Backup Verification')}
              <div class="mt-3 pl-6">
                <div class="flex items-start gap-3">
                  <Switch
                    native
                    bind:checked={() => form.verify_backup && !nothingToVerify, (on) => (form.verify_backup = on)}
                    disabled={nothingToVerify}
                    id="job-verify-backup"
                    aria-labelledby="verify-backup-label"
                    aria-describedby={verifyCost ? 'verify-backup-help verify-backup-warning' : 'verify-backup-help'}
                    class="mt-0.5"
                  />
                  <div>
                    <label for="job-verify-backup" id="verify-backup-label" class="block text-sm text-text">Verify backups after writing</label>
                    <p id="verify-backup-help" class="text-xs text-text-dim mt-0.5">Reads each file back from storage and validates SHA-256 checksums. Adds a small amount of time but ensures backup integrity.{#if nothingToVerify} Vault cannot verify backups on {unverifiedNames}: set up a verify job on Proxmox Backup Server instead.{:else if unverifiedNames} This does not apply to {unverifiedNames}: run a verify job there instead.{/if}</p>
                  </div>
                </div>
                {#if verifyCost}
                  <VerifyCostWarning id="verify-backup-warning" providerCharges={verifyCost.providerCharges} />
                {/if}
              </div>
            </details>
          </div>

          <!-- Advanced: Scheduled verification (Feature A) -->
          <div class="relative">
            {@render summaryTip("Scheduled verification", "Periodically checks that your latest backup is still intact on its destination. Quick: confirms the files exist at the right size (no download). Deep: re-downloads and checksums everything to catch silent corruption. Recommended: Quick, or Deep for critical data.")}
            <details class="group">
              {@render sectionSummary('verifySchedule', 'Scheduled verification')}
              <div class="mt-3 pl-6 space-y-3">
                <label class="flex items-center gap-2 min-h-6 text-sm text-text-muted">
                  <input type="checkbox" checked={verifyEnabled} onchange={toggleVerifyEnabled}
                    disabled={!verifyEnabled && !anySupports(formDestinations, 'verification')} class="accent-vault" />
                  Run verification on a schedule
                </label>
                {#if !anySupports(formDestinations, 'verification')}
                  <p class="text-xs text-text-dim">This Destination does not support Verification by Vault.</p>
                {:else if unverifiedNames}
                  <p class="text-xs text-text-dim">Vault skips {unverifiedNames}: run a verify job there instead.</p>
                {/if}
                {#if verifyEnabled}
                  <div class="bg-surface-3/50 border border-border rounded-lg p-3">
                    <ScheduleBuilder bind:value={form.verify_schedule} onerror={(msg) => (scheduleErrors.verify = msg)} />
                  </div>
                  <div>
                    <label for="verify_mode" class="block text-xs font-medium text-text-muted mb-1">Mode</label>
                    <select id="verify_mode" bind:value={form.verify_mode}
                      class="w-full sm:w-auto px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text">
                      <option value="quick">Quick (HEAD + size, no bandwidth)</option>
                      <option value="deep">Deep (full SHA-256 reread)</option>
                    </select>
                  </div>
                {/if}
              </div>
            </details>
          </div>

          <!-- Advanced: Scheduled Restore Drills (#795) -->
          <div class="relative">
            {@render summaryTip("Scheduled Restore Drills", "Proves your Database Dumps actually restore and load, not only that the files are intact. Each drill restores the latest Restore Point's dumps into throwaway staging, checks them, and removes the staging. Empty means manual drills only; the weekly preset runs on Sundays at 05:00.")}
            <details class="group">
              {@render sectionSummary('drillSchedule', 'Scheduled Restore Drills')}
              <div class="mt-3 pl-6">
                {#if !anySupports(formDestinations, 'restore_drills')}
                  <p class="text-xs text-text-dim mb-2">This Destination does not support Restore Drills.</p>
                {:else if undrilledNames}
                  <p class="text-xs text-text-dim mb-2">Restore Drills skip {undrilledNames} and test the backup on another Destination.</p>
                {/if}
                <DrillScheduleOptions bind:value={form.drill_schedule}
                  disabled={!form.drill_schedule && !anySupports(formDestinations, 'restore_drills')} onerror={(msg) => (scheduleErrors.drill = msg)} />
              </div>
            </details>
          </div>

          <!-- Advanced: Scheduled full backup (issue #322) -->
          {#if form.backup_type_chain !== 'full'}
            <div class="relative">
              {@render summaryTip("Scheduled full backup", "Runs a full backup on its own cadence, in addition to this job's schedule. Incremental and differential runs chain from the most recent full, so a periodic full keeps restore chains short and bounds how much a single damaged archive can cost you. Without this you need a duplicate job that differs only in backup type.")}
              <details class="group">
                {@render sectionSummary('fullSchedule', 'Scheduled full backup')}
                <div class="mt-3 pl-6 space-y-3">
                  <label class="flex items-center gap-2 min-h-6 text-sm text-text-muted">
                    <input type="checkbox" checked={fullBackupEnabled} onchange={toggleFullBackupEnabled} class="accent-vault" />
                    Run a full backup on a schedule
                  </label>
                  {#if fullBackupEnabled}
                    <div class="bg-surface-3/50 border border-border rounded-lg p-3">
                      <ScheduleBuilder bind:value={form.full_backup_schedule} onerror={(msg) => (scheduleErrors.full = msg)} />
                    </div>
                    <p class="text-xs text-text-dim">
                      This runs in addition to the job's own schedule above. The
                      {form.backup_type_chain === 'incremental' ? 'incremental' : 'differential'}
                      runs that follow chain from it, so the chain restarts at each full.
                    </p>
                  {/if}
                </div>
              </details>
            </div>
          {/if}
        </section>

        {#if showAutoInclude || hasVMs || hasContainers || hasFolders || hasFlash}
          <section aria-labelledby="{uid}-adv-workload" class="space-y-3">
            <h4 id="{uid}-adv-workload" class="text-xs font-semibold uppercase tracking-wide text-text-dim">Workload options</h4>
            {#if showAutoInclude}
              <div class="relative">
                {@render summaryTip("Auto-Include New Containers", "Automatically adds newly created Docker containers to this job on each backup run, and automatically prunes deleted containers.")}
                <details class="group">
                  {@render sectionSummary('autoInclude', 'Auto-Include New Containers')}
                  <div class="mt-3 pl-6">
                    <div class="flex items-start gap-3">
                      <Switch
                        native
                        bind:checked={form.auto_include_containers}
                        label="Automatically back up new containers"
                        class="mt-0.5"
                      />
                      <div>
                        <p class="text-sm text-text">Automatically back up newly discovered containers</p>
                        <p class="text-xs text-text-dim mt-0.5">New Docker containers on this server are automatically enrolled into this job on each backup run. Auto-added containers default to backing up appdata mounts and named volumes; non-appdata bind mounts (e.g. large media shares) are excluded by default until reviewed under Container Settings, Mounts &amp; Exclusions. Containers carrying the <code class="text-vault-text font-mono text-2xs">vault.exclude</code> label are skipped.</p>
                      </div>
                    </div>
                  </div>
                </details>
              </div>
            {/if}

            {#if hasVMs && form.vm_mode === 'cold'}
              <div class="relative">
                {@render summaryTip("Cold VM Shutdown", "A cold backup asks each running VM to shut down, waits for the graceful shutdown timeout, then follows your choice if the VM is still running.")}
                <details class="group">
                  {@render sectionSummary('vmShutdown', 'Cold VM Shutdown')}
                  <div class="mt-3 pl-6">
                    <VMShutdownOptions
                      bind:timeout={form.vm_shutdown_timeout_seconds}
                      bind:policy={form.vm_shutdown_failure_policy}
                    />
                  </div>
                </details>
              </div>
            {/if}

            {#if hasVMs}
              <div class="relative">
                {@render summaryTip("VM Restore Verification", "After restoring a VM that was running at backup time, Vault auto-starts it and checks that it came up successfully.")}
                <details class="group">
                  {@render sectionSummary('vmVerify', 'VM Restore Verification')}
                  <div class="space-y-4 mt-3 pl-6">
                    <p class="text-xs text-text-dim">Applies only when a VM was running at backup time and Vault auto-starts it after restore.</p>
                    {#each selectedVMItems as vmItem (vmItem.item_name)}
                      {@const verify = getVMRestoreVerifySettings(vmItem)}
                      {@const verifyIdBase = `vm-restore-verify-${vmItem.sort_order ?? 0}`}
                      <div class="bg-surface-3/50 border border-border rounded-lg p-4 space-y-4">
                        <div>
                          <p class="text-sm font-medium text-text">{vmItem.item_name}</p>
                          <p class="text-xs text-text-dim mt-0.5">Choose how Vault decides the VM is really ready after it starts.</p>
                        </div>

                        <div>
                          <div class="block text-xs font-medium text-text-muted mb-1.5">
                            <label for={`${verifyIdBase}-mode`}>Readiness Check</label>
                            <Tooltip label="Readiness Check" text="Running State: quick check that the VM is powered on. QEMU Guest Agent: waits for the guest OS to respond. TCP Service: waits for a specific port to accept connections." />
                          </div>
                          <select
                            id={`${verifyIdBase}-mode`}
                            value={verify.mode}
                            onchange={(e) => updateVMRestoreVerifySetting(vmItem.item_name, 'restore_verify_mode', e.currentTarget.value)}
                            class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text"
                          >
                            {#each vmRestoreVerifyModes as mode (mode.value)}
                              <option value={mode.value}>{mode.label}</option>
                            {/each}
                          </select>
                          <p class="text-xs text-text-dim mt-1">{vmRestoreVerifyModes.find((mode) => mode.value === verify.mode)?.description}</p>
                        </div>

                        {#if verify.mode !== 'running'}
                          <div class="grid gap-4 sm:grid-cols-2">
                            <div>
                              <label for={`${verifyIdBase}-timeout`} class="block text-xs font-medium text-text-muted mb-1.5">Timeout</label>
                              <div class="flex items-center gap-2">
                                <input
                                  id={`${verifyIdBase}-timeout`}
                                  type="number"
                                  min="1"
                                  value={verify.timeout}
                                  oninput={(e) => updateVMRestoreVerifySetting(vmItem.item_name, 'restore_verify_timeout_seconds', e.currentTarget.value)}
                                  class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text"
                                />
                                <span class="text-xs text-text-dim shrink-0">seconds</span>
                              </div>
                            </div>

                            {#if verify.mode === 'tcp'}
                              <div>
                                <label for={`${verifyIdBase}-port`} class="block text-xs font-medium text-text-muted mb-1.5">TCP Port</label>
                                <input
                                  id={`${verifyIdBase}-port`}
                                  type="number"
                                  min="1"
                                  max="65535"
                                  value={verify.port}
                                  oninput={(e) => updateVMRestoreVerifySetting(vmItem.item_name, 'restore_verify_tcp_port', e.currentTarget.value)}
                                  class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text"
                                  placeholder="8123"
                                />
                              </div>

                              <div class="sm:col-span-2">
                                <label for={`${verifyIdBase}-host`} class="block text-xs font-medium text-text-muted mb-1.5">Host <span class="text-text-dim">(optional)</span></label>
                                <input
                                  id={`${verifyIdBase}-host`}
                                  type="text"
                                  value={verify.host}
                                  oninput={(e) => updateVMRestoreVerifySetting(vmItem.item_name, 'restore_verify_tcp_host', e.currentTarget.value)}
                                  class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text"
                                  placeholder="Auto-detect from libvirt"
                                />
                                <p class="text-xs text-text-dim mt-1">Leave blank to let Vault ask libvirt for the guest address. Set an explicit host when the VM uses a fixed address or libvirt cannot report it.</p>
                              </div>
                            {/if}
                          </div>
                        {/if}
                      </div>
                    {/each}
                  </div>
                </details>
              </div>
            {/if}

            {#if hasContainers}
              <details class="group">
                {@render sectionSummary('containers', 'Container Settings, Mounts & Exclusions')}
                <div class="space-y-4 mt-3 pl-6">
                  <p class="text-xs text-text-dim">Choose which mount points each container backs up. Container backups include appdata mounts by default based on the configured <a href="#/settings/general" class="text-vault-text hover:underline">Appdata Path</a>. Non-appdata bind mounts (e.g. large media or library paths) and shared data are excluded by default to prevent accidental multi-terabyte backups, while Docker named volumes and appdata mounts remain included. You can check any overridable mount to include it. System paths (like /dev, /etc/localtime or raw disks) are never backed up and cannot be included.</p>
                  {#each selectedContainerItems as cItem (cItem.item_name)}
                    {@const currentExclusions = getExclusionPaths(cItem)}
                    {@const preset = containerPresets[cItem.item_name]}
                    {@const allPresetLoaded = preset ? preset.every(p => currentExclusions.includes(p)) : false}
                    {@const mounts = containerMounts[cItem.item_name]}
                    {@const exclId = `${uid}-cexcl-${cItem.item_name}`}
                    <div class="bg-surface-3/50 border border-border rounded-lg p-4 space-y-3">
                      <p class="text-sm font-medium text-text">{cItem.item_name}</p>

                      <ContainerItemOverrides
                        name={cItem.item_name}
                        settings={parseItemSettings(cItem)}
                        groups={jobContainerGroups}
                        onchange={(patch) => updateContainerOverrides(cItem.item_name, patch)}
                      />

                      <SQLiteBackupToggle
                        name={cItem.item_name}
                        itemType="container"
                        settings={parseItemSettings(cItem)}
                        onchange={(value) => updateSQLiteBackup('container', cItem.item_name, value)}
                      />

                      <!-- Database Dump (issues #259, #792). Offered only for containers
                           discovery recognised as a database server. -->
                      {#if isDatabaseContainer(cItem)}
                        <DatabaseDumpToggle
                          name={cItem.item_name}
                          kind={getDatabaseKind(cItem)}
                          checked={getDatabaseDump(cItem)}
                          onchange={(enabled) => updateDatabaseDump(cItem.item_type, cItem.item_name, enabled)}
                        />
                        {#if getDatabaseDump(cItem)}
                          <!-- Drill Target (#856), or a custom Restore Drill image (#855). -->
                          <DrillTargetSelect
                            name={cItem.item_name}
                            kind={getDatabaseKind(cItem)}
                            targets={drillTargets}
                            loadError={drillTargetsError}
                            onretry={loadDrillTargets}
                            value={parseItemSettings(cItem).drill_target || ''}
                            onchange={(target) => updateContainerOverrides(cItem.item_name, target ? { drill_target: target, drill_image: null } : { drill_target: null })}
                          />
                          {#if !parseItemSettings(cItem).drill_target}
                            <DrillImageInput
                              name={cItem.item_name}
                              kind={getDatabaseKind(cItem)}
                              value={parseItemSettings(cItem).drill_image || ''}
                              onchange={(image) => updateContainerOverrides(cItem.item_name, { drill_image: image })}
                              onvalidity={(valid) => setDrillImageValidity(cItem.item_name, valid)}
                            />
                          {/if}
                        {/if}
                      {/if}

                      <!-- Mount point toggles -->
                      {#if mounts === undefined}
                        <p class="text-xs text-text-dim italic">Loading mount points…</p>
                      {:else if mounts === null}
                        <p class="text-xs text-text-dim italic">
                          Mount points could not be read for this container. The backup still runs and will discover
                          mounts dynamically at backup time according to your exclusion rules.
                        </p>
                      {:else if mounts.length === 0}
                        <p class="text-xs text-text-dim italic">
                          No bind mounts or named volumes detected. Vault still backs up this container's image,
                          its configuration and its Unraid template, so it can be recreated exactly as it is now.
                        </p>
                      {:else}
                        <div class="space-y-1.5">
                          {#each mounts as mount (mount.destination)}
                            {@const isOverridable = mount.auto_skip && mount.overridable}
                            {@const included = isOverridable
                              ? (isMountForceIncluded(cItem, mount.destination) && !isMountWholeExcluded(cItem, mount.destination))
                              : (!mount.auto_skip && !isMountWholeExcluded(cItem, mount.destination))}
                            {@const isDisabled = mount.auto_skip && !mount.overridable}
                            <label class="flex items-start gap-2.5 py-1 {isDisabled ? 'opacity-60' : 'cursor-pointer'}">
                              <input
                                type="checkbox"
                                class="mt-0.5 accent-vault"
                                checked={included}
                                disabled={isDisabled}
                                onchange={(e) => {
                                  if (isOverridable) {
                                    toggleForceIncludeMount(cItem.item_name, mount.destination, e.currentTarget.checked)
                                  } else {
                                    toggleExcludedMount(cItem.item_name, mount.destination, e.currentTarget.checked)
                                  }
                                }}
                              />
                              <span class="min-w-0 flex-1">
                                <span class="flex items-center gap-2 flex-wrap">
                                  <span class="text-sm font-mono text-text">{mount.destination}</span>
                                  {#if isOverridable && included}
                                    <span class="text-2xs uppercase tracking-wide px-1.5 py-0.5 rounded bg-vault/15 text-vault-text border border-vault/30 font-medium">included (override)</span>
                                  {:else if mount.auto_skip}
                                    <span class="text-2xs uppercase tracking-wide px-1.5 py-0.5 rounded bg-surface-4 text-text-muted border border-border">auto-excluded</span>
                                  {/if}
                                  {#if mount.type === 'volume'}
                                    <span class="text-2xs uppercase tracking-wide px-1.5 py-0.5 rounded bg-surface-4 text-text-muted border border-border">named volume</span>
                                  {/if}
                                </span>
                                <span class="block text-xs text-text-dim font-mono truncate" title={mount.source}>{mount.source}{#if mount.auto_skip && mount.skip_reason} · {mount.skip_reason}{/if}</span>
                              </span>
                            </label>
                          {/each}
                        </div>
                      {/if}

                      <!-- Advisory notes/warnings for known apps (e.g. Immich DB) -->
                      {#if containerPresetMeta[cItem.item_name]}
                        {@const meta = containerPresetMeta[cItem.item_name]}
                        {#each meta.warnings as warning, warningIndex (`${warning}:${warningIndex}`)}
                          <div class="flex items-start gap-2 rounded-lg border border-warning/30 bg-warning/10 px-3 py-2 text-xs text-warning">
                            <svg aria-hidden="true" class="w-4 h-4 shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/>
                            </svg>
                            <span>{warning}</span>
                          </div>
                        {/each}
                        {#each meta.notes as note, noteIndex (`${note}:${noteIndex}`)}
                          <p class="text-xs text-text-dim">{note}</p>
                        {/each}
                      {/if}

                      <!-- Additional path exclusions (globs / subpaths) -->
                      <div class="space-y-2 pt-1 border-t border-border/60">
                        <label for={exclId} class="block text-xs font-medium text-text-muted">Additional path exclusions<span class="sr-only"> for {cItem.item_name}</span></label>
                        <p id="{exclId}-help" class="text-xs text-text-dim">For subpaths within an included mount or glob patterns. One per line, e.g. /config/Cache or *.log.</p>
                        {#if preset}
                          <button
                            type="button"
                            disabled={allPresetLoaded}
                            onclick={() => {
                              const merged = [...new Set([...currentExclusions, ...preset])]
                              updateExclusionPaths('container', cItem.item_name, merged)
                            }}
                            class="text-xs px-3 py-1.5 rounded-lg border transition-colors {allPresetLoaded ? 'border-success/30 text-success bg-success/10 cursor-default' : 'border-vault/30 text-vault-text hover:bg-vault/10 cursor-pointer'}"
                          >
                            {allPresetLoaded ? 'Recommended exclusions loaded' : 'Load recommended exclusions'}
                          </button>
                        {/if}

                        <textarea
                          id={exclId}
                          aria-describedby="{exclId}-help"
                          value={currentExclusions.join('\n')}
                          oninput={(e) => {
                            const paths = e.currentTarget.value.split('\n').map(p => p.trim()).filter(Boolean)
                            updateExclusionPaths('container', cItem.item_name, paths)
                          }}
                          placeholder={`/config/Cache
    *.log`}
                          rows="3"
                          class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text font-mono resize-y placeholder:text-text-muted"
                        ></textarea>
                      </div>
                    </div>
                  {/each}
                </div>
              </details>
            {/if}

            {#if hasFolders || hasFlash}
              <details class="group">
                {@render sectionSummary('folders', 'Folder Settings & Exclusions')}
                <div class="space-y-4 mt-3 pl-6">
                  <p class="text-xs text-text-dim">Exclude subpaths or glob patterns from folder/flash backups. One per line, e.g. .Recycle.Bin or *.log.</p>
                  {#each selectedFolderItems as fItem (`${fItem.item_name}:${fItem.item_id}`)}
                    {@const fExclId = `${uid}-fexcl-${fItem.item_name}`}
                    <div class="bg-surface-3/50 border border-border rounded-lg p-4 space-y-3">
                      <label for={fExclId} class="block text-sm font-medium text-text" title={itemDisplayLabel(fItem)}><span class="sr-only">Exclusions for </span>{itemDisplayLabel(fItem)}</label>
                      {#if isFlashItem(fItem)}
                        <FlashDriveOptions item={fItem} onchange={replaceFormItem} />
                      {:else}
                        <SQLiteBackupToggle
                          name={itemDisplayLabel(fItem)}
                          itemType="folder"
                          settings={parseItemSettings(fItem)}
                          onchange={(value) => updateSQLiteBackup('folder', fItem.item_name, value)}
                        />
                      {/if}
                      {#if getRecommendedExclusions(fItem).length > 0}
                        <p class="text-xs text-vault-text">Recycle Bin plugin detected "{getRecommendedExclusions(fItem).join(', ')}" excluded automatically. Edit below to change.</p>
                      {/if}
                      <textarea
                        id={fExclId}
                        value={getExclusionPaths(fItem).join('\n')}
                        oninput={(e) => {
                          const paths = e.currentTarget.value.split('\n').map(p => p.trim()).filter(Boolean)
                          updateExclusionPaths('folder', fItem.item_name, paths)
                        }}
                        placeholder={`.Recycle.Bin
    *.log`}
                        rows="3"
                        class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text font-mono resize-y placeholder:text-text-muted"
                      ></textarea>
                    </div>
                  {/each}
                </div>
              </details>
            {/if}
          </section>
        {/if}

        <section aria-labelledby="{uid}-adv-alerts" class="space-y-3">
          <h4 id="{uid}-adv-alerts" class="text-xs font-semibold uppercase tracking-wide text-text-dim">Alerts &amp; monitoring</h4>
          <!-- Advanced: Notifications -->
          <div class="relative">
            {@render summaryTip("Notifications", "Notify On picks which backup outcomes alert. Each Notification Channel must also subscribe to the event. Never mutes this Job’s backup alerts on every channel.")}
            <details class="group">
              {@render sectionSummary('notifications', 'Notifications')}
              <div class="mt-3 pl-6">
                <label for="notify_on" class="block text-xs font-medium text-text-muted mb-1">Notify On</label>
                <select
                  id="notify_on"
                  bind:value={form.notify_on}
                  class="w-full sm:w-auto px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text focus:outline-none focus:ring-2 focus:ring-vault/50 focus:border-vault"
                >
                  <option value="always">All backups (success &amp; failure)</option>
                  <option value="failure">Failures only</option>
                  <option value="never">Never</option>
                </select>
                <JobChannelPicker bind:selected={form.notification_channel_ids} />
              </div>
            </details>
          </div>

          <!-- Advanced: Dead Man's Switch (#788) -->
          <div class="relative">
            {#key editing?.id}
              <JobDeadMansSwitch jobId={editing?.id ?? null} />
            {/key}
          </div>

          <!-- Advanced: Anomaly sensitivity override (Task 19) – only when anomaly detection is enabled -->
          {#if getAnomalyEnabled()}
          <div class="relative">
            {@render summaryTip("Anomaly sensitivity", "Override the global anomaly detection sensitivity for this job. '(default)' uses the value configured in Settings → General.")}
            <details class="group">
              {@render sectionSummary('anomaly', 'Anomaly sensitivity')}
              <div class="mt-3 pl-6">
                <label for="anomaly-sensitivity-override" class="block text-xs font-medium text-text-muted mb-1">
                  Sensitivity <span class="text-text-dim">(blank = global default)</span>
                </label>
                <select
                  id="anomaly-sensitivity-override"
                  bind:value={form.anomaly_sensitivity}
                  class="w-full sm:w-auto px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text focus:outline-none focus:ring-2 focus:ring-vault/50 focus:border-vault"
                >
                  <option value="">(default)</option>
                  <option value="strict">Strict – flag small deviations</option>
                  <option value="balanced">Balanced</option>
                  <option value="permissive">Permissive – flag large deviations only</option>
                </select>
              </div>
            </details>
          </div>
          {/if}
        </section>

        <section aria-labelledby="{uid}-adv-automation" class="space-y-3">
          <h4 id="{uid}-adv-automation" class="text-xs font-semibold uppercase tracking-wide text-text-dim">Performance &amp; automation</h4>
          <!-- Advanced: Scripts -->
          <div class="relative">
            {@render summaryTip("Scripts", "Pre-backup scripts run before any containers are stopped. Post-backup scripts run after all items are backed up. Environment variables like VAULT_JOB_NAME and VAULT_STATUS are available.")}
            <details class="group">
              {@render sectionSummary('scripts', 'Scripts')}
              <div class="space-y-4 mt-3 pl-6">
                <ScriptBrowser bind:value={form.pre_script} label="Pre-Backup Script" placeholder="/path/to/script.sh" />
                <ScriptBrowser bind:value={form.post_script} label="Post-Backup Script" placeholder="/path/to/script.sh" />
              </div>
            </details>
          </div>

          <!-- Advanced: Retry policy override (Task 11 – resilience hardening) -->
          <div class="relative">
            {@render summaryTip("Override retry policy", "Per-job retry settings that override the global defaults in Settings. Leave blank to use the global values. Failed runs are retried in the background after each delay.")}
            <details class="group">
              {@render sectionSummary('retry', 'Override retry policy')}
              <div class="grid grid-cols-1 sm:grid-cols-2 gap-4 mt-3 pl-6">
                <div>
                  <label for="retry-max-override" class="block text-xs font-medium text-text-muted mb-1">Max retries <span class="text-text-dim">(blank = global)</span></label>
                  <input
                    id="retry-max-override"
                    type="number"
                    min="0"
                    max="10"
                    bind:value={form.retry_max_override} aria-invalid={numberProblems.retry_max_override ? 'true' : undefined} aria-describedby={numberProblems.retry_max_override ? `${uid}-number-retry_max_override` : undefined}
                    placeholder="Global default"
                    class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text placeholder:text-text-muted"
                  />
                </div>
                <div>
                  <div class="block text-xs font-medium text-text-muted mb-1">Delays between retries <span class="text-text-dim">(blank = global)</span></div>
                  <RetryDelaysEditor bind:value={form.retry_delays_override} placeholder="Use global default" />
                </div>
              </div>
              {@render numberProblem('retry_max_override', ['retry_max_override'])}
            </details>
          </div>

          <!-- Advanced: Max parallel uploads (Task 12 – storage resilience) -->
          <div class="relative">
            {@render summaryTip("Upload concurrency", "How many files upload to the destination at once. Higher is faster on fast links; set to 1 for fragile or rate-limited remotes.")}
            <details class="group">
              {@render sectionSummary('concurrency', 'Upload concurrency')}
              <div class="mt-3 pl-6">
                <label for="job_parallel" class="block text-xs font-medium text-text-muted mb-1">
                  Max parallel uploads <span class="text-text-dim">(1–16)</span>
                </label>
                <input
                  id="job_parallel"
                  type="number"
                  min="1"
                  max="16"
                  bind:value={form.max_parallel_uploads} aria-invalid={numberProblems.max_parallel_uploads ? 'true' : undefined} aria-describedby={numberProblems.max_parallel_uploads ? `${uid}-number-max_parallel_uploads` : undefined}
                  class="w-full sm:w-32 px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text"
                />
                {@render numberProblem('max_parallel_uploads', ['max_parallel_uploads'])}
                <p class="text-xs text-text-dim mt-1">Higher values are faster on reliable high-bandwidth links. Lower to 1 for slow or rate-limited remotes to avoid dropped connections.</p>
              </div>
            </details>
          </div>

          <div class="relative">
            {@render summaryTip("Adaptive Backup", "Checks whether this job's containers, VMs, or folders are actively in use before each scheduled run. Busy workloads (e.g. Plex mid-stream, a folder still being written to) postpone the backup, re-checking every few minutes until idle — or until the max-postpone window elapses, when the backup runs anyway. Manual Run Now always runs immediately. Idle thresholds are configured in Settings.")}
            <details class="group">
              {@render sectionSummary('adaptive', 'Adaptive Backup')}
              <div class="mt-3 pl-6">
                <div class="flex items-start gap-3">
                  <Switch
                    native
                    bind:checked={form.adaptive_enabled}
                    label="Only back up when workloads are idle"
                    class="mt-0.5"
                  />
                  <div>
                    <p class="text-sm text-text">Only back up when workloads are idle</p>
                    <p class="text-xs text-text-dim mt-0.5">Scheduled runs are postponed while containers or VMs are busy (CPU/network) or folders were recently written to, and retried automatically once things quiet down.</p>
                  </div>
                </div>
              </div>
            </details>
          </div>
        </section>
      </div>

    {/if}

    <!-- Step 4 · Name & review — details then the plain-language summary -->
    {#if expressMode}
      <h3 id="{uid}-section-name" tabindex="-1" class="text-sm font-semibold text-text mb-4 outline-none scroll-mt-4 mt-8 pt-6 border-t border-border">Name &amp; review</h3>
    {/if}
    {#if expressMode || step === 4}
      <div class="space-y-5">
        <div>
          <div class="block text-sm font-medium text-text-muted mb-1.5">
            <label for="name">Job Name</label>
            <Tooltip label="Job Name" text="Used for display and log identification. No strict naming constraints." />
          </div>
          <input id="name" type="text" bind:value={form.name} required aria-required="true"
            oninput={() => { nameTouched = true; nameError = '' }}
            aria-invalid={nameError ? 'true' : undefined}
            aria-describedby={nameError ? `${uid}-name-error` : !nameTouched && suggestedName ? `${uid}-name-hint` : undefined}
            class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border rounded-lg text-sm text-text placeholder-text-muted focus:border-vault focus:ring-1 focus:ring-vault {nameError ? 'border-danger' : 'border-border'}" placeholder="e.g. Nightly appdata backup" />
          {#if nameError}
            <p id="{uid}-name-error" class="mt-1 text-xs text-danger">{nameError}</p>
          {:else if !nameTouched && suggestedName}
            <p id="{uid}-name-hint" class="mt-1 text-xs text-text-dim">Suggested from the backup types. Change it if you like.</p>
          {/if}
        </div>

        <div>
          <label for="desc" class="block text-sm font-medium text-text-muted mb-1.5">Description <span class="text-text-dim">(optional)</span></label>
          <input id="desc" type="text" bind:value={form.description}
            class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text placeholder-text-muted" placeholder="e.g. Production containers" />
        </div>
      </div>

    {/if}

    <!-- Step 4 (cont.) · Review — plain-language summary of the job -->
    {#if expressMode || step === 4}
      <div class="space-y-5 mt-6 pt-6 border-t border-border">
        <!-- Summary card -->
        <div class="bg-surface-3/50 border border-border rounded-lg p-4 space-y-3 text-sm">
          <div class="flex justify-between">
            <span class="text-text-muted">Job Name</span>
            {#if form.name.trim()}
              <span class="text-text font-medium">{form.name}</span>
            {:else}
              <span class="text-text-dim italic">Not set</span>
            {/if}
          </div>
          {#if form.description}
            <div class="flex justify-between">
              <span class="text-text-muted">Description</span>
              <span class="text-text">{form.description}</span>
            </div>
          {/if}
          <div class="flex justify-between">
            <span class="text-text-muted">Items</span>
            <span class="text-text">
              {#if hasContainers}{form.items.filter(i => i.item_type === 'container').length} container{form.items.filter(i => i.item_type === 'container').length !== 1 ? 's' : ''}{/if}
              {#if hasContainers && (hasVMs || hasFolders || hasFlash || hasPlugins || hasZFS)}, {/if}
              {#if hasVMs}{form.items.filter(i => i.item_type === 'vm').length} VM{form.items.filter(i => i.item_type === 'vm').length !== 1 ? 's' : ''}{/if}
              {#if hasVMs && (hasFolders || hasFlash || hasPlugins || hasZFS)}, {/if}
              {#if hasFolders}{form.items.filter(i => i.item_type === 'folder' && parseItemSettings(i).preset !== 'flash').length} folder{form.items.filter(i => i.item_type === 'folder' && parseItemSettings(i).preset !== 'flash').length !== 1 ? 's' : ''}{/if}
              {#if hasFolders && (hasFlash || hasPlugins || hasZFS)}, {/if}
              {#if hasFlash}{@const flashDriveCount = form.items.filter(i => i.item_type === 'folder' && parseItemSettings(i).preset === 'flash').length}{flashDriveCount} flash drive{flashDriveCount !== 1 ? 's' : ''}{/if}
              {#if hasFlash && (hasPlugins || hasZFS)}, {/if}
              {#if hasPlugins}{form.items.filter(i => i.item_type === 'plugin').length} plugin{form.items.filter(i => i.item_type === 'plugin').length !== 1 ? 's' : ''}{/if}
              {#if hasPlugins && hasZFS}, {/if}
              {#if hasZFS}{form.items.filter(i => i.item_type === 'zfs').length} ZFS dataset{form.items.filter(i => i.item_type === 'zfs').length !== 1 ? 's' : ''}{/if}
            </span>
          </div>
          <div class="flex justify-between">
            <span class="text-text-muted">Schedule</span>
            <span class="text-text">{describeSchedule(form.schedule)}</span>
          </div>
          <div class="flex justify-between gap-4">
            <span class="text-text-muted">{form.secondary_destinations.length > 0 ? 'Primary Storage' : 'Storage'}</span>
            <span class="text-text text-right">{getStorageName(form.storage_dest_id)}</span>
          </div>
          {#if form.secondary_destinations.length > 0}
            <div class="flex justify-between gap-4">
              <span class="text-text-muted shrink-0">Additional Destinations</span>
              <span class="text-text text-right">
                {form.secondary_destinations
                  .map((sd) => `${getStorageName(sd.storage_dest_id)}${sd.inherit_retention === false ? ' (custom retention)' : ''}`)
                  .join(', ')}
              </span>
            </div>
          {/if}
          <div class="flex justify-between">
            <span class="text-text-muted">Backup Type</span>
            <span class="text-text capitalize">{form.backup_type_chain}</span>
          </div>
          {#if hasContainers && jobDestinationModes.hasClassic && form.container_image_digest_only}
            <div class="flex justify-between">
              <span class="text-text-muted">Container Images</span>
              <span class="text-text">Digest-only</span>
            </div>
          {/if}
          <div class="flex justify-between">
            <span class="text-text-muted">Compression</span>
            <span class="text-text capitalize">{form.compression}{#if form.compression !== 'none' && form.compression_level} · {form.compression_level}{/if}</span>
          </div>
          <div class="flex justify-between">
            <span class="text-text-muted">Encryption</span>
            <span class="text-text capitalize">{form.encryption === 'age' && usesPassphrase ? 'Age (encrypted)' : keyfileNames ? 'PBS keyfile' : 'None'}</span>
          </div>
          {#if formFlashUnencrypted}
            <FlashEncryptionWarning compact />
          {/if}
          <div class="flex justify-between">
            <span class="text-text-muted">Retention</span>
            {#if formDestinations.length > 0 && !formDestinations.some(appliesRetention)}
              <span class="text-text">Managed by {noRetentionNames}</span>
            {:else if (form.keep_latest || 0) + (form.keep_daily || 0) + (form.keep_weekly || 0) + (form.keep_monthly || 0) + (form.keep_yearly || 0) > 0}
              <span class="text-text">
                LTR: {form.keep_latest || 0} latest / {form.keep_daily || 0} daily / {form.keep_weekly || 0} weekly / {form.keep_monthly || 0} monthly / {form.keep_yearly || 0} yearly
              </span>
            {:else}
              <span class="text-text">{retentionSummary(form)}</span>
            {/if}
          </div>
          <div class="flex justify-between">
            <span class="text-text-muted">Verification</span>
            <span class="text-text">{form.verify_backup && anySupports(formDestinations, 'verification') ? 'Enabled' : 'Disabled'}</span>
          </div>
          {#if form.pre_script || form.post_script}
            <div class="flex justify-between">
              <span class="text-text-muted">Scripts</span>
              <span class="text-text">{[form.pre_script ? 'Pre' : '', form.post_script ? 'Post' : ''].filter(Boolean).join(' + ')}</span>
            </div>
          {/if}
        </div>

        <!-- The stepper can skip step 3, so repeat the disclosure here (#457). -->
        {#if verifyCost}
          <VerifyCostWarning id="review-verify-backup-warning" providerCharges={verifyCost.providerCharges} toggleLocation={expressMode ? 'under Backup Verification above' : 'under Backup Verification in step 3'} />
        {/if}

        <!-- Enabled toggle -->
        <div class="flex items-center gap-3">
          <Switch
            native
            bind:checked={form.enabled}
            aria-labelledby="job-enabled-label"
          />
          <span id="job-enabled-label" class="text-sm text-text-muted">Enable scheduled execution</span>
        </div>
      </div>
    {/if}

  </form>
</Modal>

<!-- Add a destination without leaving the wizard (#687) -->
<Modal show={addingStorage} title="Add Storage" size="lg" onclose={requestCloseAddStorage}>
  {#if addingStorage}
    <StorageForm onsaved={onStorageAdded} oncancel={requestCloseAddStorage} ontoast={showToast} bind:dirty={addStorageDirty} stickyActions />
  {/if}
</Modal>

<ConfirmDialog
  show={confirmDiscardStorage}
  title="Discard changes?"
  message="This destination hasn't been saved."
  confirmLabel="Discard"
  cancelLabel="Keep editing"
  onconfirm={discardAddStorage}
  oncancel={() => { confirmDiscardStorage = false }}
/>

<ConfirmDialog
  show={confirmDiscard}
  title="Discard changes?"
  message="Your changes to this job haven't been saved."
  confirmLabel="Discard"
  cancelLabel="Keep editing"
  onconfirm={discardWizard}
  oncancel={() => { confirmDiscard = false }}
/>

<!-- Missing-item remediation dialog (#119) -->
<Modal
  show={!!remediating}
  title={remediating ? `Review missing items – ${remediating.name}` : 'Review missing items'}
  onclose={() => { remediating = null }}
>
  {#if remediating}
    {@const items = staleItems[remediating.id] || []}
    {#if items.length === 0}
      <p class="text-sm text-text-muted">No missing items.</p>
      <div class="flex justify-end mt-6">
        <button
          type="button"
          onclick={() => { remediating = null }}
          class="px-4 py-2 text-sm font-medium text-text-muted hover:text-text bg-surface-3 hover:bg-surface-4 rounded-lg transition-colors"
        >
          Close
        </button>
      </div>
    {:else}
      <p class="text-sm text-text-muted">
        These items no longer exist on this server. Removing one keeps its existing backups/restore points – it only stops future backups from trying to include it.
      </p>
      <ul class="mt-4 space-y-2">
        {#each items as item (item.id)}
          <li class="flex items-center justify-between gap-3 p-3 rounded-lg border border-border bg-surface-3">
            <div class="min-w-0">
              <p class="text-sm font-medium text-text truncate" title={itemDisplayLabel(item)}>{itemDisplayLabel(item)}</p>
              <p class="text-xs text-text-dim mt-0.5 capitalize">{item.item_type}</p>
            </div>
            <button
              type="button"
              onclick={() => removeStaleItem(remediating, item)}
              disabled={remediateBusy}
              class="shrink-0 px-3 py-1.5 text-xs font-medium text-danger border border-danger/40 hover:bg-danger/10 rounded-lg transition-colors disabled:opacity-40 disabled:cursor-not-allowed"
            >
              Remove
            </button>
          </li>
        {/each}
      </ul>
      <div class="flex justify-end gap-3 mt-6">
        <button
          type="button"
          onclick={() => { remediating = null }}
          class="px-4 py-2 text-sm font-medium text-text-muted hover:text-text bg-surface-3 hover:bg-surface-4 rounded-lg transition-colors"
        >
          Close
        </button>
        <button
          type="button"
          onclick={() => removeAllStale(remediating)}
          disabled={remediateBusy}
          class="px-4 py-2 text-sm font-medium text-on-status bg-danger hover:bg-danger/90 rounded-lg transition-colors disabled:opacity-40 disabled:cursor-not-allowed"
        >
          Remove all
        </button>
      </div>
    {/if}
  {/if}
</Modal>

<ConfirmDialog
  show={!!saveConflict}
  title="Job changed elsewhere"
  message="This job was saved again after you opened it, in another tab or by an API client. Save anyway to replace those changes with what this form shows, or go back and open the job again to see them."
  confirmLabel="Save anyway"
  cancelLabel="Go back"
  onconfirm={() => saveJob(saveConflict.andRun, true)}
  oncancel={() => { saveConflict = null }}
/>

<ConfirmDialog
  show={confirmBulkDelete}
  title={selectedJobs.size === 1 ? 'Delete 1 Job' : `Delete ${selectedJobs.size} Jobs`}
  message="They are removed from Vault. Backup files remain on storage and can be imported later."
  confirmLabel={selectedJobs.size === 1 ? 'Delete 1 Job' : `Delete ${selectedJobs.size} Jobs`}
  busy={bulkRunning}
  busyLabel="Deleting…"
  onconfirm={bulkDelete}
  oncancel={() => { confirmBulkDelete = false }}
>
  <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
  <ul class="mt-3 max-h-48 overflow-y-auto space-y-1 rounded-lg border border-border bg-surface-3 px-3 py-2 text-sm text-text" aria-label="Jobs to delete" tabindex="0">
    {#each bulkNames as job, i (i)}
      <li class="break-words">{job.name}{#if job.hidden}<span class="text-xs text-text-muted"> (hidden by the filter)</span>{/if}</li>
    {/each}
  </ul>
</ConfirmDialog>

<ConfirmDialog
  show={confirmDelete.show}
  title="Delete Job"
  confirmLabel={confirmDelete.deleteFiles ? 'Delete Job & Files' : 'Delete Job'}
  confirmDisabled={confirmDelete.deleteFiles && deleteWord !== 'DELETE'}
  onconfirm={doDeleteJob}
  oncancel={() => { confirmDelete = { show: false, id: 0, name: '', deleteFiles: false } }}
>
  {#snippet description()}Are you sure you want to delete <strong class="text-text">{confirmDelete.name}</strong>?{/snippet}

    <fieldset class="mt-4 space-y-2">
      <legend class="text-sm font-medium text-text mb-2">Backup files</legend>
      <label class="flex items-start gap-3 p-3 rounded-lg border cursor-pointer transition-colors {!confirmDelete.deleteFiles ? 'border-vault bg-vault/5' : 'border-border hover:border-vault/30'}">
        <input type="radio" name="deleteMode" checked={!confirmDelete.deleteFiles}
          onchange={() => confirmDelete.deleteFiles = false}
          class="mt-0.5 accent-vault" />
        <div>
          <p class="text-sm font-medium text-text">Keep backup files</p>
          <p class="text-xs text-text-dim mt-0.5">Only remove the job from Vault. Backup files remain on storage and can be imported later.</p>
        </div>
      </label>
      <label class="flex items-start gap-3 p-3 rounded-lg border cursor-pointer transition-colors {confirmDelete.deleteFiles ? 'border-danger bg-danger/5' : 'border-border hover:border-danger/30'}">
        <input type="radio" name="deleteMode" checked={confirmDelete.deleteFiles}
          disabled={!canDeleteJobFiles}
          onchange={() => confirmDelete.deleteFiles = true}
          class="mt-0.5 accent-[var(--color-danger)]" />
        <div>
          <p class="text-sm font-medium text-text">Delete backup files</p>
          <p class="text-xs text-text-dim mt-0.5">Remove the job <strong class="text-danger">and permanently delete all backup files</strong> from storage. This cannot be undone.</p>
          {#if serverManagedDeletes.length > 0}
            <p class="text-xs text-warning mt-0.5">Proxmox Backup Server manages the retention on {serverManagedDeletes.map((d) => d.name).join(', ')}. Vault removes only its records and leaves the backups there. Delete them in Proxmox Backup Server.</p>
          {:else if !canDeleteJobFiles}
            <p class="text-xs text-warning mt-0.5">A Destination of this Job does not support deleting its backup files from Vault.</p>
          {/if}
        </div>
      </label>
    </fieldset>
    {#if confirmDelete.deleteFiles}
      <TypedConfirmField bind:value={deleteWord} onenter={doDeleteJob} />
    {/if}
</ConfirmDialog>

<!-- A collapsed advanced section's <summary> row: chevron, title, value. -->
{#snippet numberProblem(id, fields)}
  {@const problems = fields.map((f) => numberProblems[f]).filter(Boolean)}
  {#if problems.length > 0}
    <p id="{uid}-number-{id}" class="mt-2 pl-6 text-xs text-danger" role="alert">{problems.join('. ')}</p>
  {/if}
{/snippet}

{#snippet noRetentionNote()}
  {#if noRetentionNames}
    <p class="mt-3 pl-6 text-xs text-text-muted">Vault does not delete backups on {noRetentionNames}, so this policy does not apply there. Proxmox Backup Server manages the retention: add a prune job there, or change <strong>Retention</strong> in the Destination.</p>
  {/if}
{/snippet}

{#snippet sectionSummary(key, title)}
  <summary aria-describedby="{uid}-value-{key}" class="flex items-center gap-2 min-h-6 cursor-pointer text-sm font-medium text-text-muted hover:text-text">
    <svg aria-hidden="true" class="w-4 h-4 transition-transform group-open:rotate-90" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronRight}/></svg>
    {title}
    {@render sectionValue(key)}
  </summary>
{/snippet}

<!-- The current value of a collapsed advanced section, on its summary row
     (#886). The <summary> names it with aria-describedby, so its accessible
     name stays the title. Values that differ from the defaults are stronger. -->
{#snippet sectionValue(key)}
  <span
    id="{uid}-value-{key}"
    aria-hidden="true"
    data-configured={configured[key] ? '' : undefined}
    class="ml-auto shrink-0 max-w-[50%] truncate text-xs px-2 py-0.5 rounded-full bg-surface-4 {configured[key] ? 'font-semibold text-text' : 'font-medium text-text-muted'}"
  >{summaries[key]}</span>
{/snippet}

<!-- A summary's "More info" trigger sits outside the <summary>, because a
     button inside one is a nested control (#608). It is laid over the summary
     row, after an invisible copy of the title, so it stays where it was. Only
     the button takes the pointer; everything else passes taps to the summary.
     Put it in a `relative` wrapper with the <details>. -->
{#snippet summaryTip(title, text)}
  <div class="summary-tip absolute top-0 left-0 flex items-center gap-2 min-h-6 text-sm font-medium pointer-events-none [&_button]:pointer-events-auto">
    <span class="w-4 h-4 shrink-0" aria-hidden="true"></span>
    <span class="invisible" aria-hidden="true">{title}</span>
    <Tooltip label={title} {text} />
  </div>
{/snippet}
