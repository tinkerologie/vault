<script>
  import { onMount } from 'svelte'
  import { api } from '../lib/api.js'
  import { onWsMessage } from '../lib/ws.svelte.js'
  import { ICONS } from '../lib/icons.js'
  import Spinner from '../components/Spinner.svelte'
  import DiscoveryStep from '../components/migration/DiscoveryStep.svelte'
  import InventoryStep from '../components/migration/InventoryStep.svelte'
  import ImportStep from '../components/migration/ImportStep.svelte'
  import SettingsReviewStep from '../components/migration/SettingsReviewStep.svelte'
  import ValidationStep from '../components/migration/ValidationStep.svelte'
  import CutoverStep from '../components/migration/CutoverStep.svelte'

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
  let activeTab = $state('inventory')
  let lastImportResult = $state(null)
  let reconstructConflicts = $state([])
  let unlockUnmetGates = $state([])
  let cutoverSummary = $state(null)
  let cutoverLoading = $state(false)
  let cutoverUnmetGates = $state([])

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
      activeSession = await api.discoverAppdataMigration({ mode: 'auto' })
      verifyProgress = null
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
      activeSession = await api.discoverAppdataMigration({
        mode: 'manual',
        config_path,
        source_path,
      })
      verifyProgress = null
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
    try {
      activeSession = await api.getAppdataMigrationSession(id)
      verifyProgress = null
    } catch (err) {
      errorMsg = err?.message || 'Failed to resume migration session.'
    } finally {
      busy = false
    }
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
      errorMsg = err?.message || 'Failed to verify legacy archives.'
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
      errorMsg = err?.message || 'Failed to import legacy backup sets.'
      return null
    } finally {
      busy = false
    }
  }

  async function handleReconstruct(id, payload) {
    busy = true
    errorMsg = ''
    reconstructConflicts = []
    try {
      const res = await api.reconstructMigrationJobs(id, payload)
      if (res?.session) {
        activeSession = res.session
      }
      await reloadSessionList()
    } catch (err) {
      if (err?.conflicts?.length) {
        reconstructConflicts = err.conflicts
      } else {
        errorMsg = err?.message || 'Failed to reconstruct Production Jobs.'
      }
    } finally {
      busy = false
    }
  }

  async function handleResolveReview(sessionId, reviewId, resolution) {
    busy = true
    errorMsg = ''
    try {
      activeSession = await api.resolveMigrationReview(sessionId, reviewId, resolution)
      await reloadSessionList()
    } catch (err) {
      errorMsg = err?.message || 'Failed to record review decision.'
    } finally {
      busy = false
    }
  }

  async function handleValidateSchedule(sessionId, scheduleKey, payload) {
    busy = true
    errorMsg = ''
    unlockUnmetGates = []
    try {
      const res = await api.validateMigrationSchedule(sessionId, scheduleKey, payload)
      if (res?.session) {
        activeSession = res.session
      }
      await reloadSessionList()
    } catch (err) {
      errorMsg = err?.message || 'Failed to save validation evidence.'
    } finally {
      busy = false
    }
  }

  async function handleUnlockSchedule(sessionId, scheduleKey, payload) {
    busy = true
    errorMsg = ''
    unlockUnmetGates = []
    try {
      const res = await api.unlockMigrationSchedule(sessionId, scheduleKey, payload)
      if (res?.session) {
        activeSession = res.session
      }
      await reloadSessionList()
    } catch (err) {
      if (err?.unmet_gates?.length) {
        unlockUnmetGates = err.unmet_gates
      } else {
        errorMsg = err?.message || 'Failed to unlock Production Job schedule.'
      }
    } finally {
      busy = false
    }
  }

  async function loadCutoverSummary(sessionId) {
    if (!sessionId) return
    cutoverLoading = true
    cutoverUnmetGates = []
    try {
      cutoverSummary = await api.getMigrationCutover(sessionId)
    } catch (err) {
      errorMsg = err?.message || 'Failed to evaluate cutover readiness.'
    } finally {
      cutoverLoading = false
    }
  }

  async function handleCompleteSession(sessionId, payload) {
    busy = true
    errorMsg = ''
    cutoverUnmetGates = []
    try {
      const res = await api.completeMigrationSession(sessionId, payload)
      if (res?.session) {
        activeSession = res.session
      }
      if (res?.cutover) {
        cutoverSummary = res.cutover
      }
      await reloadSessionList()
    } catch (err) {
      if (err?.unmet_gates?.length) {
        cutoverUnmetGates = err.unmet_gates
      } else {
        errorMsg = err?.message || 'Failed to complete migration session.'
      }
      if (err?.cutover) {
        cutoverSummary = err.cutover
      }
    } finally {
      busy = false
    }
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
        Discover your existing AppData Backup configuration and inventory legacy backup sets safely in read-only mode.
      </p>
    </div>
    <a href="#/storage" class="btn btn-secondary shrink-0">Back to Storage</a>
  </div>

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
  {:else if activeSession}
    <div class="flex flex-wrap items-center gap-2 border-b border-border pb-3" role="tablist" aria-label="Migration workflow steps">
      <button
        type="button"
        role="tab"
        aria-selected={activeTab === 'inventory'}
        class="btn {activeTab === 'inventory' ? 'btn-primary' : 'btn-secondary'}"
        onclick={() => { activeTab = 'inventory' }}
      >
        1. Legacy Inventory
      </button>
      <button
        type="button"
        role="tab"
        aria-selected={activeTab === 'import'}
        class="btn {activeTab === 'import' ? 'btn-primary' : 'btn-secondary'}"
        onclick={() => { activeTab = 'import' }}
      >
        2. Import Legacy History
      </button>
      <button
        type="button"
        role="tab"
        aria-selected={activeTab === 'settings'}
        class="btn {activeTab === 'settings' ? 'btn-primary' : 'btn-secondary'}"
        onclick={() => { activeTab = 'settings' }}
      >
        3. Production Jobs &amp; Review
      </button>
      <button
        type="button"
        role="tab"
        aria-selected={activeTab === 'validation'}
        class="btn {activeTab === 'validation' ? 'btn-primary' : 'btn-secondary'}"
        onclick={() => { activeTab = 'validation' }}
      >
        4. Validate &amp; Unlock
      </button>
      <button
        type="button"
        role="tab"
        aria-selected={activeTab === 'cutover'}
        class="btn {activeTab === 'cutover' ? 'btn-primary' : 'btn-secondary'}"
        onclick={() => { activeTab = 'cutover'; loadCutoverSummary(activeSession.id) }}
      >
        5. Cutover &amp; Complete
      </button>
    </div>

    {#if activeTab === 'cutover'}
      <CutoverStep
        session={activeSession}
        cutover={cutoverSummary}
        loading={cutoverLoading}
        {busy}
        unmetGates={cutoverUnmetGates}
        onRefreshCutover={loadCutoverSummary}
        onComplete={handleCompleteSession}
        onBack={() => { activeTab = 'validation' }}
      />
    {:else if activeTab === 'import'}
      <ImportStep
        session={activeSession}
        {busy}
        importResult={lastImportResult}
        onImport={handleImport}
        onRefresh={handleRefresh}
        onBack={() => { activeTab = 'inventory' }}
      />
    {:else if activeTab === 'validation'}
      <ValidationStep
        session={activeSession}
        {busy}
        unmetGates={unlockUnmetGates}
        onValidate={handleValidateSchedule}
        onUnlock={handleUnlockSchedule}
        onBack={() => { activeTab = 'settings' }}
      />
    {:else if activeTab === 'settings'}
      <SettingsReviewStep
        session={activeSession}
        {busy}
        conflicts={reconstructConflicts}
        onReconstruct={handleReconstruct}
        onResolveReview={handleResolveReview}
        onBack={() => { activeTab = 'inventory' }}
      />
    {:else}
      <InventoryStep
        session={activeSession}
        {busy}
        {verifying}
        {verifyProgress}
        onRefresh={handleRefresh}
        onCancel={handleCancel}
        onVerify={handleVerify}
        onBack={() => { activeSession = null; activeTab = 'inventory'; lastImportResult = null; reconstructConflicts = []; cutoverSummary = null; cutoverUnmetGates = []; verifyProgress = null; verifying = false; errorMsg = '' }}
      />
    {/if}
  {:else}
    <DiscoveryStep
      {detectResult}
      {sessions}
      {busy}
      onDiscoverAuto={handleDiscoverAuto}
      onDiscoverManual={handleDiscoverManual}
      onResumeSession={handleResumeSession}
    />
  {/if}
</div>
