<script>
  import { onMount } from 'svelte'
  import { SvelteMap } from 'svelte/reactivity'
  import { api } from '../lib/api.js'
  import { getRawHash } from '../lib/router.svelte.js'
  import { onWsMessage } from '../lib/ws.svelte.js'
  import { handleProgressMessage, restoreFromStatus } from '../lib/progress.svelte.js'
  import { outcomeFromCompletion, waitForRestoreOutcome } from '../lib/restore-sync.js'
  import Toast from '../components/Toast.svelte'
  import Spinner from '../components/Spinner.svelte'
  import LoadError from '../components/LoadError.svelte'
  import EmptyState from '../components/EmptyState.svelte'
  import RestoreRequestList from '../components/RestoreRequestList.svelte'
  import RestoreRequestReview from '../components/RestoreRequestReview.svelte'
  import RestoreWizard from '../components/RestoreWizard.svelte'
  import ImportedHistoryRestore from '../components/ImportedHistoryRestore.svelte'
  import ActiveMounts from '../components/ActiveMounts.svelte'
  import { isImportedHistoryJob } from '../lib/imported-history.js'
  import { refreshMounts } from '../lib/mounts.svelte.js'
  import { ICONS } from '../lib/icons.js'

  let loading = $state(true)
  let jobs = $state([])
  let loadError = $state('')
  let retrying = $state(false)
  let activeSource = $state('vault')
  let sourceInitialized = false
  let toast = $state({ message: '', type: 'info', key: 0 })
  let destroyed = false
  const restoreRuns = new SvelteMap()

  let standardJobs = $derived(jobs.filter(j => !isImportedHistoryJob(j)))
  let importedHistoryJobs = $derived(jobs.filter(j => isImportedHistoryJob(j)))

  // Parse query params from hash route (e.g. #/restore?job=1 or
  // #/restore?type=container&name=plex from the Dashboard / command palette).
  function getInitialParams() {
    const raw = getRawHash()
    const qIdx = raw.indexOf('?')
    if (qIdx === -1) return {}
    const params = new URLSearchParams(raw.slice(qIdx))
    return { job: params.get('job'), type: params.get('type'), name: params.get('name'), request: params.get('request') }
  }

  let requestId = $derived(getInitialParams().request)
  const initialParams = getInitialParams()
  const initialJobId = initialParams.job ?? null
  const initialType = initialParams.type ?? null
  const initialName = initialParams.name ?? null

  function showToast(message, type = 'info') {
    toast = { message, type, key: toast.key + 1 }
  }

  function rememberRestoreRun({ job_id: jobId, run_id: runId, run_type: runType }) {
    if (runType !== 'restore' || jobId == null || runId == null) return
    const jobKey = String(jobId)
    let tracked = restoreRuns.get(jobKey)
    // A delayed event for an older run must not displace the latest run for this job.
    if (tracked && Number(runId) < Number(tracked.runId)) return
    if (tracked?.runId !== String(runId)) {
      tracked = { jobId, runId: String(runId), resolving: false, reported: false }
      restoreRuns.set(jobKey, tracked)
    }
    return tracked
  }

  function showRestoreOutcome({ status, done, total, failed }, jobId) {
    const job = jobs.find(j => j.id === jobId)
    const jobSuffix = job?.name ? ` for ${job.name}` : jobId ? ` (Job #${jobId})` : ''
    if (status === 'completed') {
      showToast(`Restore completed successfully${jobSuffix} (${done}/${total} items restored)`, 'success')
    } else if (status === 'partial') {
      showToast(`Restore partially completed${jobSuffix} (${done}/${total} restored, ${failed} failed)`, 'warning')
    } else if (status === 'cancelled') {
      showToast(`Restore cancelled${jobSuffix}. The restore location may be partly restored.`, 'warning')
    } else {
      showToast(`Restore failed${jobSuffix} (${failed} items failed)`, 'error')
    }
  }

  function reportRestoreOutcome(tracked, outcome) {
    tracked.reported = true
    showRestoreOutcome(outcome, tracked.jobId)
  }

  async function resolveRestoreOutcome(tracked) {
    if (tracked.resolving) return
    tracked.resolving = true
    const jobKey = String(tracked.jobId)
    const isCurrent = () => !destroyed && !tracked.reported && restoreRuns.get(jobKey) === tracked
    try {
      const outcome = await waitForRestoreOutcome(api.getRun, tracked, isCurrent)
      if (outcome && isCurrent()) reportRestoreOutcome(tracked, outcome)
    } finally {
      tracked.resolving = false
    }
  }

  function handleRestoreCompletion(msg) {
    const { job_id: jobId, run_id: runId } = msg
    const outcome = outcomeFromCompletion(msg)
    if (jobId == null || runId == null) {
      if (outcome) showRestoreOutcome(outcome, jobId)
      return
    }
    const tracked = rememberRestoreRun(msg)
    if (!tracked || tracked.reported) return
    if (outcome) {
      reportRestoreOutcome(tracked, outcome)
    } else {
      void resolveRestoreOutcome(tracked)
    }
  }

  onMount(() => {
    loadJobs()
    refreshMounts()
    api.getRunnerStatus().then(status => {
      restoreFromStatus(status)
    }).catch(() => {})
    const unsub = onWsMessage((msg) => {
      handleProgressMessage(msg)
      if (msg.type === 'job_run_completed') {
        loadJobs()
        if (msg.run_type === 'restore') handleRestoreCompletion(msg)
      } else if (msg.type === 'job_run_started') {
        rememberRestoreRun(msg)
      } else if (msg.type === 'runner_status_snapshot') {
        if (msg.status?.active) rememberRestoreRun(msg.status)
      } else if (msg.type === 'import_completed') {
        loadJobs()
      }
    })
    return () => {
      destroyed = true
      unsub()
    }
  })

  // The wizard keeps its state: only a page without jobs shows the spinner.
  async function retryJobs() {
    loading = jobs.length === 0
    retrying = true
    await loadJobs()
    retrying = false
  }

  async function loadJobs() {
    try {
      jobs = (await api.listJobsForRestore()) || []
      loadError = ''
      const hasImported = jobs.some(j => isImportedHistoryJob(j))
      const hasStandard = jobs.some(j => !isImportedHistoryJob(j))
      if (!sourceInitialized) {
        sourceInitialized = true
        const initId = initialJobId != null ? Number(initialJobId) : null
        const matchesImported = initId != null && jobs.some(j => isImportedHistoryJob(j) && j.id === initId)
        activeSource = matchesImported || (!hasStandard && hasImported) ? 'imported' : 'vault'
      } else if (activeSource === 'imported' && !hasImported) {
        activeSource = 'vault'
      }
    } catch (e) {
      loadError = e.message || 'The request failed.'
    } finally {
      loading = false
    }
  }

  function handleImportedRestored({ mode, artifact, result }) {
    const name = artifact?.artifact_name || 'artifact'
    if (mode === 'inplace') {
      showToast(
        result?.status === 'partial'
          ? `In-place restore for ${name} completed with container restart warnings`
          : `In-place restore completed for ${name}`,
        result?.status === 'partial' ? 'warning' : 'success',
      )
      return
    }
    showToast(
      result?.export_only
        ? `Exported ${name} to ${result.destination_path}`
        : `Restored ${name} to ${result?.destination_path || 'alternate location'}`,
      'success',
    )
  }

  async function handleImportedRemoved({ job }) {
    const label = job?.name || 'Imported History Job'
    showToast(`Removed imported history for ${label}. Files on disk were not touched.`, 'success')
    await loadJobs()
  }

  async function handleImportedConverted({ result }) {
    const created = (result?.schedules || []).find((s) => s.mode !== 'skip' && s.production_job_name)
    const label = created?.production_job_name || 'Vault Job'
    showToast(`Created Vault Job "${label}" from imported history.`, 'success')
    await loadJobs()
  }

  async function handleRestore(jobId, payload) {
    const job = jobs.find(j => j.id === jobId)
    const jobLabel = job?.name ? ` in ${job.name}` : ` (Job #${jobId})`
    try {
      await api.restoreJob(jobId, payload)
      const count = payload.items?.length || 1
      const label = count === 1 ? (payload.items?.[0] || payload.item_name) : `${count} items`
      showToast(`Restore started for ${label}${jobLabel}`, 'success')
      return { ok: true }
    } catch (e) {
      showToast(`Restore failed${jobLabel}: ${e.message}`, 'error')
      return { ok: false, error: e.message }
    }
  }

  function handleMounted(session) {
    showToast(`Mounted backup at ${session.mount_path}`, 'success')
  }

  function handleUnmounted(mount) {
    showToast(`Unmounted ${mount.mount_path}`, 'info')
  }

  function handleUnmountError(err) {
    showToast(`Failed to unmount: ${err.message}`, 'error')
  }
</script>

<Toast message={toast.message} type={toast.type} key={toast.key} />

<div>
  <div class="mb-6">
    <h1 class="text-2xl font-bold text-text">Restore</h1>
    <p class="text-sm text-text-muted mt-1">Choose what to restore and the Restore Point to restore it from.</p>
  </div>

  {#if requestId}
    {#key requestId}<RestoreRequestReview {requestId} />{/key}
  {/if}
  <RestoreRequestList />

  {#if !requestId}
    <ActiveMounts onunmount={handleUnmounted} onunmounterror={handleUnmountError} />

    {#if loadError && !loading}
      <div class="mb-6">
        <LoadError title={jobs.length > 0 ? 'Could not refresh the jobs. This list can be out of date' : 'Could not load the jobs'} message={loadError} onretry={retryJobs} {retrying} />
      </div>
    {/if}

    {#if loading}
      <Spinner text="Loading..." />
    {:else if jobs.length === 0 && loadError}
      <!-- Unknown is not empty (#1041). -->
    {:else if jobs.length === 0}
      <EmptyState title="No backup jobs" description="Create a backup job first, then come back to restore.">
        {#snippet iconSlot()}
          <svg aria-hidden="true" class="w-12 h-12 text-text-dim" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ICONS.refresh}/></svg>
        {/snippet}
      </EmptyState>
    {:else}
      {#if importedHistoryJobs.length > 0}
        <div role="tablist" aria-label="Backup source" class="inline-flex items-center gap-1 p-1 mb-6 bg-surface-2 border border-border rounded-xl">
          <button
            type="button"
            role="tab"
            aria-selected={activeSource === 'vault'}
            onclick={() => { activeSource = 'vault' }}
            class="px-3.5 py-1.5 text-xs font-medium rounded-lg transition-colors cursor-pointer
              {activeSource === 'vault' ? 'bg-vault text-on-vault shadow-xs' : 'text-text-muted hover:text-text'}"
          >
            Vault Backups
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={activeSource === 'imported'}
            onclick={() => { activeSource = 'imported' }}
            class="px-3.5 py-1.5 text-xs font-medium rounded-lg transition-colors cursor-pointer inline-flex items-center gap-1.5
              {activeSource === 'imported' ? 'bg-vault text-on-vault shadow-xs' : 'text-text-muted hover:text-text'}"
          >
            <span>Imported Backups</span>
            <span class="px-1.5 py-0.5 rounded-full text-2xs font-semibold tabular-nums {activeSource === 'imported' ? 'bg-on-vault/20 text-on-vault' : 'bg-surface-3 text-text-muted'}">
              {importedHistoryJobs.length}
            </span>
          </button>
        </div>
      {/if}

      {#if activeSource === 'imported' && importedHistoryJobs.length > 0}
        <ImportedHistoryRestore jobs={importedHistoryJobs} {initialJobId} onRestored={handleImportedRestored} onRemoved={handleImportedRemoved} onConverted={handleImportedConverted} />
      {:else if standardJobs.length === 0}
        <EmptyState title="No Vault backup jobs" description="Create a Vault backup job or switch to Imported Backups to recover imported AppData Backup archives.">
          {#snippet iconSlot()}
            <svg aria-hidden="true" class="w-12 h-12 text-text-dim" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ICONS.refresh}/></svg>
          {/snippet}
        </EmptyState>
      {:else}
        <RestoreWizard jobs={standardJobs} onrestore={handleRestore} onmount={handleMounted} {initialJobId} {initialType} {initialName} />
      {/if}
    {/if}
  {/if}
</div>
