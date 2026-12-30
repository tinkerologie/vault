<script>
  import { onMount, tick } from 'svelte'
  import PasswordInput from '../components/PasswordInput.svelte'
  import { api, isReplicaMode } from '../lib/api.js'
  import { onWsMessage } from '../lib/ws.svelte.js'
  import { getLiveMode } from '../lib/runtime-config.js'
  import { formatDate, describeSchedule, formatBytes, relTime } from '../lib/utils.js'
  import Modal from '../components/Modal.svelte'
  import Toast from '../components/Toast.svelte'
  import Spinner from '../components/Spinner.svelte'
  import EmptyState from '../components/EmptyState.svelte'
  import LoadError from '../components/LoadError.svelte'
  import ScheduleBuilder from '../components/ScheduleBuilder.svelte'
  import ConfirmDialog from '../components/ConfirmDialog.svelte'
  import Tooltip from '../components/Tooltip.svelte'
  import InlineSpinner from '../components/InlineSpinner.svelte'
  import { ICONS, ITEM_TYPE_ICONS, PAGE_ICONS } from '../lib/icons.js'
  import { guardUnload, isDirty, snapshot } from '../lib/unsaved.js'
  import { supports } from '../lib/supports.js'
  import { onBeforeLeave } from '../lib/router.svelte.js'

  let loading = $state(true)
  let sources = $state([])
  // A failed load must never read as "no targets" (#681).
  let loadError = $state('')
  let showModal = $state(false)
  let editing = $state(null)
  let testing = $state(null)
  let testResult = $state(null)
  let syncing = $state(null)
  let toast = $state({ message: '', type: 'info', key: 0 })
  let confirmDelete = $state({ show: false, id: 0, name: '' })
  let deletingSource = $state(false)
  let expandedSource = $state(null)
  let replicatedJobs = $state([])
  let loadingJobs = $state(false)
  let jobsError = $state('')

  // Where synced backups are stored (#1040). Null until the list has loaded.
  let destinations = $state(null)
  let destinationsError = $state('')
  const writableDestinations = $derived((destinations || []).filter(d => !d.read_only && !d.migration_source && supports(d, 'replication')))

  function destinationLabel(src) {
    if (!src.storage_dest_id) return 'Chosen at the first sync'
    return destinations?.find(d => d.id === src.storage_dest_id)?.name || `Destination #${src.storage_dest_id}`
  }

  let modalTesting = $state(false)
  let modalTestResult = $state(null)
  const liveMode = getLiveMode()

  let form = $state(defaultForm())
  // Every way out of the dialog but Save asks before it drops an edit (#1062).
  let opened = snapshot(null)
  let confirmDiscard = $state(false)
  const edited = () => showModal && isDirty(opened, form)
  function requestClose() {
    if (edited()) confirmDiscard = true
    else showModal = false
  }
  async function discardForm() {
    confirmDiscard = false
    await tick()
    showModal = false
  }
  // Another page, reached by a link, the palette or Back, asks too.
  let answerLeave = $state(null)
  function confirmLeave() {
    if (!edited()) return true
    return new Promise((resolve) => {
      answerLeave = (leave) => {
        answerLeave = null
        resolve(leave)
      }
    })
  }

  function defaultForm() {
    return {
      name: '',
      type: 'remote_vault',
      url: '',
      config: '{}',
      storage_dest_id: 0,
      schedule: '0 3 * * *',
      enabled: true,
    }
  }

  // Parsed config helper for cloud form bindings.
  let cloudConfig = $derived((() => {
    try { return JSON.parse(form.config || '{}') } catch { return {} }
  })())

  function updateCloudConfig(key, value) {
    const cfg = { ...cloudConfig }
    cfg[key] = value
    form.config = JSON.stringify(cfg)
  }

  // The API masks the key on every read, so this page never holds the real one.
  const KEY_MASK = '••••••••'
  const hasStoredKey = (src) => {
    try { return JSON.parse(src?.config || '{}').api_key === KEY_MASK } catch { return false }
  }
  // A blank key on edit means "keep the current key"; the server resolves it.
  const typedKey = $derived(cloudConfig.api_key && cloudConfig.api_key !== KEY_MASK ? cloudConfig.api_key : '')

  function showToast(message, type = 'info') {
    toast = { message, type, key: toast.key + 1 }
  }

  async function loadDestinations() {
    try {
      destinations = (await api.listStorage()) || []
      destinationsError = ''
    } catch (e) {
      destinationsError = e.message || 'Request failed'
    }
  }

  onMount(() => {
    loadData()
    loadDestinations()
    const stopUnloadGuard = guardUnload(edited)
    const stopLeaveGuard = onBeforeLeave(confirmLeave)
    // Subscribe to WS events – refresh when syncs complete
    const unsub = onWsMessage((msg) => {
      if (msg.type === 'replication_sync_completed' || msg.type === 'replication_sync_failed') {
        loadData(true)
      }
    })
    const pollTimer = liveMode === 'poll' ? setInterval(() => { loadData(true) }, 10000) : null
    return () => {
      unsub()
      stopUnloadGuard()
      stopLeaveGuard()
      if (pollTimer) clearInterval(pollTimer)
    }
  })

  // background=true refreshes in place (10s poll, WS sync events) without
  // swapping the list for the spinner – the swap caused a visible flicker on
  // every poll tick (#135). A failed background refresh also stays quiet
  // instead of raising a toast every tick.
  async function loadData(background = false) {
    if (!background) loading = true
    try {
      const srcs = await api.listReplicationSources()
      sources = srcs || []
      loadError = ''
      // An open Jobs view follows the sync that just ended (#1040).
      if (background && expandedSource !== null) void loadJobs(expandedSource, true)
    } catch (e) {
      // A background refresh keeps the list it already has; with nothing
      // loaded yet the error replaces the empty state.
      if (!background || sources.length === 0) loadError = e.message || 'Request failed'
    } finally {
      loading = false
    }
  }

  async function testModalConnection() {
    if (!form.url) {
      modalTestResult = { success: false, error: 'Enter a URL first' }
      return
    }
    // The stored key can be tested against its own URL only; the server never
    // sends it anywhere else.
    const useStoredKey = !typedKey && editing && hasStoredKey(editing) && form.url === editing.url
    if (!typedKey && !useStoredKey) {
      modalTestResult = { success: false, error: 'Enter an API key – it is required to connect to the remote Vault server' }
      return
    }
    modalTesting = true
    modalTestResult = null
    try {
      const result = useStoredKey
        ? await api.testReplicationSource(editing.id)
        : await api.testReplicationURL(form.url, typedKey)
      modalTestResult = {
        success: true,
        version: result.version,
        warning: result.warning,
        message: result.message,
      }
    } catch (e) {
      modalTestResult = { success: false, error: e.message }
    } finally {
      modalTesting = false
    }
  }

  function openCreate() {
    editing = null
    form = { ...defaultForm(), storage_dest_id: writableDestinations[0]?.id ?? 0 }
    if (destinations === null) loadDestinations().then(() => {
      if (editing || form.storage_dest_id) return
      const untouched = !edited()
      form.storage_dest_id = writableDestinations[0]?.id ?? 0
      if (untouched) opened = snapshot(form)
    })
    opened = snapshot(form)
    modalTestResult = null
    showModal = true
  }

  function openEdit(src) {
    editing = src
    form = {
      name: src.name,
      type: src.type || 'remote_vault',
      url: src.url || '',
      config: src.config || '{}',
      storage_dest_id: src.storage_dest_id,
      schedule: src.schedule || '0 3 * * *',
      enabled: src.enabled,
    }
    opened = snapshot(form)
    modalTestResult = null
    showModal = true
  }

  let scheduleError = $state('')

  async function saveSource() {
    if (scheduleError) {
      showToast(scheduleError, 'error')
      return
    }
    try {
      const payload = { ...form }
      if (editing) {
        await api.updateReplicationSource(editing.id, payload)
        showToast('Target updated', 'success')
      } else {
        await api.createReplicationSource(payload)
        showToast('Target created', 'success')
      }
      showModal = false
      await loadData()
    } catch (e) {
      showToast(e.message, 'error')
    }
  }

  async function deleteSource() {
    const { id } = confirmDelete
    deletingSource = true
    try {
      await api.deleteReplicationSource(id)
      confirmDelete = { show: false, id: 0, name: '' }
      showToast('Target deleted', 'success')
      if (expandedSource === id) expandedSource = null
      await loadData()
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      deletingSource = false
    }
  }

  async function testConnection(id) {
    testing = id
    testResult = null
    try {
      await api.testReplicationSource(id)
      testResult = { id, success: true }
      showToast('Connection successful', 'success')
    } catch (e) {
      testResult = { id, success: false, error: e.message }
      showToast(e.message, 'error')
    } finally {
      testing = null
    }
  }

  async function syncNow(id) {
    syncing = id
    try {
      await api.syncReplicationSource(id)
      showToast('Sync started', 'success')
    } catch (e) {
      showToast(e.message, 'error')
    } finally {
      syncing = null
    }
  }

  async function toggleExpand(id) {
    if (expandedSource === id) {
      expandedSource = null
      return
    }
    expandedSource = id
    await loadJobs(id)
  }

  async function loadJobs(id, background = false) {
    if (!background) {
      loadingJobs = true
      replicatedJobs = []
      jobsError = ''
    }
    try {
      const list = (await api.listReplicatedJobs(id)) || []
      if (expandedSource !== id) return
      replicatedJobs = list
      jobsError = ''
    } catch (e) {
      if (expandedSource === id) jobsError = e.message || 'Request failed'
    } finally {
      if (expandedSource === id) loadingJobs = false
    }
  }

  const typeIcons = {
    remote_vault: PAGE_ICONS['/replication'],
  }

  const typeColors = {
    remote_vault: 'text-vault-text',
  }

  function statusBadge(src) {
    if (!src.enabled) return { label: 'Disabled', cls: 'bg-surface-3 text-text-muted' }
    if (src.last_sync_status === 'success') {
      // A successful sync that transferred nothing new means the replica is
      // already current — say so explicitly rather than an ambiguous "Synced".
      return (src.last_sync_restore_points || 0) > 0
        ? { label: 'Synced', cls: 'bg-success/10 text-success' }
        : { label: 'Up to date', cls: 'bg-success/10 text-success' }
    }
    if (src.last_sync_status === 'error' || src.last_sync_status === 'failed') return { label: 'Failed', cls: 'bg-danger/10 text-danger' }
    if (src.last_sync_status === 'partial') return { label: 'Partial', cls: 'bg-warning/10 text-warning' }
    if (src.last_sync_status === 'running') return { label: 'Syncing', cls: 'bg-warning/10 text-warning' }
    return { label: 'Pending', cls: 'bg-surface-3 text-text-muted' }
  }

  // Human summary of the most recent sync, so a connected-but-idle target reads
  // clearly instead of looking like it "doesn't do much" (#287).
  function syncSummary(src) {
    if (src.last_sync_status === 'running') return 'Sync in progress…'
    if (!src.last_sync_at || !src.last_sync_status) return 'No sync has run yet.'
    if (src.last_sync_status === 'success' && (src.last_sync_restore_points || 0) === 0) {
      return 'Up to date — nothing new to replicate.'
    }
    const jobs = src.last_sync_jobs_synced || 0
    const rps = src.last_sync_restore_points || 0
    const parts = [
      `${jobs} job${jobs === 1 ? '' : 's'} synced`,
      `${rps} new restore point${rps === 1 ? '' : 's'}`,
    ]
    if (src.last_sync_bytes != null) parts.push(formatBytes(src.last_sync_bytes))
    if ((src.last_sync_jobs_failed || 0) > 0) parts.push(`${src.last_sync_jobs_failed} job(s) failed`)
    return parts.join(' · ')
  }
</script>

<Toast message={toast.message} type={toast.type} key={toast.key} />

<div>
  <div class="flex items-center justify-between mb-6">
    <div>
      <h1 class="text-2xl font-bold text-text">Replication</h1>
      <p class="text-sm text-text-muted mt-1">Pull backups from remote Vault servers for disaster recovery</p>
    </div>
    {#if sources.length > 0 && !loadError && !isReplicaMode()}
      <button onclick={openCreate} class="btn btn-primary flex items-center gap-2">
        <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.plus}/></svg>
        Add Target
      </button>
    {/if}
  </div>

  {#if isReplicaMode()}
    <div class="flex items-center gap-2.5 bg-surface-3 border border-border rounded-xl px-4 py-2.5 mb-4 text-sm text-text-muted">
      <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.lock}/></svg>
      <span>Read-only replica — write actions are disabled on this instance.</span>
    </div>
  {/if}

  {#if loading}
    <Spinner text="Loading replication targets..." />
  {:else if loadError}
    <LoadError title="Couldn't load replication targets" message={loadError} onretry={() => loadData()} />
  {:else if sources.length === 0}
    <EmptyState title="No replication targets" description="Add a remote Vault server to replicate backups for disaster recovery." actionLabel={isReplicaMode() ? null : "Add Target"} onaction={isReplicaMode() ? null : () => openCreate()}>
      {#snippet iconSlot()}
        <svg aria-hidden="true" class="w-12 h-12 text-text-dim" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ICONS.refresh}/></svg>
      {/snippet}
    </EmptyState>
  {:else}
    <div class="space-y-4">
      {#each sources as src (src.id)}
        {@const badge = statusBadge(src)}
        <div class="bg-surface-2 border border-border rounded-xl overflow-hidden hover:border-vault/30 hover:shadow-sm transition-all">
          <div class="p-5">
            <div class="flex items-start justify-between gap-3">
              <div class="flex items-center gap-3 min-w-0">
                <div class="w-10 h-10 rounded-lg bg-surface-3 flex items-center justify-center shrink-0">
                  <svg aria-hidden="true" class="w-5 h-5 {typeColors[src.type] || 'text-vault'}" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d="{typeIcons[src.type] || typeIcons.remote_vault}"/></svg>
                </div>
                <div class="min-w-0">
                  <h2 class="font-semibold text-text break-words">{src.name}</h2>
                  <p class="text-xs text-text-dim mt-0.5 font-mono break-all">{src.url}</p>
                </div>
              </div>
              <span class="shrink-0 text-xs font-medium px-2.5 py-1 rounded-full {badge.cls}">{badge.label}</span>
            </div>

            <div class="mt-4 grid grid-cols-2 sm:grid-cols-4 gap-3 text-sm">
              <div>
                <span class="text-text-dim text-xs">Storage Destination</span>
                <p class="text-text font-medium break-words">{destinationLabel(src)}</p>
              </div>
              <div>
                <span class="text-text-dim text-xs">Schedule</span>
                <p class="text-text font-medium">{describeSchedule(src.schedule)}</p>
              </div>
              <div>
                <span class="text-text-dim text-xs">Last Sync</span>
                {#if src.last_sync_at}
                  <p class="text-text font-medium tabular-nums" title={formatDate(src.last_sync_at)}>{relTime(src.last_sync_at)}</p>
                {:else}
                  <p class="text-text font-medium">Never</p>
                {/if}
              </div>
              <div>
                <span class="text-text-dim text-xs">Created</span>
                <p class="text-text font-medium">{formatDate(src.created_at)}</p>
              </div>
            </div>

            <p class="mt-3 text-xs text-text-muted">{syncSummary(src)}</p>
            {#if src.last_sync_success_at}
              <p class="text-xs text-text-dim mt-0.5">Last successful sync: {formatDate(src.last_sync_success_at)}</p>
            {/if}

            {#if (src.last_sync_status === 'error' || src.last_sync_status === 'failed' || src.last_sync_status === 'partial') && src.last_sync_error}
              <div class="mt-3 p-2 bg-danger/5 border border-danger/20 rounded-lg text-xs text-danger">
                {src.last_sync_error}
              </div>
            {/if}

            <div class="flex flex-wrap items-center gap-2 mt-4 pt-4 border-t border-border">
              {#if !isReplicaMode()}
              <button onclick={() => syncNow(src.id)} disabled={syncing === src.id}
                class="px-3 py-1.5 bg-vault/10 hover:bg-vault/20 text-vault-text text-xs font-medium rounded-lg transition-colors disabled:opacity-50 flex items-center gap-1.5">
                {#if syncing === src.id}
                  <InlineSpinner size="xs" />
                  Syncing...
                {:else}
                  <svg aria-hidden="true" class="w-3 h-3" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.refresh}/></svg>
                  Sync Now
                {/if}
              </button>
              {/if}
              <button onclick={() => testConnection(src.id)} disabled={testing === src.id}
                class="px-3 py-1.5 text-xs font-medium rounded-lg transition-colors disabled:opacity-50 flex items-center gap-1.5
                  {testResult?.id === src.id ? (testResult.success ? 'bg-success/20 text-success' : 'bg-danger/20 text-danger') : 'bg-surface-3 hover:bg-surface-4 text-text'}">
                {#if testing === src.id}
                  <InlineSpinner size="xs" />
                  Testing...
                {:else if testResult?.id === src.id}
                  {#if testResult.success}<svg aria-hidden="true" class="w-3 h-3 inline-block" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="3" d={ICONS.check}/></svg> Connected{:else}<svg aria-hidden="true" class="w-3 h-3 inline-block" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.close}/></svg> Failed{/if}
                {:else}
                  <svg aria-hidden="true" class="w-3 h-3" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.bolt}/></svg>
                  Test
                {/if}
              </button>
              <div class="ml-auto flex items-center gap-2">
                <button onclick={() => toggleExpand(src.id)}
                  aria-expanded={expandedSource === src.id} aria-controls={expandedSource === src.id ? `repl-jobs-${src.id}` : undefined} aria-label="Jobs: {src.name}"
                  class="px-3 py-1.5 bg-surface-3 hover:bg-surface-4 text-text text-xs font-medium rounded-lg transition-colors flex items-center gap-1.5">
                  <svg aria-hidden="true" class="w-3 h-3 transition-transform {expandedSource === src.id ? 'rotate-180' : ''}" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronDown}/></svg>
                  Jobs
                </button>
                {#if !isReplicaMode()}
                <button onclick={() => openEdit(src)}
                  class="px-3 py-1.5 bg-surface-3 hover:bg-surface-4 text-text text-xs font-medium rounded-lg transition-colors"
                  aria-label="Edit: {src.name}">
                  Edit
                </button>
                <button onclick={() => confirmDelete = { show: true, id: src.id, name: src.name }}
                  class="px-3 py-1.5 bg-danger/10 hover:bg-danger/20 text-danger text-xs font-medium rounded-lg transition-colors"
                  aria-label="Delete: {src.name}">
                  Delete
                </button>
                {/if}
              </div>
            </div>
          </div>

          {#if expandedSource === src.id}
            <div id="repl-jobs-{src.id}" class="border-t border-border bg-surface px-5 py-4">
              {#if loadingJobs}
                <div class="flex items-center gap-2 text-sm text-text-muted">
                  <InlineSpinner size="sm" />
                  Loading replicated jobs...
                </div>
              {:else if jobsError}
                <LoadError compact title="Couldn't load the replicated jobs" message={jobsError} onretry={() => loadJobs(src.id)} />
              {:else if replicatedJobs.length === 0}
                <p class="text-sm text-text-muted">No jobs replicated yet. Run a sync to pull jobs from the remote server.</p>
              {:else}
                <div class="space-y-2">
                  <h3 class="text-xs font-semibold text-text-dim uppercase tracking-wider">Replicated Jobs ({replicatedJobs.length})</h3>
                  {#each replicatedJobs as job (job.name)}
                    <div class="flex items-center justify-between py-2 px-3 bg-surface-2 rounded-lg">
                      <div class="flex items-center gap-2">
                        <svg aria-hidden="true" class="w-4 h-4 text-text-muted" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                          {#if job.backup_type === 'container'}
                            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ITEM_TYPE_ICONS.container}/>
                          {:else if job.backup_type === 'vm'}
                            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ITEM_TYPE_ICONS.vm}/>
                          {:else}
                            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ICONS.folder}/>
                          {/if}
                        </svg>
                        <span class="text-sm font-medium text-text">{job.name}</span>
                      </div>
                      <span class="text-xs text-text-muted">{job.backup_type}</span>
                    </div>
                  {/each}
                </div>
              {/if}
            </div>
          {/if}
        </div>
      {/each}
    </div>
  {/if}
</div>

<!-- Create/Edit Modal -->
<Modal show={showModal} title={editing ? 'Edit Replication Target' : 'Add Replication Target'} onclose={requestClose}>
    <form onsubmit={(e) => { e.preventDefault(); saveSource() }} class="space-y-4">
      <div>
        <label for="repl-name" class="block text-sm font-medium text-text mb-1">Name</label>
        <input id="repl-name" type="text" required bind:value={form.name} placeholder="e.g. Production Server"
          class="w-full px-3 py-2 bg-surface-3 border border-border rounded-lg text-text text-sm placeholder:text-text-muted focus:outline-none focus:ring-2 focus:ring-vault/50 focus:border-vault max-lg:min-h-11" />
      </div>

      <!-- Remote Vault Fields -->
        <div>
          <label for="repl-url" class="block text-sm font-medium text-text mb-1">Remote Vault URL</label>
          <input id="repl-url" type="url" required bind:value={form.url} placeholder="http://192.168.1.100:24085"
            class="w-full px-3 py-2 bg-surface-3 border border-border rounded-lg text-text text-sm placeholder:text-text-muted focus:outline-none focus:ring-2 focus:ring-vault/50 focus:border-vault max-lg:min-h-11" />
          <p class="text-xs text-text-dim mt-1">The base URL of the remote Vault server (include port). Only jobs created on that server are synced; jobs it replicated from other servers are skipped.</p>
          {#if form.url?.trim().toLowerCase().startsWith('http://')}
            <p class="text-xs text-warning mt-1" role="note">Plain HTTP: the API key and backup data can be read on the network. Use it only on a network you trust, or use https://.</p>
          {/if}
        </div>

        <div>
          <label for="repl-apikey" class="block text-sm font-medium text-text mb-1">
            Remote Vault API Key
            {#if editing}
              <span class="text-text-dim font-normal ml-1">— leave blank to keep current</span>
            {:else}
              <span class="text-danger ml-1" aria-hidden="true">*</span>
            {/if}
          </label>
          {#if editing?.credentials_locked}
            <p class="text-xs text-danger mb-1" role="alert">This server's vault.key can't open the stored key. Enter it again, or restore the original vault.key.</p>
          {/if}
          <PasswordInput id="repl-apikey" required={!editing} value={typedKey} oninput={(e) => updateCloudConfig('api_key', e.target.value)} placeholder={editing ? 'Leave blank to keep the current key' : "Enter the remote server's API key"}
            toggleLabel="Show key"
            class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-text text-sm placeholder:text-text-muted focus:outline-none focus:ring-2 focus:ring-vault/50 focus:border-vault" />
          <div class="mt-2 p-2.5 bg-warning/5 border border-warning/20 rounded-lg flex items-start gap-2">
            <svg aria-hidden="true" class="w-3.5 h-3.5 text-warning mt-0.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg>
            <p class="text-xs text-text-muted">An API key is required to authenticate with the remote Vault server. Generate one on the remote server under <strong class="text-text">Settings → API Access</strong>, then paste it here.</p>
          </div>
        </div>

        <!-- Test Connection -->
        <div class="flex items-center gap-3">
          <button type="button" onclick={testModalConnection} disabled={modalTesting || !form.url}
            class="px-3 py-1.5 bg-surface-3 hover:bg-surface-4 text-text text-xs font-medium rounded-lg transition-colors disabled:opacity-50 flex items-center gap-1.5">
            {#if modalTesting}
              <InlineSpinner size="xs" />
              Testing...
            {:else}
              <svg aria-hidden="true" class="w-3 h-3" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.bolt}/></svg>
              Test Connection
            {/if}
          </button>
          {#if modalTestResult}
            <span class="text-xs {modalTestResult.success ? (modalTestResult.warning ? 'text-warning' : 'text-success') : 'text-danger'}">
              {#if modalTestResult.success && modalTestResult.warning}
                <svg aria-hidden="true" class="w-3 h-3 inline-block" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg> {modalTestResult.message || (modalTestResult.version ? `Connected (v${modalTestResult.version})` : 'Connection validated')} – {modalTestResult.warning}
              {:else if modalTestResult.success}
                <svg aria-hidden="true" class="w-3 h-3 inline-block" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="3" d={ICONS.check}/></svg> {modalTestResult.message || (modalTestResult.version ? `Connected (v${modalTestResult.version})` : 'Connection validated')}
              {:else}
                <svg aria-hidden="true" class="w-3 h-3 inline-block" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.close}/></svg> {modalTestResult.error}
              {/if}
            </span>
          {/if}
        </div>

      <div>
        <label for="repl-dest" class="block text-sm font-medium text-text mb-1">Storage Destination</label>
        <select id="repl-dest" bind:value={form.storage_dest_id} aria-describedby="repl-dest-help"
          class="w-full px-3 py-2 bg-surface-3 border border-border rounded-lg text-text text-sm focus:outline-none focus:ring-2 focus:ring-vault/50 focus:border-vault max-lg:min-h-11">
          {#if !form.storage_dest_id}<option value={0}>Chosen at the first sync</option>{/if}
          {#if form.storage_dest_id && !writableDestinations.some(d => d.id === form.storage_dest_id)}
            <option value={form.storage_dest_id}>{destinationLabel(form)}</option>
          {/if}
          {#each writableDestinations as d (d.id)}<option value={d.id}>{d.name}</option>{/each}
        </select>
        <p id="repl-dest-help" class="text-xs text-text-dim mt-1">Synced backups are stored here, on this server. It cannot change while backups from this target are stored there.</p>
        {#if destinationsError}<p role="alert" class="text-xs text-danger mt-1">Couldn't load the Storage Destinations: {destinationsError}</p>
        {:else if destinations !== null && writableDestinations.length === 0}<p class="text-xs text-warning mt-1">Add a Storage Destination first. A sync needs one to store the backups.</p>{/if}
      </div>

      <div>
        <span class="block text-sm font-medium text-text mb-1">Sync Schedule <Tooltip label="Sync Schedule" text="Controls how frequently Vault pulls restore points from the remote Vault server." /></span>
        <ScheduleBuilder bind:value={form.schedule} onerror={(msg) => (scheduleError = msg)} />
      </div>

      <div class="flex items-center gap-2">
        <input id="repl-enabled" type="checkbox" bind:checked={form.enabled}
          class="w-4 h-4 rounded border-border text-vault-text focus:ring-vault/50" />
        <label for="repl-enabled" class="text-sm text-text">Enable scheduled syncing</label>
      </div>

      <div class="flex justify-end gap-3 pt-2">
        <button type="button" onclick={requestClose}
          class="px-4 py-2 bg-surface-3 hover:bg-surface-4 text-text text-sm font-medium rounded-lg transition-colors">
          Cancel
        </button>
        <button type="submit"
          class="btn btn-primary">
          {editing ? 'Update' : 'Add Target'}
        </button>
      </div>
    </form>
  </Modal>

<ConfirmDialog
  show={confirmDiscard || !!answerLeave}
  title="Discard changes?"
  message="Your changes to this replication target haven't been saved."
  confirmLabel="Discard"
  cancelLabel="Keep editing"
  onconfirm={() => (answerLeave ? answerLeave(true) : discardForm())}
  oncancel={() => { answerLeave?.(false); confirmDiscard = false }}
/>

<!-- Confirm Delete -->
<ConfirmDialog
  show={confirmDelete.show}
  title="Delete Replication Target"
  message="Are you sure you want to delete '{confirmDelete.name}'? Its replicated jobs and their Restore Points are removed from Vault. The backup files stay on the Storage Destination."
  confirmLabel="Delete"
  variant="danger"
  busy={deletingSource}
  busyLabel="Deleting…"
  onconfirm={deleteSource}
  oncancel={() => confirmDelete = { show: false, id: 0, name: '' }}
/>
