<script>
  import { onMount } from 'svelte'
  import { api } from '../lib/api.js'
  import { onWsMessage } from '../lib/ws.svelte.js'
  import { ICONS } from '../lib/icons.js'
  import Spinner from '../components/Spinner.svelte'
  import DiscoveryStep from '../components/migration/DiscoveryStep.svelte'
  import InventoryStep from '../components/migration/InventoryStep.svelte'
  import ImportStep from '../components/migration/ImportStep.svelte'
  import FinishStep from '../components/migration/FinishStep.svelte'
  import ConvertToVaultJobModal from '../components/migration/ConvertToVaultJobModal.svelte'

  const STEPS = [
    { id: 1, label: 'Detect' },
    { id: 2, label: 'Scan & Verify' },
    { id: 3, label: 'Migrate & Convert' },
    { id: 4, label: 'Finish' },
  ]

  let loading = $state(true)
  let busy = $state(false)
  let verifying = $state(false)
  let verifyCancelRequested = $state(false)
  let verifyScope = $state(null)
  let verifyProgress = $state(null)
  let errorMsg = $state('')
  let detectResult = $state(null)
  let sessions = $state([])
  let activeSession = $state(null)
  let currentStep = $state(1)
  let maxReachedStep = $state(1)
  let lastImportResult = $state(null)
  let lastReconstructResult = $state(null)
  let convertModalSession = $state(null)
  let convertSuccessMsg = $state('')

  function enterSession(sess) {
    activeSession = sess
    verifyProgress = null
    verifying = false
    lastImportResult = null
    lastReconstructResult = null
    // A completed session whose history and Vault Jobs were removed since has
    // nothing to finish: it starts at Scan & Verify again (#1059).
    const migrated = (sess?.sets || []).some((s) => s.imported_restore_point_id > 0) ||
      (sess?.schedules || []).some((s) => s.production_job_id > 0)
    if (sess?.status === 'completed' && migrated) {
      currentStep = 4
      maxReachedStep = 4
    } else {
      currentStep = 2
      maxReachedStep = 2
    }
  }

  function resetToDetect() {
    activeSession = null
    currentStep = 1
    maxReachedStep = 1
    lastImportResult = null
    lastReconstructResult = null
    verifyProgress = null
    verifying = false
    errorMsg = ''
  }

  function goToStep(stepId) {
    if (busy || verifying) return
    if (stepId === currentStep || stepId > maxReachedStep) return
    if (stepId === 1) {
      resetToDetect()
      return
    }
    if (!activeSession) return
    currentStep = stepId
  }

  function advanceToStep(stepId) {
    currentStep = stepId
    if (stepId > maxReachedStep) {
      maxReachedStep = stepId
    }
  }

  async function loadInitial() {
    loading = true
    errorMsg = ''
    try {
      const [det, listRes] = await Promise.all([
        api.detectAppdataMigration(),
        api.listAppdataMigrationSessions(),
      ])
      detectResult = det
      sessions = listRes?.sessions || []
    } catch (err) {
      errorMsg = err?.message || 'Failed to load AppData Backup migration status.'
    } finally {
      loading = false
    }
  }

  async function reloadSessionList() {
    try {
      const listRes = await api.listAppdataMigrationSessions()
      sessions = listRes?.sessions || []
    } catch {
      // Preserve existing list if refresh fails
    }
  }

  async function reloadActiveSession(id) {
    try {
      activeSession = await api.getAppdataMigrationSession(id)
      await reloadSessionList()
    } catch {
      // Preserve existing session view if reload fails
    }
  }

  async function handleDiscoverAuto() {
    busy = true
    errorMsg = ''
    try {
      const sess = await api.discoverAppdataMigration({ mode: 'auto' })
      enterSession(sess)
      await reloadSessionList()
    } catch (err) {
      errorMsg = err?.message || 'Automatic discovery failed.'
    } finally {
      busy = false
    }
  }

  async function handleDiscoverManual({ config_path, source_path }) {
    busy = true
    errorMsg = ''
    try {
      const sess = await api.discoverAppdataMigration({
        mode: 'manual',
        config_path,
        source_path,
      })
      enterSession(sess)
      await reloadSessionList()
    } catch (err) {
      errorMsg = err?.message || 'Manual discovery failed.'
    } finally {
      busy = false
    }
  }

  async function handleResumeSession(id) {
    busy = true
    errorMsg = ''
    convertSuccessMsg = ''
    try {
      const sess = await api.getAppdataMigrationSession(id)
      enterSession(sess)
    } catch (err) {
      errorMsg = err?.message || 'Failed to resume migration session.'
    } finally {
      busy = false
    }
  }

  async function handleConvertSession(id) {
    busy = true
    errorMsg = ''
    convertSuccessMsg = ''
    try {
      convertModalSession = await api.getAppdataMigrationSession(id)
    } catch (err) {
      errorMsg = err?.message || 'Failed to load migration session for conversion.'
    } finally {
      busy = false
    }
  }

  async function handleSessionConverted(res) {
    const names = (res?.schedules || [])
      .filter((s) => s.mode !== 'skip' && s.production_job_name)
      .map((s) => s.production_job_name)
    convertSuccessMsg =
      names.length > 0
        ? `Created Vault Job${names.length === 1 ? '' : 's'} ${names.map((n) => `"${n}"`).join(', ')} from imported history.`
        : 'Created Vault Job from imported history.'
    convertModalSession = null
    await reloadSessionList()
  }

  async function handleRefresh(id) {
    busy = true
    errorMsg = ''
    try {
      activeSession = await api.refreshAppdataMigrationSession(id)
      await reloadSessionList()
    } catch (err) {
      // Keep activeSession intact so API failure never erases session state.
      errorMsg = err?.message || 'Failed to refresh migration inventory.'
    } finally {
      busy = false
    }
  }

  async function handleVerify(id, opts = {}) {
    verifying = true
    verifyCancelRequested = false
    verifyScope = {
      setIds: Array.isArray(opts?.set_ids) && opts.set_ids.length > 0 ? new Set(opts.set_ids) : null,
      artifactIds: Array.isArray(opts?.artifact_ids) && opts.artifact_ids.length > 0 ? new Set(opts.artifact_ids) : null,
    }
    errorMsg = ''
    verifyProgress = {
      session_id: id,
      operation: 'verify',
      status: 'running',
      total: 0,
      completed: 0,
      verified: 0,
      unverified: 0,
      failed: 0,
      unavailable: 0,
      skipped: 0,
      percent: 0,
    }
    try {
      const res = await api.verifyMigrationSession(id, opts)
      if (res?.session) {
        activeSession = res.session
      }
      if (!res?.background) {
        verifying = false
        verifyProgress = {
          session_id: id,
          operation: 'verify',
          status: res?.status || 'completed',
          total: res?.total ?? 0,
          completed: res?.processed ?? 0,
          verified: res?.verified ?? 0,
          unverified: res?.unverified ?? 0,
          failed: res?.failed ?? 0,
          unavailable: res?.unavailable ?? 0,
          skipped: res?.skipped ?? 0,
          percent: 100,
        }
        await reloadSessionList()
      } else {
        verifyProgress = {
          ...verifyProgress,
          total: res?.total ?? 0,
          skipped: res?.skipped ?? 0,
        }
      }
    } catch (err) {
      verifying = false
      verifyProgress = null
      errorMsg = err?.message || 'Failed to verify backup archives.'
    }
  }

  async function handleCancel(id) {
    if (verifying) {
      verifyCancelRequested = true
    }
    try {
      await api.cancelAppdataMigrationOperation(id)
    } catch (err) {
      errorMsg = err?.message || 'Failed to cancel operation.'
    }
  }

  async function handleImport(payload) {
    if (!activeSession) return null
    busy = true
    errorMsg = ''
    try {
      const res = await api.importMigrationSets(activeSession.id, payload)
      if (res?.session) {
        activeSession = res.session
      }
      lastImportResult = res
      await reloadSessionList()
      return res
    } catch (err) {
      errorMsg = err?.message || 'Failed to import backup sets.'
      return null
    } finally {
      busy = false
    }
  }

  async function handleReconstruct(payload) {
    if (!activeSession) return null
    busy = true
    errorMsg = ''
    try {
      const res = await api.reconstructMigrationJobs(activeSession.id, payload)
      if (res?.session) {
        activeSession = res.session
      }
      lastReconstructResult = res
      await reloadSessionList()
      return res
    } catch (err) {
      errorMsg = err?.message || 'Failed to configure future Vault Jobs.'
      throw err
    } finally {
      busy = false
    }
  }

  function handleImportComplete({ importResult, reconstructResult }) {
    if (importResult !== undefined) {
      lastImportResult = importResult
    }
    if (reconstructResult !== undefined) {
      lastReconstructResult = reconstructResult
    }
    advanceToStep(4)
  }

  async function handleSessionCompleted(updatedSession) {
    if (updatedSession) {
      activeSession = updatedSession
    }
    await reloadSessionList()
  }

  $effect(() => {
    const sessionId = activeSession?.id
    if (!verifying || !sessionId) return

    let cancelled = false
    let pollInFlight = false

    const poll = async () => {
      if (cancelled || pollInFlight) return
      pollInFlight = true
      try {
        const refreshed = await api.getAppdataMigrationSession(sessionId)
        if (cancelled || !verifying || activeSession?.id !== sessionId) return
        activeSession = refreshed

        const allSets = refreshed?.sets || []
        const scopedSets = verifyScope?.setIds
          ? allSets.filter((st) => verifyScope.setIds.has(st.id))
          : allSets
        const rawArtifacts = scopedSets.flatMap((st) => st.artifacts || [])
        const artifacts = verifyScope?.artifactIds
          ? rawArtifacts.filter((a) => verifyScope.artifactIds.has(a.id))
          : rawArtifacts
        const stillChecking = artifacts.some((a) => a.integrity_status === 'checking')
        const serverVerifying = refreshed?.active_operation === 'verify'
        const total = artifacts.length
        const doneCount = artifacts.filter(
          (a) => a.integrity_status !== 'checking' && a.integrity_status !== 'unchecked',
        ).length

        if (verifyProgress && total > 0) {
          verifyProgress = {
            ...verifyProgress,
            total,
            completed: doneCount,
            verified: artifacts.filter((a) => a.integrity_status === 'verified').length,
            unverified: artifacts.filter((a) => a.integrity_status === 'unverified').length,
            failed: artifacts.filter((a) => a.integrity_status === 'failed').length,
            unavailable: artifacts.filter((a) => a.integrity_status === 'unavailable').length,
            percent: Math.round((doneCount / total) * 100),
          }
        }

        if (!serverVerifying && !stillChecking) {
          verifying = false
          const uncheckedCount = artifacts.filter((a) => a.integrity_status === 'unchecked').length
          const wasCancelled = verifyCancelRequested || (total > 0 && uncheckedCount > 0)
          verifyCancelRequested = false
          verifyScope = null
          if (verifyProgress) {
            verifyProgress = {
              ...verifyProgress,
              status: wasCancelled ? 'cancelled' : 'completed',
              percent: wasCancelled && total > 0 ? Math.round((doneCount / total) * 100) : 100,
            }
          }
          await reloadSessionList()
        }
      } catch {
        // Keep existing state on transient poll error; next tick will retry.
      } finally {
        pollInFlight = false
      }
    }

    const timer = setInterval(poll, 2500)
    return () => {
      cancelled = true
      clearInterval(timer)
    }
  })

  onMount(() => {
    loadInitial()
    const unsubscribe = onWsMessage((msg) => {
      if (msg?.type !== 'migration_progress') return
      if (!activeSession || msg.session_id !== activeSession.id) return
      verifyProgress = msg
      if (msg.artifact_id && msg.artifact_state && activeSession?.sets) {
        activeSession = {
          ...activeSession,
          sets: activeSession.sets.map((st) => ({
            ...st,
            artifacts: (st.artifacts || []).map((a) =>
              a.id === msg.artifact_id ? { ...a, integrity_status: msg.artifact_state } : a
            ),
          })),
        }
      }
      if (msg.status === 'completed' || msg.status === 'cancelled') {
        verifying = false
        reloadActiveSession(activeSession.id)
      }
    })
    return unsubscribe
  })
</script>

<div class="space-y-6">
  <div class="flex flex-wrap items-center justify-between gap-3">
    <div>
      <h1 class="text-2xl font-bold text-text">AppData Backup Migration</h1>
      <p class="text-sm text-text-muted mt-1">
        Discover your existing AppData Backup configuration, review backup sets, and import them into Vault in read-only mode.
      </p>
    </div>
    <a href="#/storage" class="btn btn-secondary shrink-0">Back to Storage</a>
  </div>

  <!-- 4-step linear wizard progress indicator -->
  <nav aria-label="Migration steps" class="bg-surface-2 border border-border rounded-xl px-4 py-3">
    <ol class="grid grid-cols-2 sm:grid-cols-4 gap-2">
      {#each STEPS as step (step.id)}
        {@const isCurrent = currentStep === step.id}
        {@const isDone = step.id < currentStep}
        {@const isReachable = step.id <= maxReachedStep && !busy && !verifying}
        <li>
          <button
            type="button"
            class="w-full flex items-center gap-2.5 px-3 py-2 rounded-lg text-left transition-colors {isCurrent ? 'bg-vault/15 border border-vault/40 text-text font-semibold' : isDone ? 'bg-surface-3/60 border border-border text-text hover:bg-surface-3' : 'bg-surface/40 border border-transparent text-text-dim'} disabled:opacity-60 disabled:cursor-not-allowed"
            aria-current={isCurrent ? 'step' : undefined}
            disabled={!isReachable || isCurrent}
            onclick={() => goToStep(step.id)}
          >
            <span
              class="w-6 h-6 rounded-full flex items-center justify-center text-xs font-semibold shrink-0 {isCurrent ? 'bg-vault text-on-vault' : isDone ? 'bg-success/15 text-success' : 'bg-surface-3 text-text-muted'}"
            >
              {#if isDone}
                <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                  <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2.5" d={ICONS.check} />
                </svg>
              {:else}
                {step.id}
              {/if}
            </span>
            <span class="text-xs sm:text-sm truncate">{step.label}</span>
          </button>
        </li>
      {/each}
    </ol>
  </nav>

  {#if convertSuccessMsg}
    <div role="status" class="bg-success/10 border border-success/30 text-success rounded-xl p-4 flex items-center justify-between gap-3">
      <div class="text-sm font-medium">{convertSuccessMsg}</div>
      <a href="#/jobs" class="btn btn-secondary text-xs shrink-0">View Jobs</a>
    </div>
  {/if}

  {#if errorMsg}
    <div role="alert" class="bg-danger/10 border border-danger/30 text-danger rounded-xl p-4 flex items-start gap-3">
      <svg aria-hidden="true" class="w-5 h-5 shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.error}/>
      </svg>
      <div class="text-sm flex-1">{errorMsg}</div>
    </div>
  {/if}

  {#if loading}
    <Spinner text="Checking for AppData Backup installations..." />
  {:else if currentStep === 1 || !activeSession}
    <DiscoveryStep
      {detectResult}
      {sessions}
      {busy}
      onDiscoverAuto={handleDiscoverAuto}
      onDiscoverManual={handleDiscoverManual}
      onResumeSession={handleResumeSession}
      onConvertSession={handleConvertSession}
    />
  {:else if currentStep === 2}
    <InventoryStep
      session={activeSession}
      {busy}
      {verifying}
      {verifyProgress}
      onRefresh={handleRefresh}
      onCancel={handleCancel}
      onVerify={handleVerify}
      onBack={resetToDetect}
      onContinue={() => advanceToStep(3)}
    />
  {:else if currentStep === 3}
    <ImportStep
      session={activeSession}
      {busy}
      importResult={lastImportResult}
      reconstructResult={lastReconstructResult}
      onImport={handleImport}
      onReconstruct={handleReconstruct}
      onComplete={handleImportComplete}
      onRefresh={handleRefresh}
      onBack={() => { currentStep = 2 }}
    />
  {:else}
    <FinishStep
      session={activeSession}
      importResult={lastImportResult}
      reconstructResult={lastReconstructResult}
      onBack={() => { currentStep = 3 }}
      onSessionCompleted={handleSessionCompleted}
    />
  {/if}
</div>

<ConvertToVaultJobModal
  show={Boolean(convertModalSession)}
  session={convertModalSession}
  onclose={() => { convertModalSession = null }}
  onconverted={handleSessionConverted}
/>
