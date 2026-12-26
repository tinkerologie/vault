<script>
  import { onMount } from 'svelte'
  import { SvelteSet } from 'svelte/reactivity'
  import { api, isReplicaMode } from '../lib/api.js'
  import { relTime, prettyAnomalySummary } from '../lib/utils.js'
  import { anomalyReason, anomalyFacts, detectorLabel } from '../lib/anomalyReason.js'
  import { copyText } from '../lib/clipboard.js'
  import { onWsMessage } from '../lib/ws.svelte.js'
  import SeverityBadge from '../components/SeverityBadge.svelte'
  import Toast from '../components/Toast.svelte'
  import Skeleton from '../components/Skeleton.svelte'
  import Tooltip from '../components/Tooltip.svelte'
  import LoadError from '../components/LoadError.svelte'
  import { getAnomalyEnabled, getFeatureFlagsLoaded } from '../lib/settings.svelte.js'
  import { readHashFilters, writeHashFilters } from '../lib/urlFilters.js'
  import { ICONS } from '../lib/icons.js'

  // --- Filter state ---
  // Filters live in the hash query (#693) so a reload, a shared link or Back
  // restores them. "All" is an empty value here, so it's spelled "all" in the
  // URL: otherwise it couldn't be told apart from the default.
  const ROUTE = '/anomalies'
  const FILTER_OPTIONS = {
    state: ['', 'open', 'acknowledged', 'resolved', 'expected'],
    severity: ['', 'critical', 'warning', 'info'],
    scope: ['', 'job', 'destination'],
    since: ['-7d', '-30d', '-90d', ''],
  }
  // Since defaults to all time: an open anomaly stays visible until it is
  // handled, however long ago it was last seen (#889).
  const FILTER_DEFAULTS = { state: 'open', severity: '', scope: '', since: '' }
  const toUrl = (value) => value || 'all'

  /** The filters in the current URL, with anything unknown at its default. */
  function urlFilters() {
    const params = readHashFilters(ROUTE)
    const out = { ...FILTER_DEFAULTS }
    if (!params) return out
    for (const key of Object.keys(FILTER_OPTIONS)) {
      const raw = params.get(key)
      if (raw === null) continue
      const value = raw === 'all' ? '' : raw
      if (FILTER_OPTIONS[key].includes(value)) out[key] = value
    }
    return out
  }

  const initialFilters = urlFilters()
  let filterState    = $state(initialFilters.state)
  let filterSeverity = $state(initialFilters.severity)
  let filterScope    = $state(initialFilters.scope)
  let filterSince    = $state(initialFilters.since)

  function writeFilters() {
    writeHashFilters(ROUTE,
      { state: toUrl(filterState), severity: toUrl(filterSeverity), scope: toUrl(filterScope), since: toUrl(filterSince) },
      { state: toUrl(FILTER_DEFAULTS.state), severity: 'all', scope: 'all', since: toUrl(FILTER_DEFAULTS.since) })
  }

  // A link to this page with other filters arrives as a hashchange while the
  // page is already showing.
  function applyUrlFilters() {
    if (readHashFilters(ROUTE) === null) return
    const next = urlFilters()
    if (next.state === filterState && next.severity === filterSeverity && next.scope === filterScope && next.since === filterSince) return
    filterState = next.state
    filterSeverity = next.severity
    filterScope = next.scope
    filterSince = next.since
    loadAnomalies(true)
  }

  // With detection off the page explains why instead of redirecting (#695).
  const detectionOff = $derived(getFeatureFlagsLoaded() && !getAnomalyEnabled())

  // Job and destination names for the Scope column (#694).
  /** @type {Record<string, Map<number, string>>} */
  let scopeNames = $state({ job: new Map(), destination: new Map() })
  async function loadScopeNames() {
    const [jobs, dests] = await Promise.all([
      Promise.resolve().then(() => api.listJobs()).catch(() => []),
      Promise.resolve().then(() => api.listStorage()).catch(() => []),
    ])
    scopeNames = {
      job: new Map((jobs || []).map((j) => [j.id, j.name])),
      destination: new Map((dests || []).map((d) => [d.id, d.name])),
    }
  }

  // --- Data state ---
  let anomalies  = $state([])
  let nextCursor = $state('')
  let loading    = $state(true)

  // Monotonic counter to discard out-of-order async responses.
  let listRequestId = 0
  let loadingMore = $state(false)
  let error      = $state('')

  // --- Bulk selection (SvelteSet is intrinsically reactive; mutate in-place) ---
  const selected = new SvelteSet()
  let bulkReason = $state('')
  let bulkWorking = $state(false)

  // --- Detail inline expansion ---
  /** @type {number|null} */
  let expandedId = $state(null)

  // --- Toast ---
  let toast = $state({ message: '', type: 'info', key: 0 })

  function showToast(message, type = 'info') {
    toast = { message, type, key: toast.key + 1 }
  }

  // --- Per-row ack in-flight ---
  let ackingId = $state(null)

  onMount(() => {
    loadAnomalies(true)
    loadScopeNames()
    window.addEventListener('hashchange', applyUrlFilters)
    const unsub = onWsMessage((msg) => {
      switch (msg.type) {
        case 'anomaly.raised':
        case 'anomaly.updated':
          // In-place upsert/remove – no refetch, no flicker.
          applyLiveAnomaly(msg.data)
          break
        case 'anomaly.bulk_resolved':
        case 'anomaly.bulk_acked':
          // Server-side bulk change: refetch but DON'T clear the list first
          // (replace the array only once new data arrives).
          refetchInPlace()
          break
      }
    })
    return () => {
      unsub()
      window.removeEventListener('hashchange', applyUrlFilters)
    }
  })

  /** Would the server list this anomaly under the current filters? */
  function matchesFilters(anomaly) {
    const sinceDays = Math.abs(parseInt(filterSince, 10)) // '-7d' is the last 7 days
    return (!filterState || anomaly.state === filterState)
      && (!filterSeverity || anomaly.severity === filterSeverity)
      && (!filterScope || anomaly.scope_kind === filterScope)
      && (!sinceDays || Date.parse(anomaly.last_seen_at) >= Date.now() - sinceDays * 86400000)
  }

  /** Apply a single live anomaly event to the current list in place. */
  function applyLiveAnomaly(anomaly) {
    if (!anomaly) return
    const idx = anomalies.findIndex(a => a.id === anomaly.id)
    if (!matchesFilters(anomaly)) {
      // No longer matches the active filters – remove if present.
      if (idx >= 0) anomalies = anomalies.filter(a => a.id !== anomaly.id)
      selected.delete(anomaly.id)
      return
    }
    // Matches the filter: upsert by id.
    if (idx >= 0) {
      anomalies = anomalies.map(a => (a.id === anomaly.id ? anomaly : a))
    } else {
      anomalies = [anomaly, ...anomalies]
    }
  }

  /** Refetch the first page from the current filters and swap the list once
   *  fresh data arrives, avoiding any flash-to-empty. */
  async function refetchInPlace() {
    const reqId = ++listRequestId
    try {
      const res = await api.listAnomalies(buildFilter(undefined))
      if (reqId !== listRequestId) return // stale response – discard
      anomalies = res?.anomalies ?? []
      nextCursor = res?.next_cursor ?? ''
      // Drop selections that no longer exist.
      const ids = new Set(anomalies.map(a => a.id))
      for (const id of [...selected]) if (!ids.has(id)) selected.delete(id)
    } catch {
      // Keep the current list on transient failure.
    }
  }

  function buildFilter(cursor) {
    return {
      // The API lists only open anomalies unless a state is named (#1028).
      state: filterState || 'all',
      severity: filterSeverity || undefined,
      scope_kind: filterScope || undefined,
      since: filterSince || undefined,
      limit: 50,
      // Page in id order from the first page on, so "Load more" never skips
      // or repeats a row.
      order: 'id',
      cursor: cursor || undefined,
    }
  }

  async function loadAnomalies(reset = false) {
    const reqId = ++listRequestId
    if (reset) {
      loading = true
      anomalies = []
      nextCursor = ''
      clearSelected()
    } else {
      loadingMore = true
    }
    error = ''
    try {
      const res = await api.listAnomalies(buildFilter(reset ? undefined : nextCursor))
      if (reqId !== listRequestId) return // stale response – discard
      const rows = res?.anomalies ?? []
      if (reset) {
        anomalies = rows
      } else {
        // A live update can already have added an older row this page returns.
        const shown = new Set(anomalies.map(a => a.id))
        anomalies = [...anomalies, ...rows.filter(a => !shown.has(a.id))]
      }
      nextCursor = res?.next_cursor ?? ''
    } catch (e) {
      if (reqId !== listRequestId) return
      error = e.message || 'Failed to load anomalies'
    } finally {
      if (reqId === listRequestId) {
        loading = false
        loadingMore = false
      }
    }
  }

  // Auto-apply: reload the first page immediately when any filter changes.
  // Wired to each <select>'s onchange so filters apply without a manual click.
  function onFilterChange() {
    writeFilters()
    loadAnomalies(true)
  }

  // --- Selection helpers (mutate in-place) ---
  function clearSelected() {
    selected.clear()
  }

  function toggleSelect(id) {
    if (selected.has(id)) selected.delete(id)
    else selected.add(id)
  }

  let allSelected = $derived(anomalies.length > 0 && selected.size === anomalies.length)

  function toggleSelectAll() {
    if (allSelected) {
      selected.clear()
    } else {
      selected.clear()
      for (const a of anomalies) selected.add(a.id)
    }
  }

  // --- Single-row ack ---
  async function ackRow(anomaly, action) {
    ackingId = anomaly.id
    try {
      const updated = await api.ackAnomaly(anomaly.id, action, '', 'user')
      // The row stays, with its new state, when the State filter includes it.
      applyLiveAnomaly({ ...anomaly, state: action === 'dismiss' ? 'acknowledged' : 'expected', ...updated })
      selected.delete(anomaly.id)
      showToast(`Anomaly ${action === 'dismiss' ? 'dismissed' : 'marked as expected'}`, 'success')
    } catch (e) {
      showToast(e.message || 'Failed to acknowledge', 'error')
    } finally {
      ackingId = null
    }
  }

  // --- Bulk ack ---
  async function bulkAck(action) {
    if (selected.size === 0) return
    bulkWorking = true
    try {
      const ids = [...selected]
      const res = await api.bulkAckAnomalies(ids, action, bulkReason, 'user')
      showToast(`${res?.acknowledged ?? ids.length} acknowledged, ${res?.skipped ?? 0} skipped`, 'success')
      selected.clear()
      bulkReason = ''
      await loadAnomalies(true)
    } catch (e) {
      showToast(e.message || 'Bulk ack failed', 'error')
    } finally {
      bulkWorking = false
    }
  }

  // --- Detail helpers ---
  function toggleDetail(id) {
    expandedId = expandedId === id ? null : id
  }

  // The raw details stay available for bug reports, unchanged (#921).
  async function copyRawDetails(anomaly) {
    const ok = await copyText(anomaly.details)
    showToast(ok ? 'Raw details copied' : "Couldn't copy the raw details", ok ? 'success' : 'error')
  }

  // One wording for the legend, the bulk-bar tooltip and the row titles (#921).
  const ACTIONS_LEGEND = "Dismiss clears this alert once. Mark expected teaches Vault this level is normal, so similar runs aren't flagged."

  // --- Display helpers ---
  const stateLabel = {
    open:         'Open',
    resolved:     'Resolved',
    acknowledged: 'Acknowledged',
    expected:     'Expected',
  }

  function stateBadgeClass(state) {
    // Neutral: severity already carries the urgency, so Open isn't red on every row (#884).
    if (state === 'open') return 'bg-surface-4 text-text'
    if (state === 'resolved') return 'bg-success/10 text-success'
    if (state === 'acknowledged') return 'bg-warning/10 text-warning'
    return 'bg-surface-4 text-text-muted'
  }

  function scopeLabel(a) {
    if (a.scope_kind === 'job') return scopeNames.job.get(a.scope_id) || `Job #${a.scope_id}`
    if (a.scope_kind === 'destination') return scopeNames.destination.get(a.scope_id) || `Destination #${a.scope_id}`
    return a.scope_kind || '–'
  }

  function scopeHref(a) {
    if (a.scope_kind === 'job') return '#/jobs'
    if (a.scope_kind === 'destination') return '#/storage'
    return ''
  }

  // Names a row action after its anomaly ("Dismiss: Backup size spike (Job #3)")
  // so a screen reader doesn't hear the same "Dismiss" on every row (#608).
  function rowName(a) {
    return `${prettyAnomalySummary(a.summary)} (${scopeLabel(a)})`
  }
</script>

<Toast message={toast.message} type={toast.type} key={toast.key} />

{#snippet scopeCell(a)}
  {#if scopeHref(a)}
    <a href={scopeHref(a)} class="inline-flex items-center min-h-6 text-vault-text hover:underline">{scopeLabel(a)}</a>
  {:else}
    {scopeLabel(a)}
  {/if}
{/snippet}

<div>
  <div class="mb-6">
    <h1 class="text-2xl font-bold text-text">Anomalies</h1>
    <p class="text-sm text-text-muted mt-1">Detected deviations from expected backup behaviour</p>
  </div>

  {#if isReplicaMode()}
    <div class="flex items-center gap-2.5 bg-surface-3 border border-border rounded-xl px-4 py-2.5 mb-4 text-sm text-text-muted">
      <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.lock}/></svg>
      <span>Read-only replica — write actions are disabled on this instance.</span>
    </div>
  {/if}

  {#if detectionOff}
    <div class="bg-surface-2 border border-border rounded-xl px-5 py-10 text-center">
      <h2 class="text-base font-semibold text-text">Anomaly detection is off</h2>
      <p class="text-sm text-text-muted mt-1 max-w-md mx-auto">Vault isn't checking backup runs for unusual size, duration or reliability, so no new anomalies are recorded.</p>
      <a href="#/settings/engine" class="inline-flex items-center mt-4 min-h-[36px] px-4 py-2 text-sm font-medium text-text bg-surface-3 border border-border hover:bg-surface-4 rounded-lg transition-colors">Turn it on in Settings</a>
    </div>
  {:else}
  <!-- Filters -->
  <div class="bg-surface-2 border border-border rounded-xl p-4 mb-6">
    <div class="flex flex-wrap gap-3 items-end">
      <div>
        <label for="filter-state" class="block text-xs font-medium text-text-muted mb-1">State</label>
        <select id="filter-state" bind:value={filterState} onchange={onFilterChange} class="px-3 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text max-lg:min-h-11">
          <option value="">All</option>
          <option value="open">Open</option>
          <option value="acknowledged">Acknowledged</option>
          <option value="resolved">Resolved</option>
          <option value="expected">Expected</option>
        </select>
      </div>
      <div>
        <label for="filter-severity" class="block text-xs font-medium text-text-muted mb-1">Severity</label>
        <select id="filter-severity" bind:value={filterSeverity} onchange={onFilterChange} class="px-3 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text max-lg:min-h-11">
          <option value="">All</option>
          <option value="critical">Critical</option>
          <option value="warning">Warning</option>
          <option value="info">Info</option>
        </select>
      </div>
      <div>
        <label for="filter-scope" class="block text-xs font-medium text-text-muted mb-1">Scope</label>
        <select id="filter-scope" bind:value={filterScope} onchange={onFilterChange} class="px-3 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text max-lg:min-h-11">
          <option value="">All</option>
          <option value="job">Job</option>
          <option value="destination">Destination</option>
        </select>
      </div>
      <div>
        <label for="filter-since" class="block text-xs font-medium text-text-muted mb-1">Since</label>
        <select id="filter-since" bind:value={filterSince} onchange={onFilterChange} class="px-3 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text max-lg:min-h-11">
          <option value="-7d">Last 7 days</option>
          <option value="-30d">Last 30 days</option>
          <option value="-90d">Last 90 days</option>
          <option value="">All time</option>
        </select>
      </div>
    </div>
  </div>

  <!-- Bulk action bar -->
  {#if selected.size > 0 && !isReplicaMode()}
    <div class="bg-surface-2 border border-border rounded-xl px-4 py-3 mb-4 flex flex-wrap items-center gap-3">
      <span class="text-sm font-medium text-text">{selected.size} selected</span>
      <div class="w-px h-5 bg-border"></div>
      <input
        type="text"
        bind:value={bulkReason}
        placeholder="Reason (optional)"
        class="px-3 py-1.5 bg-surface-3 border border-border rounded-lg text-sm text-text placeholder-text-muted flex-1 min-w-[160px] max-lg:min-h-11"
      />
      <button
        onclick={() => bulkAck('dismiss')}
        disabled={bulkWorking}
        class="flex items-center gap-1.5 px-3 py-1.5 text-xs font-medium text-warning hover:bg-warning/10 rounded-lg transition-colors disabled:opacity-40"
      >
        Dismiss all
      </button>
      <button
        onclick={() => bulkAck('mark_expected')}
        disabled={bulkWorking}
        class="flex items-center gap-1.5 px-3 py-1.5 text-xs font-medium text-info hover:bg-info/10 rounded-lg transition-colors disabled:opacity-40"
      >
        Mark expected
      </button>
      <Tooltip label="Mark expected" text={ACTIONS_LEGEND} />
      <button onclick={clearSelected} class="text-xs text-text-muted hover:text-text transition-colors">
        Clear
      </button>
    </div>
  {/if}

  <!-- Table -->
  {#if loading}
    <Skeleton variant="card" count={4} />

  {:else if error}
    <LoadError title="Couldn't load anomalies" message={error} onretry={() => loadAnomalies(true)} />

  {:else if anomalies.length === 0}
    <div class="bg-surface-2 border border-border rounded-xl px-5 py-12 text-center">
      <div class="w-12 h-12 rounded-full bg-success/10 flex items-center justify-center mx-auto mb-4">
        <svg aria-hidden="true" class="w-6 h-6 text-success" fill="none" viewBox="0 0 24 24" stroke="currentColor">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.check}/>
        </svg>
      </div>
      <p class="text-base font-semibold text-text">No anomalies found</p>
      <p class="text-sm text-text-muted mt-1">No anomalies match the current filters.</p>
    </div>

  {:else}
    {#if !isReplicaMode()}
      <!-- Says what the row actions do before any row is selected (#921). -->
      <p data-testid="anomaly-actions-legend" class="text-xs text-text-muted mb-2">
        <strong class="font-semibold text-text">Dismiss</strong> clears this alert once.
        <strong class="font-semibold text-text">Mark expected</strong> teaches Vault this level is normal, so similar runs aren't flagged.
      </p>
    {/if}
    <div class="bg-surface-2 border border-border rounded-xl overflow-hidden">
      <!-- Table header -->
      <div class="px-4 py-3 border-b border-border flex items-center gap-3 text-xs font-medium text-text-muted">
        {#if !isReplicaMode()}
        <!-- The label is the 24 px target (#891); the negative margin keeps the
             14 px box where it was. -->
        <label class="hit-target -m-[5px] shrink-0 cursor-pointer">
          <input
            type="checkbox"
            checked={allSelected}
            onchange={toggleSelectAll}
            class="accent-vault w-3.5 h-3.5 cursor-pointer"
            aria-label="Select all anomalies"
          />
        </label>
        {/if}
        <!-- Visual column labels only: each row below is a heading with its
             fields named inline, so screen readers don't need these. -->
        <span class="sm:w-20 shrink-0" aria-hidden="true">Severity</span>
        <span class="flex-1" aria-hidden="true">Summary</span>
        <span class="w-24 shrink-0 hidden sm:block" aria-hidden="true">Scope</span>
        <span class="w-20 shrink-0 hidden md:block" aria-hidden="true">State</span>
        <span class="w-24 shrink-0 hidden lg:block" aria-hidden="true">First seen</span>
        <span class="w-32 shrink-0 hidden sm:block" aria-hidden="true">Actions</span>
      </div>

      <div class="divide-y divide-border">
        {#each anomalies as anomaly (anomaly.id)}
          <div class="hover:bg-surface-3 transition-colors {selected.has(anomaly.id) ? 'bg-vault/5' : ''}">
            <!-- Below sm the actions wrap under the summary and the scope, state
                 and first-seen columns become a meta line, so the summary keeps
                 most of the row on a phone (#697). -->
            <div class="px-4 py-3 flex flex-wrap sm:flex-nowrap items-start gap-x-3 gap-y-2">
              <!-- Checkbox -->
              {#if !isReplicaMode()}
              <label class="hit-target -mx-[5px] -mb-[5px] -mt-[3px] shrink-0 cursor-pointer">
                <input
                  type="checkbox"
                  checked={selected.has(anomaly.id)}
                  onchange={() => toggleSelect(anomaly.id)}
                  onclick={(e) => e.stopPropagation()}
                  class="accent-vault w-3.5 h-3.5 cursor-pointer"
                  aria-label="Select anomaly {anomaly.id}"
                />
              </label>
              {/if}

              <!-- Severity: icon plus word, never colour alone (#884). Below sm
                   it moves to the meta line so the summary keeps its width. -->
              <div class="hidden sm:block sm:w-20 shrink-0">
                <span class="sr-only">Severity: </span><SeverityBadge severity={anomaly.severity} />
              </div>

              <!-- Summary + detector (click to expand inline). A heading per row
                   lets screen readers jump between anomalies (#608). role=heading
                   rather than <h2> so theme heading styles (Retro) don't restyle
                   the row. -->
              <div class="flex-1 min-w-0">
              <div role="heading" aria-level="2">
                <button
                  class="block w-full min-h-6 text-left"
                  onclick={() => toggleDetail(anomaly.id)}
                  aria-expanded={expandedId === anomaly.id}
                  aria-controls={expandedId === anomaly.id ? `anomaly-detail-${anomaly.id}` : undefined}
                >
                  <span class="block text-sm text-text leading-snug">{prettyAnomalySummary(anomaly.summary)}</span>
                  <span class="block text-xs text-text-dim mt-0.5">{detectorLabel(anomaly.detector)}</span>
                </button>
              </div>
                {#if anomalyReason(anomaly)}
                  <p class="mt-1 text-xs text-text-muted leading-snug">{anomalyReason(anomaly)}</p>
                {/if}
                <p class="lg:hidden mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-text-dim">
                  <span class="sm:hidden"><span class="sr-only">Severity: </span><SeverityBadge severity={anomaly.severity} /></span>
                  <span class="sm:hidden"><span class="sr-only">Scope: </span>{@render scopeCell(anomaly)}</span>
                  <span class="md:hidden"><span class="sr-only">State: </span><span class="text-xs px-2 py-0.5 rounded-full font-medium {stateBadgeClass(anomaly.state)}">{stateLabel[anomaly.state] ?? anomaly.state}</span></span>
                  <span class="tabular-nums" title={anomaly.first_seen_at}>First seen {relTime(anomaly.first_seen_at)}</span>
                </p>
              </div>

              <!-- Scope -->
              <span class="w-24 shrink-0 text-xs text-text-dim hidden sm:block break-words"><span class="sr-only">Scope: </span>{@render scopeCell(anomaly)}</span>

              <!-- State -->
              <span class="w-20 shrink-0 hidden md:block">
                <span class="sr-only">State: </span>
                <span class="text-2xs px-2 py-0.5 rounded-full font-medium {stateBadgeClass(anomaly.state)}">
                  {stateLabel[anomaly.state] ?? anomaly.state}
                </span>
              </span>

              <!-- First seen -->
              <span class="w-24 shrink-0 text-xs text-text-dim hidden lg:block tabular-nums" title={anomaly.first_seen_at}><span class="sr-only">First seen: </span>{relTime(anomaly.first_seen_at)}</span>

              <!-- Per-row ack actions (only for open) -->
              <div class="w-full sm:w-32 shrink-0 flex items-center gap-1">
                {#if anomaly.state === 'open' && !isReplicaMode()}
                  <button
                    onclick={() => ackRow(anomaly, 'dismiss')}
                    disabled={ackingId === anomaly.id}
                    class="text-xs px-2 py-1 rounded-lg bg-surface-3 text-text-muted hover:bg-surface-4 hover:text-text transition-colors disabled:opacity-40"
                    title="Dismiss: clear this alert once"
                    aria-label="Dismiss: {rowName(anomaly)}"
                  >
                    Dismiss
                  </button>
                  <button
                    onclick={() => ackRow(anomaly, 'mark_expected')}
                    disabled={ackingId === anomaly.id}
                    class="text-xs px-2 py-1 rounded-lg bg-surface-3 text-text-muted hover:bg-surface-4 hover:text-text transition-colors disabled:opacity-40"
                    title="Mark expected: don't flag runs like this again"
                    aria-label="Expected: {rowName(anomaly)}"
                  >
                    Expected
                  </button>
                {:else}
                  <span class="hidden sm:inline text-xs text-text-dim italic">–</span>
                {/if}
              </div>
            </div>

            {#if expandedId === anomaly.id}
              <div id="anomaly-detail-{anomaly.id}" class="px-4 pb-3">
                <div class="bg-surface-3 rounded-lg p-3 text-xs text-text-muted text-left">
                  <dl class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1">
                    {#each anomalyFacts(anomaly) as fact (fact.label)}
                      <dt class="font-medium text-text-dim">{fact.label}</dt>
                      <dd class="text-text tabular-nums">{fact.value}</dd>
                    {/each}
                    {#if anomaly.ack_reason}
                      <dt class="font-medium text-text-dim">{anomaly.state === 'resolved' ? 'Resolved because' : 'Ack reason'}</dt>
                      <dd class="text-text">{anomaly.ack_reason}</dd>
                    {/if}
                  </dl>
                  {#if anomaly.details}
                    <button
                      type="button"
                      onclick={() => copyRawDetails(anomaly)}
                      class="mt-2 min-h-6 px-2 py-1 rounded-lg text-xs font-medium text-text-muted bg-surface-2 border border-border hover:bg-surface-4 hover:text-text transition-colors"
                    >
                      Copy raw JSON
                    </button>
                  {/if}
                </div>
              </div>
            {/if}
          </div>
        {/each}
      </div>

      <!-- Load more / keyset pagination -->
      {#if nextCursor}
        <div class="px-4 py-4 border-t border-border text-center">
          <button
            onclick={() => loadAnomalies(false)}
            disabled={loadingMore}
            class="text-sm font-medium text-vault-text hover:underline transition-colors disabled:opacity-40"
          >
            {loadingMore ? 'Loading...' : 'Load more'}
          </button>
        </div>
      {/if}
    </div>
  {/if}
  {/if}
</div>
