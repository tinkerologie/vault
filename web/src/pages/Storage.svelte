<script>
  import { onMount, tick } from 'svelte'
  import { SvelteMap, SvelteSet } from 'svelte/reactivity'
  import { api, isReplicaMode } from '../lib/api.js'
  import { onWsMessage } from '../lib/ws.svelte.js'
  import { formatBytes, formatDate, formatDateCompact, parseConfig, relTime } from '../lib/utils.js'
  import { capacityUsage } from '../lib/capacity.js'
  import Modal from '../components/Modal.svelte'
  import ConfirmDialog from '../components/ConfirmDialog.svelte'
  import { replaceDatabaseSummary } from '../lib/risky-actions.js'
  import Toast from '../components/Toast.svelte'
  import Spinner from '../components/Spinner.svelte'
  import StorageBrowser from '../components/StorageBrowser.svelte'
  import EmptyState from '../components/EmptyState.svelte'
  import CapacityTrend from '../components/CapacityTrend.svelte'
  import StorageForm from '../components/StorageForm.svelte'
  import PasswordInput from '../components/PasswordInput.svelte'
  import InlineNotice from '../components/InlineNotice.svelte'
  import TypedConfirmField from '../components/TypedConfirmField.svelte'
  import { dedupSummary } from '../lib/dedupSummary.js'
  import { createDialogHistory, guardUnload } from '../lib/unsaved.js'
  import { appliesRetention, supports } from '../lib/supports.js'
  import { ICONS, STORAGE_TYPE_COLORS, STORAGE_TYPE_ICONS } from '../lib/icons.js'
  import Switch from '../components/Switch.svelte'
  import RepairModal from '../components/migration/RepairModal.svelte'

  let loading = $state(true)
  let loadError = $state('')
  let destinations = $state([])
  let showModal = $state(false)
  let editing = $state(null)
  let browseDest = $state(null)
  let testingIds = $state(new SvelteSet())
  let testResults = $state(new SvelteMap())
  let toast = $state({ message: '', type: 'info', key: 0 })
  const emptyConfirmDelete = () => ({
    show: false,
    id: 0,
    name: '',
    deleteFiles: false,
    canDeleteFiles: true,
    primaryJobCount: 0,
    primaryJobs: [],
    secondaryJobCount: 0,
    secondaryJobs: [],
    restorePointCount: 0,
    lookupError: '',
  })
  let confirmDelete = $state(emptyConfirmDelete())
  // Deleting the backup files too needs the typed word (#689).
  let deleteWord = $state('')
  let depCounts = $state(new SvelteMap())

  // ---- Unsaved changes and Back (#687) ----
  let formDirty = $state(false)
  let confirmDiscard = $state(false)
  const formHistory = createDialogHistory()
  const replaceHistory = createDialogHistory()

  function requestCloseForm() {
    if (formDirty) {
      confirmDiscard = true
      return
    }
    showModal = false
  }

  // Close one at a time, so focus unwinds through both to the opener.
  async function discardForm() {
    confirmDiscard = false
    formDirty = false
    await tick()
    showModal = false
  }

  function onFormBack() {
    if (formDirty) {
      formHistory.keepOpen(onFormBack)
      confirmDiscard = true
      return
    }
    showModal = false
  }

  $effect(() => {
    if (showModal) formHistory.open(onFormBack)
    else formHistory.close()
  })

  // Back while the database is being replaced must not drop the dialog
  // mid-request: keep it, and say why.
  function onReplaceBack() {
    if (restoringDB) {
      replaceHistory.keepOpen(onReplaceBack)
      showToast('The database is being replaced. Wait for it to finish before leaving.', 'warning')
      return
    }
    confirmReplaceDB = null
  }

  $effect(() => {
    if (confirmReplaceDB) replaceHistory.open(onReplaceBack)
    else replaceHistory.close()
  })

  // Import state
  let showImport = $state(false)
  let showRepair = $state(false)
  let importStorageId = $state(0)
  let importStorageName = $state('')
  let importBasePath = $state('')
  let importPassphrase = $state('')
  let scanning = $state(false)
  let scannedBackups = $state([])
  // Backups the scan found but cannot offer, each with its reason (#1015).
  let skippedBackups = $state([])
  // Why a scan of a Proxmox Backup Server shows nothing new, or not all (#1129).
  let scanNotice = $state('')
  let scanNext = $state('') // where the scan can go on, for Proxmox Backup Server
  // The Destination as it was when the dialog opened. PBS has no folders to choose,
  // and its keyfile unlocks a backup, not the Backup Passphrase.
  let importDest = $state(null)
  let importFromPBS = $derived(importDest?.type === 'pbs')
  let appdataNotice = $state({ required: false, setsFound: 0, migrationUrl: '/migration' })
  let selectedBackups = $state(new SvelteSet())
  let vaultDBInfo = $state(null)
  let restoreDBPassphrase = $state('')
  // What the open "replace database" dialog is about: fixed when it opens.
  let confirmReplaceDB = $state(null)
  let restoringDB = $state(false)
  let replaceDBSummary = $derived(confirmReplaceDB ? replaceDatabaseSummary(confirmReplaceDB) : { source: [], consequences: [] })
  let importing = $state(false)
  // The last import's result while something was left out (#1014).
  let importResult = $state(null)
  // Set once an import finds a locked backup the scan did not flag.
  let importFoundLocked = $state(false)

  let needsPassphrase = $derived(!importFromPBS && (importFoundLocked || scannedBackups.some(b => b.encrypted)))

  // Per-destination dedup stats, polled every 30s for dedup-enabled
  // destinations. Keyed by destination ID. cleanupBusy / verifyBusy track
  // per-card button busy states so we can disable them while a request is
  // in flight.
  let dedupStats = $state(new SvelteMap())
  let cleanupBusy = $state(new SvelteSet())

  // Per-destination busy flags for the resilience-hardening controls.
  // breakerBusy = the "Reset breaker" button is in flight for this id.
  // dbBackupBusy = the "Include in DB backup" toggle is in flight.
  let breakerBusy = $state(new SvelteSet())
  let dbBackupBusy = $state(new SvelteSet())

  // Tracks the destination id currently being capacity-probed. null when idle.
  let refreshingCapacityId = $state(null)

  // Per-destination capacity-trajectory samples (last 90 days), keyed by id.
  // Fed to the CapacityTrend sparkline + runway estimate.
  let trajectories = $state(new SvelteMap())

  async function refreshTrajectories() {
    // Only destinations that have ever been probed have samples worth charting.
    const targets = destinations.filter(d => d.capacity != null)
    if (targets.length === 0) return
    const next = new SvelteMap(trajectories)
    await Promise.all(targets.map(async (d) => {
      try {
        const res = await api.getCapacityTrajectory(d.id)
        next.set(d.id, res?.samples || [])
      } catch { /* leave any prior samples in place */ }
    }))
    trajectories = next
  }

  async function refreshOneTrajectory(id) {
    try {
      const res = await api.getCapacityTrajectory(id)
      const next = new SvelteMap(trajectories)
      next.set(id, res?.samples || [])
      trajectories = next
    } catch { /* ignore */ }
  }

  function showToast(message, type = 'info') {
    toast = { message, type, key: toast.key + 1 }
  }

  onMount(() => {
    loadData()
    const unsub = onWsMessage((msg) => {
      if (
        msg.type === 'job_run_completed' ||
        msg.type === 'import_completed' ||
        msg.type === 'storage_health' ||
        (msg.type === 'config_changed' && (!msg.entity || msg.entity === 'storage'))
      ) {
        loadData()
      }
      // Refresh the affected card immediately after a GC run instead of
      // waiting for the 30s poll cycle.
      if (msg.type === 'dedup_gc_complete' && msg.destination) {
        refreshOneDedupStats(msg.destination)
      }
      // NEW – capacity probe completed on the server side; patch the
      // affected card in place instead of re-fetching the whole list.
      if (msg.type === 'storage_capacity_updated' && msg.storage_id != null) {
        const dest = destinations.find((d) => d.id === msg.storage_id)
        if (dest) dest.capacity = msg.capacity
        refreshOneTrajectory(msg.storage_id)
      }
    })
    // Refresh dedup stats every 30s for dedup-enabled destinations.
    const pollHandle = setInterval(refreshDedupStats, 30000)
    const stopUnloadGuard = guardUnload(() => (showModal && formDirty) || restoringDB)
    return () => {
      unsub()
      clearInterval(pollHandle)
      stopUnloadGuard()
      formHistory.destroy()
      replaceHistory.destroy()
    }
  })

  async function refreshDedupStats() {
    const targets = destinations.filter(d => d.dedup_enabled)
    if (targets.length === 0) return
    const next = new SvelteMap(dedupStats)
    await Promise.all(targets.map(async (d) => {
      try {
        next.set(d.id, await api.dedupStats(d.id))
      } catch (_e) {
        // 404 is expected briefly before the first backup creates the repo.
        // Keep any previous stats; don't clear on transient failure.
      }
    }))
    dedupStats = next
  }

  async function refreshOneDedupStats(id) {
    try {
      const s = await api.dedupStats(id)
      const next = new SvelteMap(dedupStats)
      next.set(id, s)
      dedupStats = next
    } catch { /* ignore */ }
  }

  async function runCleanup(id) {
    if (cleanupBusy.has(id)) return
    cleanupBusy.add(id)
    cleanupBusy = new SvelteSet(cleanupBusy)
    try {
      await api.runDedupGC(id)
      showToast('Cleanup started – refreshing stats…', 'info')
      // Best-effort refresh in 2s; the WS dedup_gc_complete event will
      // catch up the card if the GC takes longer.
      setTimeout(async () => {
        await refreshOneDedupStats(id)
        cleanupBusy.delete(id)
        cleanupBusy = new SvelteSet(cleanupBusy)
      }, 2000)
    } catch (e) {
      cleanupBusy.delete(id)
      cleanupBusy = new SvelteSet(cleanupBusy)
      showToast(`Cleanup failed: ${e.message}`, 'error')
    }
  }

  async function refreshCapacity(id) {
    refreshingCapacityId = id
    try {
      const { capacity } = await api.refreshCapacity(id)
      const dest = destinations.find((d) => d.id === id)
      if (dest) dest.capacity = capacity
      refreshOneTrajectory(id)
      showToast('Capacity refreshed', 'success')
    } catch (e) {
      showToast(`Capacity refresh failed: ${e.message}`, 'error')
    } finally {
      refreshingCapacityId = null
    }
  }

  // An on-demand destination (#961) has no background check, so its badge
  // says when it is checked and what the last check found.
  function onDemandHealthTitle(dest) {
    const base = 'No background health check: checked when a backup starts or you select Test.'
    if (!dest.last_health_check_at) return base
    const result = dest.last_health_check_status === 'failed' ? `failed (${dest.last_health_check_error || 'health check failed'})` : dest.last_health_check_status || 'unknown'
    return `${base} Last check ${formatDate(dest.last_health_check_at)}: ${result}.`
  }

  async function resetBreaker(id) {
    if (breakerBusy.has(id)) return
    const next = new SvelteSet(breakerBusy)
    next.add(id)
    breakerBusy = next
    try {
      await api.closeBreaker(id)
    } catch (e) {
      showToast(`Reset failed: ${e.message}`, 'error')
      const after = new SvelteSet(breakerBusy)
      after.delete(id)
      breakerBusy = after
      return
    }
    try {
      try {
        const hc = await api.healthCheckStorage(id)
        if (hc?.status === 'ok') {
          testResults.set(id, { success: true, error: '' })
          showToast('Breaker reset – destination re-enabled', 'success')
        } else {
          const err = hc?.error || 'unknown error'
          testResults.set(id, { success: false, error: err })
          showToast(`Breaker reset, but health check failed: ${err}`, 'error')
        }
      } catch (hcErr) {
        testResults.set(id, { success: false, error: hcErr.message })
        showToast(`Breaker reset, but health check failed: ${hcErr.message}`, 'error')
      }
      await loadData()
    } finally {
      const after = new SvelteSet(breakerBusy)
      after.delete(id)
      breakerBusy = after
    }
  }

  async function toggleDBBackup(dest) {
    if (dbBackupBusy.has(dest.id)) return
    const next = new SvelteSet(dbBackupBusy)
    next.add(dest.id)
    dbBackupBusy = next
    const newVal = !dest.backup_database_enabled
    try {
      // Re-send the existing destination payload with only the toggle
      // flipped. The backend ignores changes to immutable fields like
      // dedup_enabled, so this is safe.
      await api.updateStorage(dest.id, {
        name: dest.name,
        type: dest.type,
        config: dest.config,
        dedup_enabled: !!dest.dedup_enabled,
        backup_database_enabled: newVal,
      })
      showToast(`DB backup ${newVal ? 'enabled' : 'disabled'} for "${dest.name}"`, 'success')
      await loadData()
    } catch (e) {
      showToast(`Update failed: ${e.message}`, 'error')
    } finally {
      const after = new SvelteSet(dbBackupBusy)
      after.delete(dest.id)
      dbBackupBusy = after
    }
  }

  let loadGeneration = 0

  async function loadData() {
    const gen = ++loadGeneration
    // The list stays while it reloads, so the page keeps its scroll position (#1051).
    loading = destinations.length === 0
    try {
      const list = (await api.listStorage()) || []
      if (gen !== loadGeneration) return
      destinations = list
      loadError = ''
      // Load dependent job counts for each storage
      const counts = new SvelteMap()
      await Promise.all(list.map(async (d) => {
        try {
          const result = await api.getDependentJobs(d.id)
          const primary = result?.primary_job_count ?? result?.job_count ?? 0
          const secondary = result?.secondary_job_count ?? 0
          counts.set(d.id, { primary, secondary })
        } catch { /* ignore */ counts.set(d.id, { primary: 0, secondary: 0 }) }
      }))
      if (gen !== loadGeneration) return
      depCounts = counts
      refreshDedupStats()
      refreshTrajectories()
    } catch (e) {
      if (gen !== loadGeneration) return
      // Surface the failure as an error state (not a silent empty list that
      // looks like "no storage configured") when we have nothing to show.
      const msg = e.message || 'Failed to load storage destinations'
      loadError = msg
      showToast(msg, 'error')
    } finally {
      if (gen === loadGeneration) {
        loading = false
      }
    }
  }

  function openCreate() {
    editing = null
    formDirty = false
    showModal = true
  }

  function openEdit(dest) {
    editing = dest
    formDirty = false
    showModal = true
  }

  // StorageForm handles create/update itself; on success we show the same
  // toast copy as before, close the modal and reload the list.
  async function onFormSaved(_saved, { missingFolder = '' } = {}) {
    if (missingFolder) {
      showToast(`Storage saved, but the folder ${missingFolder} does not exist on this server. Create it, or correct the path, before the next backup.`, 'warning')
    } else {
      showToast(editing ? 'Storage updated successfully' : 'Storage created successfully', 'success')
    }
    formDirty = false
    showModal = false
    await loadData()
  }

  async function deleteStorage(id, name) {
    // Check for dependent jobs (Primary vs Secondary-only, #803) before showing the dialog.
    let primaryJobCount = 0
    let primaryJobs = []
    let secondaryJobCount = 0
    let secondaryJobs = []
    let restorePointCount = 0
    let lookupError = ''
    try {
      const result = await api.getDependentJobs(id)
      primaryJobs = Array.isArray(result?.primary_jobs)
        ? result.primary_jobs
        : (Array.isArray(result?.jobs) ? result.jobs : [])
      primaryJobCount = result?.primary_job_count ?? result?.job_count ?? primaryJobs.length
      secondaryJobs = Array.isArray(result?.secondary_jobs) ? result.secondary_jobs : []
      secondaryJobCount = result?.secondary_job_count ?? secondaryJobs.length
      restorePointCount = result?.restore_point_count ?? 0
    } catch (e) {
      lookupError = e?.message || 'unknown error'
    }
    deleteWord = ''
    confirmDelete = {
      show: true,
      id,
      name,
      deleteFiles: false,
      canDeleteFiles: supports(destinations.find(d => d.id === id), 'delete_all_files'),
      primaryJobCount,
      primaryJobs,
      secondaryJobCount,
      secondaryJobs,
      restorePointCount,
      lookupError,
    }
  }

  async function doDeleteStorage() {
    const { id, deleteFiles, primaryJobCount, restorePointCount } = confirmDelete
    if (deleteFiles && deleteWord !== 'DELETE') return
    confirmDelete = emptyConfirmDelete()
    try {
      const res = await api.deleteStorage(id, { deleteFiles, force: primaryJobCount > 0 || restorePointCount > 0 })
      if (res?.cleanup_error) {
        // The record is gone but some backup files could not be removed
        // (or were refused as not Vault-managed, #514).
        showToast(`Storage deleted, but some backup files were not removed: ${res.cleanup_error}`, 'warning')
      } else if (res?.detached_notice && res?.disabled_notice) {
        showToast(`Storage deleted. ${res.disabled_notice}; ${res.detached_notice}.`, 'success')
      } else if (res?.detached_notice) {
        showToast(`Storage deleted — ${res.detached_notice}`, 'success')
      } else {
        showToast(deleteFiles ? 'Storage and Vault backup files deleted' : 'Storage deleted (backup files kept)', 'success')
      }
      await loadData()
    } catch (e) {
      showToast(e.message, 'error')
    }
  }

  async function openImport(id, name) {
    importStorageId = id
    importStorageName = name
    importDest = destinations.find(d => d.id === id) ?? null
    importBasePath = ''
    importPassphrase = ''
    scannedBackups = []
    skippedBackups = []
    scanNotice = ''
    scanNext = ''
    importResult = null
    importFoundLocked = false
    appdataNotice = { required: false, setsFound: 0, migrationUrl: '/migration' }
    selectedBackups = new SvelteSet()
    vaultDBInfo = null
    restoreDBPassphrase = ''
    showImport = true
    await scanStorage()
  }

  // Only the last scan started may fill the dialog: it can have been closed and
  // opened for another destination meanwhile (#1050).
  let scanSeq = 0

  // after adds the older backups to the list instead of starting again.
  async function scanStorage({ after = '' } = {}) {
    const seq = ++scanSeq
    scanning = true
    importResult = null
    importFoundLocked = false
    try {
      const results = after
        ? await api.scanStorage(importStorageId, '', '', after)
        : await api.scanStorage(importStorageId, importBasePath, importPassphrase)
      if (seq !== scanSeq) return
      const found = results?.backups || []
      const from = after ? scannedBackups.length : 0
      scannedBackups = after ? [...scannedBackups, ...found] : found
      skippedBackups = after ? [...skippedBackups, ...(results?.skipped || [])] : results?.skipped || []
      scanNotice = results?.notice || ''
      scanNext = results?.next || ''
      vaultDBInfo = results?.vault_db || null
      appdataNotice = {
        required: Boolean(results?.appdata_migration_required),
        setsFound: results?.appdata_sets_found || 0,
        migrationUrl: results?.migration_url || '/migration',
      }
      // A backup that anybody could have made is imported only by choice.
      const offered = found.flatMap((b, i) => (b.unsigned ? [] : [from + i]))
      selectedBackups = new SvelteSet(after ? [...selectedBackups, ...offered] : offered)
    } catch (e) {
      if (seq === scanSeq) showToast(`Scan failed: ${e.message}`, 'error')
    } finally {
      if (seq === scanSeq) scanning = false
    }
  }

  function toggleBackup(idx) {
    if (selectedBackups.has(idx)) selectedBackups.delete(idx)
    else selectedBackups.add(idx)
  }

  function toggleAllBackups() {
    if (selectedBackups.size === scannedBackups.length) {
      selectedBackups.clear()
    } else {
      selectedBackups.clear()
      for (let i = 0; i < scannedBackups.length; i++) {
        selectedBackups.add(i)
      }
    }
  }

  function importItems(backup) {
    const names = (backup.items || []).slice(0, 5).map(i => i.name)
    const more = (backup.items_total || names.length) - names.length
    const missing = backup.items_missing || 0
    return names.join(', ') + (more > 0 ? ` and ${more} more` : '') +
      (missing > 0 ? `. ${missing} item${missing !== 1 ? 's are' : ' is'} not in the snapshot` : '')
  }

  // What a snapshot says about its server is proved only by the keyfile. The ID is
  // there because anybody can choose a name.
  function importServer(backup) {
    if (backup.this_server) return backup.signed ? 'From this server' : 'Says it is from this server'
    return `From "${backup.server_name}" (${backup.server_id})`
  }

  function importSummary({ imported, total, already_imported: already = 0 }) {
    const had = already > 0 ? `${already} already imported` : ''
    if (imported === 0 && had) return `Nothing new to import: ${had}`
    return `Imported ${imported} of ${total} backup${total !== 1 ? 's' : ''}${had ? `, ${had}` : ''}`
  }

  async function doImport() {
    importing = true
    // Removing the old result first makes a repeated one announce again.
    importResult = null
    const seq = scanSeq
    try {
      const chosen = scannedBackups.filter((_b, i) => selectedBackups.has(i))
      // Of a PBS backup, Vault uses only the name and reads the rest again.
      const backups = importFromPBS ? chosen.map(b => ({ storage_path: b.storage_path, job_name: b.job_name })) : chosen
      const result = await api.importBackups(importStorageId, backups, importPassphrase)
      const notImported = result.not_imported ?? []
      if (seq !== scanSeq) {
        showToast(importSummary(result), notImported.length === 0 ? 'success' : 'warning')
        return
      }
      if (notImported.length === 0) {
        showToast(importSummary(result), 'success')
        showImport = false
        return
      }
      importResult = { ...result, not_imported: notImported }
      if (notImported.some(b => b.reason === 'locked')) importFoundLocked = true
      // Leave only the missing backups selected, ready for another try.
      const missing = new Set(notImported.map(b => b.storage_path))
      selectedBackups = new SvelteSet(scannedBackups.flatMap((b, i) => (missing.has(b.storage_path) ? [i] : [])))
    } catch (e) {
      showToast(`Import failed: ${e.message}`, 'error')
    } finally {
      importing = false
    }
  }

  function doRestoreDB(info) {
    confirmReplaceDB = {
      storageId: importStorageId,
      storageName: importStorageName,
      path: info.path,
      passphrase: info.encrypted ? restoreDBPassphrase : '',
      modified: info.modified_at ? formatDate(info.modified_at) : '',
    }
  }

  async function confirmRestoreDB() {
    if (restoringDB) return
    restoringDB = true
    try {
      const result = await api.restoreDB(confirmReplaceDB.storageId, confirmReplaceDB.path, confirmReplaceDB.passphrase)
      showToast(result.message || 'Database restored. Please restart Vault.', 'success')
      if (result.locked_credentials > 0) {
        showToast(`${result.locked_credentials} restored destination(s) or source(s) need the original vault.key or their credentials entered again.`, 'warning')
      }
      // Close one at a time, so focus unwinds through both to the Import button.
      confirmReplaceDB = null
      await tick()
      showImport = false
    } catch (e) {
      showToast(`Restore failed: ${e.message}`, 'error')
      confirmReplaceDB = null
    } finally {
      restoringDB = false
    }
  }

  async function testConnection(id) {
    if (testingIds.has(id)) return
    const next = new SvelteSet(testingIds)
    next.add(id)
    testingIds = next
    const replica = isReplicaMode()
    try {
      if (replica) {
        const result = await api.testStorage(id)
        testResults.set(id, result)
        if (result.success) {
          showToast('Connection successful!', 'success')
        } else {
          showToast(`Connection failed: ${result.error}`, 'error')
        }
      } else {
        const result = await api.healthCheckStorage(id)
        const ok = result?.status === 'ok'
        const error = result?.error || ''
        testResults.set(id, { success: ok, error })
        if (ok) {
          showToast('Connection successful!', 'success')
        } else {
          showToast(`Connection failed: ${error || 'health check failed'}`, 'error')
        }
      }
    } catch (e) {
      showToast(e.message, 'error')
      testResults.set(id, { success: false, error: e.message })
    } finally {
      try {
        if (!replica) {
          await loadData()
        }
      } finally {
        const after = new SvelteSet(testingIds)
        after.delete(id)
        testingIds = after
      }
    }
  }

  const storageIcons = STORAGE_TYPE_ICONS
  const storageColors = STORAGE_TYPE_COLORS
</script>

<Toast message={toast.message} type={toast.type} key={toast.key} />

<div>
  <div class="flex flex-wrap items-center justify-between gap-3 mb-6">
    <div>
      <h1 class="text-2xl font-bold text-text">Storage Destinations</h1>
      <p class="text-sm text-text-muted mt-1">Configure where your backups are stored</p>
    </div>
    {#if !isReplicaMode()}
      <div class="flex flex-wrap items-center gap-2 min-w-0 max-w-full">
        <button type="button" onclick={() => showRepair = true} class="btn btn-secondary flex items-center gap-2 whitespace-nowrap">
          Repair Previous Imports
        </button>
        <a href="#/migration" class="btn btn-secondary flex items-center gap-2 whitespace-nowrap">
          <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.refresh}/></svg>
          Migrate from AppData Backup
        </a>
        {#if destinations.length > 0}
          <button onclick={openCreate} class="btn btn-primary flex items-center gap-2 whitespace-nowrap">
            <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.plus}/></svg>
            Add Storage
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

  {#if loading}
    <Spinner text="Loading storage..." />
  {:else if loadError && destinations.length === 0}
    <div class="bg-danger/10 border border-danger/30 text-danger rounded-xl p-4 flex items-center gap-3">
      <svg aria-hidden="true" class="w-5 h-5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.error}/></svg>
      <span class="text-sm">{loadError}</span>
    </div>
  {:else if destinations.length === 0}
    <EmptyState title="No storage destinations" subtitle="Required before creating jobs" description="Add a storage destination to start backing up your data." actionLabel={isReplicaMode() ? null : "Add Storage"} onaction={isReplicaMode() ? null : () => openCreate()}>
      {#snippet iconSlot()}
        <svg aria-hidden="true" class="w-12 h-12 text-text-dim" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={storageIcons.local}/></svg>
      {/snippet}
    </EmptyState>
  {:else}
    <!--
      Auto-fit columns with a minimum width so each card is wide enough
      to fit its footer row on a single line (timestamp + 2 status pills
      + Test button, ~340px content + 40px card padding ≈ 380px). Grids
      drop from N columns to N-1 when the viewport can't fit N×380px;
      cards then stretch via 1fr to fill whatever room is available.
      items-start sizes each card to its own content instead of the
      tallest card in its row, so short cards carry no blank band (#940).
    -->
    <div class="grid grid-cols-[repeat(auto-fit,minmax(min(380px,100%),1fr))] items-start gap-4">
      {#each destinations as dest (dest.id)}
        {@const cfg = parseConfig(dest.config)}
        {@const tr = testResults.get(dest.id)}
        {@const depUsage = depCounts.get(dest.id) || { primary: 0, secondary: 0 }}
        {@const jobCount = depUsage.primary + depUsage.secondary}
        <div class="bg-surface-2 border border-border rounded-xl p-5 hover:border-vault/30 hover:shadow-sm transition-all flex flex-col" data-storage-card>
          <!--
            Fixed header (#940): the identity row truncates the user-chosen
            name, and the actions sit on their own unwrapped row below it, so
            the actions keep the same offset whatever the name's length.
          -->
          <div class="flex flex-col gap-2 mb-3">
            <div class="flex items-center gap-3 min-w-0">
              <div class="w-10 h-10 rounded-lg bg-surface-3 flex items-center justify-center shrink-0">
                <svg aria-hidden="true" class="w-5 h-5 {storageColors[dest.type] || 'text-text-muted'}" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                  <path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={storageIcons[dest.type] || storageIcons.local}/>
                </svg>
              </div>
              <div class="min-w-0 flex-1">
                <h2 class="text-sm font-semibold text-text truncate" title={dest.name}>{dest.name}</h2>
                <div class="flex flex-wrap items-center gap-1.5 mt-0.5">
                  <span class="text-xs text-text-dim uppercase">{dest.type}</span>
                  {#if typeof dest.offsite === 'boolean'}
                    {@const manual = dest.counts_as_offsite != null}
                    {@const baseLabel = dest.offsite ? 'Offsite' : 'On site'}
                    {@const fullLabel = manual ? `${baseLabel} (set manually)` : baseLabel}
                    <span
                      role="note"
                      aria-label="Offsite classification for {dest.name}: {fullLabel}"
                      data-offsite={dest.offsite ? 'offsite' : 'onsite'}
                      data-offsite-manual={manual ? 'true' : 'false'}
                      title={manual ? 'Offsite classification overridden manually in destination settings' : 'Default offsite classification for this storage type'}
                      class="inline-flex items-center px-2 py-0.5 rounded-full text-xs font-medium whitespace-nowrap {dest.offsite ? 'bg-vault/15 text-vault-text' : 'bg-surface-3 text-text-muted'}"
                    >
                      {fullLabel}
                    </span>
                  {/if}
                </div>
              </div>
            </div>
            <div class="flex items-center gap-1 -ml-2" data-storage-card-actions>
              <!-- Browse is read-only, so it stays available in replica mode. -->
              {#if supports(dest, 'file_storage')}
              <button onclick={() => browseDest = dest} class="flex items-center gap-1 px-2 py-1.5 max-lg:min-h-11 text-xs font-medium text-text-muted hover:text-vault-text hover:bg-vault/10 rounded-lg transition-colors" title="Browse files" aria-label="Browse destination files: {dest.name}">
                <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.folder}/></svg>
                Browse
              </button>
              {/if}
              {#if !isReplicaMode()}
              {#if supports(dest, 'import')}
              <button onclick={() => openImport(dest.id, dest.name)} class="flex items-center gap-1 px-2 py-1.5 max-lg:min-h-11 text-xs font-medium text-text-muted hover:text-vault-text hover:bg-vault/10 rounded-lg transition-colors" title="Import Backups" aria-label="Import backups: {dest.name}">
                <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M4 16v1a3 3 0 003 3h10a3 3 0 003-3v-1m-4-8l-4-4m0 0L8 8m4-4v12"/></svg>
                Import
              </button>
              {/if}
              <button onclick={() => openEdit(dest)} class="inline-flex items-center justify-center p-1.5 max-lg:min-h-11 max-lg:min-w-11 text-text-muted hover:text-text hover:bg-surface-3 rounded-lg transition-colors" title="Edit" aria-label="Edit storage: {dest.name}">
                <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.edit}/></svg>
              </button>
              <span class="w-px h-5 bg-border mx-1" aria-hidden="true"></span>
              <button onclick={() => deleteStorage(dest.id, dest.name)} class="inline-flex items-center justify-center p-1.5 max-lg:min-h-11 max-lg:min-w-11 text-text-muted hover:text-danger hover:bg-danger/10 rounded-lg transition-colors" title="Delete" aria-label="Delete storage: {dest.name}">
                <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.trash}/></svg>
              </button>
              {/if}
            </div>
          </div>

          <!-- Config summary -->
          <div class="text-xs text-text-dim space-y-1 mb-4">
            {#if dest.type === 'local'}
              <p>Path: {cfg.path || '–'}</p>
            {:else if dest.type === 'sftp'}
              <p>Host: {cfg.host || '–'}:{cfg.port || 22}</p>
              <p>Path: {cfg.base_path || cfg.path || '/'}</p>
            {:else if dest.type === 'smb'}
              <p>Share: \\{cfg.host || '–'}\{cfg.share || '–'}</p>
              {#if cfg.base_path || cfg.path}<p>Path: {cfg.base_path || cfg.path}</p>{/if}
            {:else if dest.type === 'nfs'}
              <p class="text-xs text-text-muted truncate">{cfg.host}:{cfg.export}</p>
            {:else if dest.type === 'webdav'}
              <p class="text-xs text-text-muted truncate">{cfg.url || '–'}</p>
              {#if cfg.base_path}<p>Path: {cfg.base_path}</p>{/if}
            {:else if dest.type === 's3'}
              <p>Bucket: {cfg.bucket || '–'}</p>
              <p>Region: {cfg.region || '–'}</p>
              {#if cfg.endpoint}<p class="truncate">Endpoint: {cfg.endpoint}</p>{/if}
            {:else if dest.type === 'gdrive'}
              <p class="truncate">Folder: My Drive/{cfg.base_path || 'Vault'}</p>
            {:else if dest.type === 'pbs'}
              <p class="truncate">Server: {cfg.host || '–'}:{cfg.port || 8007}</p>
              <p class="truncate">Datastore: {cfg.datastore || '–'}</p>
              {#if cfg.namespace}<p class="truncate">Namespace: {cfg.namespace}</p>{/if}
              <p class="truncate" title={cfg.encryption_key_fingerprint || undefined}>Encryption: {cfg.encryption_key ? `PBS keyfile ${(cfg.encryption_key_fingerprint || '').slice(0, 23)}` : 'none'}</p>
            {/if}
          </div>

          <!-- Capacity block (Task 10 – storage-capacity feature).
               Sits between the destination's identity (config summary) and
               its operational toggles (DB backup, dedup stats). Reads the
               "capacity" sub-object on every destination – null when never
               probed; { total_bytes: 0, ... } when the provider has no
               protocol-level quota (S3, generic WebDAV).
               All byte values go through formatBytes() per the spec – users
               see KB/MB/GB/TB, never raw int64. -->
          <div class="border-t border-border pt-3 mb-3 text-xs" data-capacity>
            {#if dest.capacity == null}
              <div class="flex items-center justify-between text-text-dim italic">
                <span>Capacity not yet probed.</span>
                <button
                  type="button"
                  onclick={() => refreshCapacity(dest.id)}
                  disabled={refreshingCapacityId === dest.id}
                  class="hit-target hit-target-touch text-vault-text hover:underline disabled:opacity-50 not-italic"
                  aria-label="{refreshingCapacityId === dest.id ? 'Checking…' : 'Check now'}: {dest.name}"
                >
                  {refreshingCapacityId === dest.id ? 'Checking…' : 'Check now'}
                </button>
              </div>
            {:else}
              {@const usage = capacityUsage(dest.capacity)}
              {@const pct = usage.percent}
              <div class="space-y-1.5">
                <div class="flex justify-between">
                  <span class="text-text-muted">
                    {usage.hasQuota ? 'Used' : dest.type === 'pbs' ? 'Space' : 'Used (no quota)'}
                  </span>
                  <span class="font-medium text-text">
                    {#if usage.usedBytes == null}
                      <span class="font-normal italic text-text-muted">{dest.type === 'pbs' ? 'Unavailable' : 'Used space unavailable'}</span>
                    {:else}
                      {usage.hasQuota
                        ? `${formatBytes(usage.usedBytes)} / ${formatBytes(usage.totalBytes)}`
                        : formatBytes(usage.usedBytes)}
                    {/if}
                  </span>
                </div>
                {#if usage.hasQuota && pct != null}
                  <div
                    class="h-2 rounded-full overflow-hidden vault-meter {pct >= 90 ? 'bg-hue-rose-bg/20' : pct >= 70 ? 'bg-hue-amber-bg/20' : 'bg-hue-emerald-bg/20'}"
                    data-meter-state={pct >= 90 ? 'danger' : pct >= 70 ? 'warning' : 'ok'}
                  >
                    <div
                      class="h-full rounded-full transition-[width] duration-500 ease-[cubic-bezier(0.22,1,0.36,1)] motion-reduce:transition-none vault-meter-fill"
                      class:bg-hue-emerald-bg={pct < 70}
                      class:bg-hue-amber-bg={pct >= 70 && pct < 90}
                      class:bg-hue-rose-bg={pct >= 90}
                      style="width: {pct.toFixed(1)}%"
                    ></div>
                  </div>
                  <div class="flex justify-between text-text-muted tabular-nums">
                    <span
                      class:text-hue-amber={pct >= 70 && pct < 90}
                      class:text-hue-rose={pct >= 90}
                      class:font-medium={pct >= 70}
                    >{pct.toFixed(1)}% used</span>
                    <span
                      class:text-hue-emerald={pct < 70}
                      class:text-hue-amber={pct >= 70 && pct < 90}
                      class:text-hue-rose={pct >= 90}
                      class="font-medium"
                    >{formatBytes(usage.freeBytes)} free</span>
                  </div>
                {:else if usage.hasQuota}
                  <div class="text-text-muted italic">Capacity {formatBytes(usage.totalBytes)}</div>
                {:else}
                  <div class="text-text-muted italic">
                    {dest.type === 's3' ? 'Bucket has no protocol-level quota'
                      : dest.type === 'pbs' && !dest.capacity.error ? 'The server hides it from a login that is limited to a namespace'
                      : 'Quota not reported by server'}
                  </div>
                {/if}
                <div class="flex items-center justify-between text-text-dim">
                  <span>Updated {relTime(dest.capacity.probed_at)}</span>
                  <button
                    type="button"
                    onclick={() => refreshCapacity(dest.id)}
                    disabled={refreshingCapacityId === dest.id}
                    class="hit-target hit-target-touch text-vault-text hover:underline disabled:opacity-50"
                    aria-label="{refreshingCapacityId === dest.id ? 'Refreshing…' : 'Refresh'}: {dest.name}"
                  >
                    {refreshingCapacityId === dest.id ? 'Refreshing…' : 'Refresh'}
                  </button>
                </div>
                {#if dest.capacity.error}
                  <p class="text-danger text-xs break-words">
                    Last probe failed: {dest.capacity.error}
                  </p>
                {/if}
                {#if (trajectories.get(dest.id) || []).length >= 2}
                  <div class="pt-1.5">
                    <CapacityTrend samples={trajectories.get(dest.id)} />
                  </div>
                {/if}
              </div>
            {/if}
          </div>

          <!-- DB backup fan-out toggle (Task 11 – resilience hardening).
               Lets the user opt-in this destination to receive the daily
               encrypted DB snapshot. Hidden during dbBackupBusy flicker
               to keep the row from flashing. -->
          {#if !isReplicaMode() && supports(dest, 'database_backup')}
          <div class="flex items-center justify-between gap-3 py-2 border-t border-border">
            <div class="min-w-0">
              <p class="text-xs font-medium text-text">Include in DB backup</p>
              <p class="text-2xs text-text-dim mt-0.5">Receive the daily encrypted Vault database snapshot.</p>
            </div>
            <Switch
              checked={!!dest.backup_database_enabled}
              onchange={() => toggleDBBackup(dest)}
              disabled={dbBackupBusy.has(dest.id)}
              label="Toggle database backup fan-out"
            />
          </div>
          {/if}

          {#if dest.dedup_enabled}
            {@const s = dedupStats.get(dest.id)}
            <div class="border-t border-border pt-3 mb-3 text-xs space-y-1">
              {#if s}
                {@const sum = dedupSummary(s)}
                {#if sum.kind === 'savings'}
                  <div class="flex justify-between">
                    <span class="text-text-muted">Dedup</span>
                    <span class="font-medium text-text tabular-nums">{sum.ratio.toFixed(1)}× ({formatBytes(sum.logical)} → {formatBytes(sum.physical)})</span>
                  </div>
                  <!-- Savings bar: filled portion = bytes actually stored, the
                       remainder visualises what dedup avoided writing. -->
                  <div class="h-2 bg-hue-emerald-bg/20 rounded-full overflow-hidden" title="{sum.storedPct.toFixed(1)}% of logical data is physically stored">
                    <div class="h-full bg-text-muted rounded-full transition-all" style="width: {sum.storedPct.toFixed(1)}%"></div>
                  </div>
                  <div class="flex justify-between text-text-dim tabular-nums">
                    <span>Stored {sum.storedPct.toFixed(0)}%</span>
                    <span class="text-hue-emerald">Saved {formatBytes(sum.saved)}</span>
                  </div>
                {:else if sum.kind === 'overhead'}
                  <!-- More stored than the data it holds: overhead, in neutral
                       colour and plain words, never a ratio below 1× (#713). -->
                  <div class="flex justify-between">
                    <span class="text-text-muted">Dedup</span>
                    <span class="font-medium text-text tabular-nums">Overhead {formatBytes(sum.overhead)}</span>
                  </div>
                  <p class="text-text-muted" data-testid="dedup-overhead">
                    Using {formatBytes(sum.physical)} to store {formatBytes(sum.logical)} so far. Savings grow as more backups share data.{#if sum.reclaimable > 0} Run cleanup to reclaim unused space.{/if}
                  </p>
                {:else if sum.kind === 'even'}
                  <div class="flex justify-between">
                    <span class="text-text-muted">Dedup</span>
                    <span class="font-medium text-text tabular-nums">No savings yet ({formatBytes(sum.logical)} → {formatBytes(sum.physical)})</span>
                  </div>
                {:else}
                  <div class="flex justify-between">
                    <span class="text-text-muted">Dedup</span>
                    <span class="text-text-dim">No backup data yet</span>
                  </div>
                {/if}
                <div class="flex justify-between text-text-dim">
                  <span>Chunks · Packs</span>
                  <span>{(s.total_chunks ?? 0).toLocaleString()} · {(s.total_packs ?? 0).toLocaleString()}</span>
                </div>
                <div class="flex justify-between text-text-dim">
                  <span>Reclaimable</span>
                  <span>
                    {formatBytes(s.wasted_bytes_estimate)}
                    {#if s.last_gc_at && s.last_gc_at !== '0001-01-01T00:00:00Z'}
                      <span class="text-text-dim">· as of last cleanup {relTime(s.last_gc_at)}</span>
                    {/if}
                  </span>
                </div>
                {#if !isReplicaMode()}
                <div class="pt-1">
                  <button
                    type="button"
                    onclick={() => runCleanup(dest.id)}
                    disabled={cleanupBusy.has(dest.id)}
                    class="px-2.5 py-1 text-xs rounded-md bg-surface-3 hover:bg-surface-4 text-text-muted hover:text-text disabled:opacity-50 transition-colors"
                    aria-label="{cleanupBusy.has(dest.id) ? 'Cleaning…' : 'Run cleanup'}: {dest.name}"
                  >
                    {cleanupBusy.has(dest.id) ? 'Cleaning…' : 'Run cleanup'}
                  </button>
                </div>
                {/if}
              {:else}
                <div class="text-text-dim italic">Dedup repo not initialised yet – first backup populates it.</div>
              {/if}
            </div>
          {/if}

          <div class="flex flex-wrap items-center gap-2 pt-3 border-t border-border" data-storage-card-footer>
            <span class="text-xs text-text-dim whitespace-nowrap" title={formatDate(dest.created_at)}>Added {formatDateCompact(dest.created_at)}</span>
            {#if jobCount > 0}
              <span
                class="text-xs px-2.5 py-1 rounded-full bg-surface-3 text-text-muted font-medium whitespace-nowrap tabular-nums"
                title={depUsage.secondary > 0 ? `${depUsage.primary} primary, ${depUsage.secondary} secondary` : undefined}
              >
                {`${jobCount} job${jobCount !== 1 ? 's' : ''}${depUsage.primary === 0 && depUsage.secondary > 0 ? ' (secondary)' : ''}`}
              </span>
            {:else}
              <span class="text-xs text-text-dim whitespace-nowrap">No jobs</span>
            {/if}
            {#if dest.health_check_on_demand}
              <span class="text-xs px-2.5 py-1 rounded-full bg-surface-3 text-text-muted font-medium whitespace-nowrap" title={onDemandHealthTitle(dest)}>On demand</span>
            {:else if dest.last_health_check_at}
              {#if dest.last_health_check_status === 'ok'}
                <span class="text-xs px-2.5 py-1 rounded-full bg-success/10 text-success font-medium whitespace-nowrap" title={`Last health check: ${formatDate(dest.last_health_check_at)}`}>Healthy</span>
              {:else if dest.last_health_check_status === 'failed'}
                <span class="text-xs px-2.5 py-1 rounded-full bg-danger/10 text-danger font-medium whitespace-nowrap" title={dest.last_health_check_error || 'health check failed'}>Unhealthy</span>
              {/if}
            {/if}
            {#if dest.credentials_locked}
              <span class="text-xs px-2.5 py-1 rounded-full bg-danger/10 text-danger font-medium whitespace-nowrap" title="This server's vault.key can't open the stored credentials. Edit the destination and enter them again, or restore the original vault.key.">Credentials locked</span>
            {/if}
            {#if dest.breaker_state === 'open'}
              <span
                class="text-xs px-2.5 py-1 rounded-full bg-danger/10 text-danger font-medium whitespace-nowrap"
                title={dest.breaker_opened_at ? `Breaker open since ${formatDate(dest.breaker_opened_at)}. Backups still check it when they start, but failed backups are not retried automatically.` : 'Circuit breaker is open. Backups still check this destination when they start, but failed backups are not retried automatically.'}
              >
                Breaker open
              </span>
              {#if !isReplicaMode()}
              <button
                type="button"
                onclick={() => resetBreaker(dest.id)}
                disabled={breakerBusy.has(dest.id)}
                class="text-xs px-2.5 py-1 rounded-full font-medium bg-surface-3 text-text-muted hover:bg-surface-4 hover:text-text whitespace-nowrap disabled:opacity-50 transition-colors"
                aria-label="{breakerBusy.has(dest.id) ? 'Resetting…' : 'Reset breaker'}: {dest.name}"
              >
                {breakerBusy.has(dest.id) ? 'Resetting…' : 'Reset breaker'}
              </button>
              {/if}
            {/if}
            <button
              onclick={() => testConnection(dest.id)}
              disabled={testingIds.has(dest.id)}
              aria-label="{testingIds.has(dest.id) ? 'Testing…' : tr ? (tr.success ? 'Connected' : 'Failed') : 'Test'}: {dest.name}"
              class="ml-auto shrink-0 text-xs px-2.5 py-1 rounded-full font-medium transition-colors whitespace-nowrap min-w-[88px] text-center inline-flex items-center justify-center gap-1
                {tr
                  ? (tr.success ? 'bg-success/10 text-success hover:bg-success/20' : 'bg-danger/10 text-danger hover:bg-danger/20')
                  : 'bg-surface-3 text-text-muted hover:bg-surface-4 hover:text-text'}"
            >
              {#if testingIds.has(dest.id)}
                Testing…
              {:else if tr}
                {#if tr.success}<svg aria-hidden="true" class="w-3 h-3" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="3" d={ICONS.check}/></svg> Connected{:else}<svg aria-hidden="true" class="w-3 h-3" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.close}/></svg> Failed{/if}
              {:else}
                Test
              {/if}
            </button>
          </div>
        </div>
      {/each}
    </div>
  {/if}
</div>

<!-- Create/Edit Modal -->
<Modal show={showModal} title={editing ? 'Edit Storage' : 'Add Storage'} onclose={requestCloseForm}>
  <StorageForm
    initial={editing}
    submitLabel={editing ? 'Save Changes' : 'Add Storage'}
    onsaved={onFormSaved}
    oncancel={requestCloseForm}
    ontoast={showToast}
    bind:dirty={formDirty}
    stickyActions
  />
</Modal>

<ConfirmDialog
  show={confirmDiscard}
  title="Discard changes?"
  message="Your changes to this destination haven't been saved."
  confirmLabel="Discard"
  cancelLabel="Keep editing"
  onconfirm={discardForm}
  oncancel={() => { confirmDiscard = false }}
/>

<!-- Enhanced Delete Dialog -->
<ConfirmDialog
  show={confirmDelete.show}
  title="Delete Storage"
  confirmLabel={confirmDelete.deleteFiles ? 'Delete Storage & Files' : 'Delete Storage'}
  confirmDisabled={confirmDelete.deleteFiles && deleteWord !== 'DELETE'}
  onconfirm={doDeleteStorage}
  oncancel={() => { confirmDelete = emptyConfirmDelete() }}
>
  {#snippet description()}Are you sure you want to delete <strong class="text-text">{confirmDelete.name}</strong>?{/snippet}

    {#if confirmDelete.lookupError}
      <InlineNotice role="alert">
        Vault could not check which jobs and Restore Points use this storage ({confirmDelete.lookupError}). If any do, Vault refuses to delete it. Close this dialog and try again to see them.
      </InlineNotice>
    {/if}
    {#if confirmDelete.primaryJobCount > 0}
      <div class="mt-3 p-3 bg-warning/10 border border-warning/30 rounded-lg" data-primary-delete-warning>
        <p class="text-sm text-warning font-medium flex items-center gap-1.5"><svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg> {confirmDelete.primaryJobCount} job{confirmDelete.primaryJobCount !== 1 ? 's' : ''} use{confirmDelete.primaryJobCount === 1 ? 's' : ''} this storage as Primary</p>
        <p class="text-xs text-text-dim mt-1">Those jobs will be disabled and will need to be re-pointed at a storage destination before they can run.</p>
        {#if confirmDelete.primaryJobs.length > 0}
          <p class="text-xs text-text-muted mt-1">Primary jobs: {confirmDelete.primaryJobs.map((j) => j.name).join(', ')}</p>
        {/if}
      </div>
    {/if}
    {#if confirmDelete.secondaryJobCount > 0}
      <div class="mt-3 p-3 bg-info/10 border border-info/30 rounded-lg" data-secondary-detach-warning>
        <p class="text-sm text-info font-medium flex items-center gap-1.5"><svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.info}/></svg> {confirmDelete.secondaryJobCount} job{confirmDelete.secondaryJobCount !== 1 ? 's' : ''} use{confirmDelete.secondaryJobCount === 1 ? 's' : ''} this storage as a Secondary Destination</p>
        <p class="text-xs text-text-dim mt-1">
          {#if confirmDelete.deleteFiles}
            Those jobs will stay enabled with this Secondary Destination detached. Vault backup files stored on this destination will be deleted, while Restore Points on other destinations remain untouched.
          {:else}
            Those jobs will stay enabled with this Secondary Destination detached, and their existing Restore Points will be preserved.
          {/if}
        </p>
        {#if confirmDelete.secondaryJobs.length > 0}
          <p class="text-xs text-text-muted mt-1">Affected jobs: {confirmDelete.secondaryJobs.map((j) => j.name).join(', ')}</p>
        {/if}
      </div>
    {/if}
    {#if confirmDelete.restorePointCount > 0}
      <div class="mt-3 p-3 bg-warning/10 border border-warning/30 rounded-lg" data-restore-points-warning>
        <p class="text-sm text-warning font-medium flex items-center gap-1.5"><svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg> {confirmDelete.restorePointCount} Restore Point{confirmDelete.restorePointCount !== 1 ? 's are' : ' is'} stored on this destination</p>
        <p class="text-xs text-text-dim mt-1">Without this destination, Vault can no longer restore, verify or prune {confirmDelete.restorePointCount !== 1 ? 'them' : 'it'}, even for jobs that now back up elsewhere.</p>
      </div>
    {/if}

    <fieldset class="mt-4 space-y-2">
      <legend class="text-sm font-medium text-text mb-2">Backup files</legend>
      <label class="flex items-start gap-3 p-3 rounded-lg border cursor-pointer transition-colors {!confirmDelete.deleteFiles ? 'border-vault bg-vault/5' : 'border-border hover:border-vault/30'}">
        <input type="radio" name="delStorageMode" checked={!confirmDelete.deleteFiles}
          onchange={() => confirmDelete.deleteFiles = false}
          class="mt-0.5 accent-vault" />
        <div>
          <p class="text-sm font-medium text-text">Keep backup files</p>
          <p class="text-xs text-text-dim mt-0.5">Only remove the storage destination from Vault. Files remain on storage.</p>
        </div>
      </label>
      <label class="flex items-start gap-3 p-3 rounded-lg border cursor-pointer transition-colors {confirmDelete.deleteFiles ? 'border-danger bg-danger/5' : 'border-border hover:border-danger/30'}">
        <input type="radio" name="delStorageMode" checked={confirmDelete.deleteFiles}
          disabled={!confirmDelete.canDeleteFiles}
          onchange={() => confirmDelete.deleteFiles = true}
          class="mt-0.5 accent-[var(--color-danger)]" />
        <div>
          <p class="text-sm font-medium text-text">Delete Vault backup files</p>
          <p class="text-xs text-text-dim mt-0.5">Remove the storage destination <strong class="text-danger">and permanently delete the Vault-managed restore points</strong> on it. Other files and folders in the destination are left untouched.</p>
          {#if !confirmDelete.canDeleteFiles}
            <p class="text-xs text-warning mt-0.5">This Destination does not support deleting its backup files from Vault.</p>
          {/if}
        </div>
      </label>
    </fieldset>
    {#if confirmDelete.deleteFiles}
      <TypedConfirmField bind:value={deleteWord} onenter={doDeleteStorage} />
    {/if}
</ConfirmDialog>

<!-- Import Backups Modal -->
{#snippet backupReasons(label, backups)}
  <ul aria-label={label} class="max-h-48 overflow-y-auto divide-y divide-border border border-border rounded-lg">
    {#each backups as backup, i (i)}
      <li class="px-3 py-2 text-xs">
        <p class="font-medium text-text break-words">{backup.job_name || 'Unknown Job'}</p>
        <p class="text-text-dim font-mono break-all">{backup.storage_path}</p>
        <p class="text-text-muted mt-0.5">{backup.message}</p>
      </li>
    {/each}
  </ul>
{/snippet}

{#snippet restoreDatabase()}
  {#if vaultDBInfo}
    <details class="group">
      <summary class="flex items-center gap-2 cursor-pointer text-sm font-medium text-text-muted hover:text-text">
        <svg aria-hidden="true" class="w-4 h-4 transition-transform group-open:rotate-90" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronRight}/></svg>
        Restore Full Database
      </summary>
      <div class="mt-3 pl-6 space-y-2">
        <p class="text-xs text-text-dim">Restoring the database will replace <strong>all</strong> current data (jobs, history, settings).</p>
        {#if vaultDBInfo.encrypted}
          <label for="restore-db-passphrase" class="block text-xs font-medium text-text-muted">Backup Passphrase of this database copy</label>
          <PasswordInput
            id="restore-db-passphrase"
            bind:value={restoreDBPassphrase}
            toggleLabel="Show passphrase"
            class="w-full px-3 py-1.5 max-lg:min-h-11 text-sm bg-surface-3 border border-border rounded-lg text-text placeholder-text-muted focus:outline-none focus:border-vault"
          />
        {/if}
        <button
          type="button"
          disabled={restoringDB || (vaultDBInfo.encrypted && !restoreDBPassphrase)}
          onclick={() => doRestoreDB(vaultDBInfo)}
          class="w-full text-left px-3 py-2 max-lg:min-h-11 text-xs rounded-lg border border-border hover:border-warning/50 hover:bg-warning/5 transition-colors disabled:opacity-50 disabled:cursor-not-allowed"
        >
          <span class="font-medium text-text">Vault Database</span>
          <span class="text-text-dim ml-2">{vaultDBInfo.modified_at ? formatDate(vaultDBInfo.modified_at) : ''}</span>
        </button>
      </div>
    </details>
  {/if}
{/snippet}

<Modal show={showImport} title={`Import Backups – ${importStorageName}`} onclose={() => showImport = false}>
  {#if importFromPBS}
  <div class="mb-4 flex items-start justify-between gap-3">
    <p class="text-xs text-text-dim">
      Vault looks for its backups in the namespace of this Destination, also for those of other Vault servers. It ignores backups of other programs.
    </p>
    <button
      type="button"
      onclick={() => scanStorage()}
      disabled={scanning}
      class="px-3 py-2 max-lg:min-h-11 text-sm font-medium text-text bg-surface-3 hover:bg-surface-4 rounded-lg transition-colors disabled:opacity-40 disabled:cursor-not-allowed shrink-0"
    >
      {scanning ? 'Scanning…' : 'Scan again'}
    </button>
  </div>
  {:else}
  <!-- Subfolder field – always visible so users can rescan with a different path -->
  <div class="mb-4">
    <label for="import-base-path" class="block text-xs font-medium text-text-muted mb-1">
      Subfolder <span class="font-normal text-text-dim">(optional – leave blank to scan the storage root)</span>
    </label>
    <div class="flex gap-2">
      <input
        id="import-base-path"
        type="text"
        bind:value={importBasePath}
        placeholder="e.g. appdata-backups or appdata/ab_archives"
        class="flex-1 px-3 py-2 text-sm bg-surface-3 border border-border rounded-lg text-text placeholder-text-muted focus:outline-none focus:border-vault max-lg:min-h-11"
        onkeydown={(e) => e.key === 'Enter' && !scanning && scanStorage()}
      />
      <button
        type="button"
        onclick={() => scanStorage()}
        disabled={scanning}
        class="px-3 py-2 text-sm font-medium text-on-vault bg-vault hover:bg-vault-dark rounded-lg transition-colors disabled:opacity-40 disabled:cursor-not-allowed shrink-0"
      >
        {scanning ? 'Scanning…' : 'Scan'}
      </button>
    </div>
    <p class="text-xs text-text-dim mt-1">
      Scans for native Vault backup manifests. For AppData Backup (<code class="font-mono">ab_*</code>) archives, use the guided migration workflow.
    </p>
  </div>
  {/if}

  {#if appdataNotice.required}
    <div role="status" class="mb-4 p-3 rounded-lg bg-warning/10 border border-warning/30 space-y-2">
      <p class="text-xs font-semibold text-warning">
        AppData Backup archive{appdataNotice.setsFound !== 1 ? 's' : ''} detected ({appdataNotice.setsFound} set{appdataNotice.setsFound !== 1 ? 's' : ''})
      </p>
      <p class="text-xs text-text-muted">
        AppData Backup (<code class="font-mono">ab_*</code>) archives are no longer imported through the native container importer. Use the guided migration workflow to inventory, verify, and restore them safely.
      </p>
      <div class="flex flex-wrap items-center gap-2">
        <a
          href={`#${appdataNotice.migrationUrl}`}
          onclick={() => showImport = false}
          class="px-3 py-1.5 text-xs font-medium text-on-vault bg-vault hover:bg-vault-dark rounded-lg transition-colors"
        >
          Open Guided Migration
        </a>
        <button
          type="button"
          onclick={() => { showImport = false; showRepair = true }}
          class="px-3 py-1.5 text-xs font-medium text-text bg-surface-3 hover:bg-surface-4 rounded-lg transition-colors"
        >
          Repair Previous Imports
        </button>
      </div>
    </div>
  {/if}

  {#if !scanning && skippedBackups.length > 0}
    <div class="mb-4 space-y-2" data-import-skipped>
      <InlineNotice role="alert">
        {skippedBackups.length} backup{skippedBackups.length !== 1 ? 's or folders' : ' or folder'} on this storage cannot be imported.
      </InlineNotice>
      {@render backupReasons('Backups that cannot be imported', skippedBackups)}
    </div>
  {/if}

  {#if !scanning && scanNotice && scannedBackups.length + skippedBackups.length > 0}
    <div class="mb-4"><InlineNotice tone="info">{scanNotice}</InlineNotice></div>
  {/if}

  {#if !scanning && scanNext}
    <div class="mb-4">
      <button type="button" onclick={() => scanStorage({ after: scanNext })}
        class="px-3 py-1.5 max-lg:min-h-11 text-xs font-medium text-text bg-surface-3 hover:bg-surface-4 rounded-lg transition-colors">
        Look for older backups
      </button>
    </div>
  {/if}

  {#if scanning}
    <Spinner text="Scanning storage for backups..." />
  {:else if scannedBackups.length === 0}
    <EmptyState
      title={skippedBackups.length > 0 || vaultDBInfo ? 'No backups to import' : 'No native Vault backups found'}
      description={skippedBackups.length > 0
        ? 'Vault cannot use what it found at this path. The list above gives the reasons.'
        : vaultDBInfo
        ? 'This storage holds a backup of the Vault database, but no Restore Points to import.'
        : importFromPBS
        ? scanNotice
        : 'No Vault backup manifests were found at this path. If you are migrating AppData Backup (ab_*) archives, use the Guided Migration workflow instead.'}
    >
      {#snippet iconSlot()}
        <svg aria-hidden="true" class="w-12 h-12 text-text-dim" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ICONS.folder}/></svg>
      {/snippet}
    </EmptyState>
    {@render restoreDatabase()}
    <div class="flex justify-end mt-4">
      <button type="button" onclick={() => showImport = false}
        class="px-4 py-2 text-sm font-medium text-text-muted hover:text-text bg-surface-3 hover:bg-surface-4 rounded-lg transition-colors">
        Close
      </button>
    </div>
  {:else}
    <div class="space-y-4">
      <p class="text-sm text-text-muted">Found <strong class="text-text">{scannedBackups.length}</strong> backup{scannedBackups.length !== 1 ? 's' : ''} on storage. Select which to import.</p>

      {#if importFromPBS}
        <InlineNotice tone="info">
          Each Job of another server becomes a disabled Job here. Vault's retention never deletes an imported backup{appliesRetention(importDest) ? ', although Vault manages the retention of this Destination' : ''}, because another server may still use it. If you delete a Restore Point or a Job with its backups yourself{appliesRetention(importDest) ? ', Vault also deletes the snapshots on Proxmox Backup Server' : ', the snapshots stay on Proxmox Backup Server'}.
        </InlineNotice>
      {/if}

      {#if needsPassphrase}
        <div class="p-3 bg-vault/5 border border-vault/30 rounded-lg space-y-2">
          <div class="flex items-center gap-2 text-xs font-medium text-vault-text">
            <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.lock}/>
            </svg>
            <span>One or more backups are encrypted. Enter the Backup Passphrase to unlock manifest details and import.</span>
          </div>
          <label for="import-passphrase" class="sr-only">Backup Passphrase</label>
          <div class="flex gap-2">
            <div class="flex-1 min-w-0">
              <PasswordInput
                id="import-passphrase"
                bind:value={importPassphrase}
                toggleLabel="Show passphrase"
                class="w-full px-3 py-1.5 max-lg:min-h-11 text-sm bg-surface-3 border border-border rounded-lg text-text placeholder-text-muted focus:outline-none focus:border-vault"
                onkeydown={(e) => e.key === 'Enter' && !scanning && importPassphrase && scanStorage()}
              />
            </div>
            <button
              type="button"
              onclick={() => scanStorage()}
              disabled={scanning || !importPassphrase}
              class="px-3 py-1.5 text-xs font-medium text-on-vault bg-vault hover:bg-vault-dark rounded-lg transition-colors disabled:opacity-40 disabled:cursor-not-allowed shrink-0"
            >
              Unlock
            </button>
          </div>
        </div>
      {/if}

      <!-- Select All -->
      <label class="flex items-center gap-2 text-sm text-text-muted cursor-pointer">
        <input type="checkbox" checked={selectedBackups.size === scannedBackups.length}
          onchange={toggleAllBackups} class="accent-vault" />
        Select All
      </label>

      <!-- Backup list -->
      <div class="max-h-72 overflow-y-auto space-y-2 border border-border rounded-lg p-2">
        {#each scannedBackups as backup, idx (idx)}
          <label class="flex items-start gap-3 p-3 rounded-lg border cursor-pointer transition-colors {selectedBackups.has(idx) ? 'border-vault/50 bg-vault/5' : 'border-border hover:border-vault/30'}">
            <input type="checkbox" checked={selectedBackups.has(idx)}
              onchange={() => toggleBackup(idx)} class="mt-0.5 accent-vault" />
            <div class="flex-1 min-w-0">
              <div class="flex items-center justify-between">
                <p class="text-sm font-medium text-text truncate">{backup.job_name || 'Unknown Job'}</p>
                {#if backup.size_bytes}
                  <span class="text-xs text-text-dim shrink-0 ml-2">{formatBytes(backup.size_bytes)}</span>
                {/if}
              </div>
              <div class="flex flex-wrap gap-x-3 mt-1 text-xs text-text-dim">
                {#if backup.backup_type}<span>{backup.backup_type}</span>{/if}
                {#if backup.compression}<span>{backup.compression}</span>{/if}
                {#if backup.encrypted}
                  <span class="inline-flex items-center gap-1 text-warning">
                    <svg aria-hidden="true" class="w-3 h-3" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.lock}/></svg>
                    Locked ({backup.key})
                  </span>
                {:else if backup.encryption && backup.encryption !== 'none'}
                  <span class="inline-flex items-center gap-1">
                    <svg aria-hidden="true" class="w-3 h-3" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.lock}/></svg>
                    {backup.encryption}
                  </span>
                {/if}
                {#if backup.created_at}<span>{formatDate(backup.created_at)}</span>{/if}
              </div>
              {#if importFromPBS}
                <p class="text-xs text-text-muted mt-0.5 break-words">
                  {importServer(backup)}, Job {backup.job_id}: {importItems(backup)}
                </p>
              {/if}
              {#if backup.unsigned}
                <p class="text-xs text-warning mt-0.5 break-words">Not encrypted: anyone who can write to the datastore could have made it</p>
              {/if}
              <p class="text-xs text-text-dim mt-0.5 truncate font-mono" title={backup.storage_path}>{backup.storage_path}</p>
            </div>
          </label>
        {/each}
      </div>

      {@render restoreDatabase()}

      {#if importResult}
        {@const left = importResult.not_imported}
        <div class="space-y-2" data-import-result>
          <InlineNotice tone={importResult.imported > 0 ? 'warning' : 'danger'} role="alert">
            {#if importResult.imported === 0}No backups were imported.{/if}
            {left.length} of {importResult.total} backup{importResult.total !== 1 ? 's' : ''} {left.length !== 1 ? 'were' : 'was'} not imported.
            {#if importResult.imported > 0}{importResult.imported} imported.{/if}
            {#if importResult.already_imported > 0}{importResult.already_imported} already imported.{/if}
          </InlineNotice>
          {@render backupReasons('Backups not imported', left)}
        </div>
      {/if}

      <div class="flex justify-end gap-3 pt-4 border-t border-border">
        <button type="button" onclick={() => showImport = false}
          class="px-4 py-2 text-sm font-medium text-text-muted hover:text-text bg-surface-3 hover:bg-surface-4 rounded-lg transition-colors">
          Cancel
        </button>
        <button
          type="button"
          onclick={doImport}
          disabled={selectedBackups.size === 0 || importing}
          class="px-4 py-2 text-sm font-medium text-on-vault bg-vault hover:bg-vault-dark rounded-lg transition-colors disabled:opacity-40 disabled:cursor-not-allowed"
        >
          {#if importing}Importing...{:else}Import {selectedBackups.size} Backup{selectedBackups.size !== 1 ? 's' : ''}{/if}
        </button>
      </div>
    </div>
  {/if}
</Modal>

<ConfirmDialog
  show={!!confirmReplaceDB}
  title="Replace Vault Database"
  message="Replace the current Vault database with this backup copy?"
  confirmLabel="Replace Database"
  busyLabel="Replacing…"
  confirmWord="REPLACE"
  source={replaceDBSummary.source}
  consequences={replaceDBSummary.consequences}
  busy={restoringDB}
  onconfirm={confirmRestoreDB}
  oncancel={() => confirmReplaceDB = null}
/>

{#if browseDest}
  <StorageBrowser destId={browseDest.id} destName={browseDest.name} ontoast={showToast} onclose={() => browseDest = null} />
{/if}

<RepairModal
  show={showRepair}
  onclose={() => showRepair = false}
  onrepaired={() => loadData()}
/>
