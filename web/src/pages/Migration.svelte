<script>
  import { onMount } from 'svelte'
  import { api } from '../lib/api.js'
  import { ICONS } from '../lib/icons.js'
  import Spinner from '../components/Spinner.svelte'
  import DiscoveryStep from '../components/migration/DiscoveryStep.svelte'
  import InventoryStep from '../components/migration/InventoryStep.svelte'

  let loading = $state(true)
  let busy = $state(false)
  let errorMsg = $state('')
  let detectResult = $state(null)
  let sessions = $state([])
  let activeSession = $state(null)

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

  async function handleDiscoverAuto() {
    busy = true
    errorMsg = ''
    try {
      activeSession = await api.discoverAppdataMigration({ mode: 'auto' })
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

  async function handleCancel(id) {
    try {
      await api.cancelAppdataMigrationOperation(id)
    } catch (err) {
      errorMsg = err?.message || 'Failed to cancel scan.'
    }
  }

  onMount(loadInitial)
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
    <InventoryStep
      session={activeSession}
      {busy}
      onRefresh={handleRefresh}
      onCancel={handleCancel}
      onBack={() => { activeSession = null; errorMsg = '' }}
    />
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
