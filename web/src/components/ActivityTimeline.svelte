<script>
  import { statusBadge, formatBytes, runSpeed, formatDurationFromDates, getFailureReason, formatDate, formatClockTime } from '../lib/utils.js'
  import { runStatusLabel } from '../lib/statusLabels.js'
  import { ICONS } from '../lib/icons.js'
  import InlineSpinner from './InlineSpinner.svelte'
  import RunDestinationsList from './RunDestinationsList.svelte'
  import { hasMultiDestRunDetails } from '../lib/multi-dest.js'

  let { runs = [], maxItems = 8 } = $props()

  // Group runs by date
  let grouped = $derived.by(() => {
    const groups = {}
    const today = new Date().toDateString()
    const yesterday = new Date(Date.now() - 86400000).toDateString()

    for (const run of runs.slice(0, maxItems)) {
      const d = new Date(run.started_at).toDateString()
      const label = d === today ? 'Today' : d === yesterday ? 'Yesterday' : new Date(run.started_at).toLocaleDateString(undefined, { month: 'short', day: 'numeric' })
      if (!groups[label]) groups[label] = []
      groups[label].push(run)
    }
    return Object.entries(groups)
  })

  function clockTime(iso) {
    const d = new Date(iso)
    return isNaN(d.getTime()) ? '–' : formatClockTime(d.getHours(), d.getMinutes())
  }

  function durationStr(run) {
    const d = formatDurationFromDates(run.started_at, run.completed_at)
    return d === '–' ? '' : d
  }

  function activityDotClass(run) {
    const status = run.status?.toLowerCase()
    if (status === 'success' || status === 'completed') return 'bg-success'
    if (status === 'running') return 'bg-info animate-pulse'
    if (status === 'partial') return 'bg-warning'
    // Skipped and cancelled runs didn't fail.
    if (status === 'skipped' || status === 'cancelled') return 'bg-surface-5'
    return 'bg-danger'
  }

  // Labels come from the shared helper, so every page words a status the same
  // way (#694). A clean restore reads "Restored".
  function activityStatusLabel(run) {
    const status = run.status?.toLowerCase()
    if (run.run_type === 'restore' && (status === 'success' || status === 'completed')) return 'Restored'
    return runStatusLabel(run.status)
  }

  function activityStatusClass(run) {
    if (run.run_type !== 'restore') return statusBadge(run.status)

    const status = run.status?.toLowerCase()
    if (status === 'success' || status === 'completed') return 'badge badge-success'
    if (status === 'running') return 'badge badge-info'
    if (status === 'partial') return 'badge badge-warning'
    return statusBadge(run.status)
  }

  /** Parse run.log JSON into item array, returns [] on failure */
  function getRunItems(run) {
    if (!run.log) return []
    try {
      const items = JSON.parse(run.log)
      return Array.isArray(items) ? items : []
    } catch {
      return []
    }
  }

  // A run can have hundreds of items: the tile names a few, failed ones first,
  // and History has the rest (#1031).
  const MAX_ITEMS = 6
  function shownItems(items) {
    if (items.length <= MAX_ITEMS) return { shown: items, more: '' }
    const failed = items.filter((item) => item.status !== 'ok')
    const shown = [...failed, ...items.filter((item) => item.status === 'ok')].slice(0, MAX_ITEMS)
    const hiddenFailed = Math.max(0, failed.length - MAX_ITEMS)
    return { shown, more: `+${items.length - MAX_ITEMS} more${hiddenFailed ? `, ${hiddenFailed} failed` : ''}` }
  }
</script>

<div class="bg-surface-2 border border-border rounded-xl">
  <div class="px-5 py-4 border-b border-border">
    <h2 class="text-base font-semibold text-text">Recent Activity</h2>
  </div>
  {#if runs.length === 0}
    <div class="px-5 py-8 text-center text-sm text-text-muted">No recent activity</div>
  {:else}
    <div class="divide-y divide-border">
      {#each grouped as [label, groupRuns] (label)}
        <div>
          <div class="px-5 py-2 bg-surface-3/50">
            <span class="text-xs font-medium text-text-dim uppercase tracking-wide">{label}</span>
          </div>
          {#each groupRuns as run (run.id)}
            {@const { shown: items, more } = shownItems(getRunItems(run))}
            {@const speed = runSpeed(run)}
            {@const isRunning = run.status?.toLowerCase() === 'running'}
            <div class="px-5 py-3 flex items-start gap-3">
              <!-- Timeline dot -->
              <div class="mt-1.5 shrink-0">
                {#if isRunning}
                  <span class="relative flex h-2.5 w-2.5">
                    <span class="animate-ping motion-reduce:animate-none absolute inline-flex h-full w-full rounded-full bg-info opacity-60"></span>
                    <span class="relative inline-flex rounded-full h-2.5 w-2.5 bg-info"></span>
                  </span>
                {:else}
                  <div class="w-2.5 h-2.5 rounded-full {activityDotClass(run)}"></div>
                {/if}
              </div>
              <!-- Content -->
              <div class="flex-1 min-w-0">
                <!-- The name gets the whole first line (#920); the time is in the meta line. -->
                <div class="flex flex-wrap items-center gap-x-2 gap-y-1 min-w-0" data-run-head>
                  {#if run.run_type === 'restore'}
                    <svg aria-hidden="true" class="w-3.5 h-3.5 text-info shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M3 10h10a8 8 0 018 8v2M3 10l6 6m-6-6l6-6"/></svg>
                  {/if}
                  <span class="text-sm font-medium text-text min-w-0 break-words" data-run-name>{run.jobName || 'Job'}</span>
                  <span class="inline-flex items-center gap-1.5 text-xs px-2 py-0.5 rounded-full font-medium shrink-0 {activityStatusClass(run)} {isRunning ? 'animate-pulse motion-reduce:animate-none' : ''}">
                    {#if isRunning}<InlineSpinner size="xs" />{/if}
                    {activityStatusLabel(run)}
                  </span>
                </div>
                <!-- Per-destination outcomes (#803) -->
                {#if hasMultiDestRunDetails(run)}
                  <RunDestinationsList destinations={run.destinations} compact />
                {/if}
                <!-- Per-item breakdown -->
                {#if items.length > 0}
                  <div class="flex flex-wrap gap-1.5 mt-1.5">
                    {#each items as item, i (i)}
                      <span class="inline-flex items-center gap-1 text-xs px-1.5 py-0.5 rounded bg-surface-3 text-text-muted"
                            title={item.status === 'ok' && item.unchanged ? `${item.name}: unchanged since the reference backup` : item.name}>
                        {#if item.status === 'ok' && item.unchanged}
                          <!-- Neutral dash: the backup succeeded but captured no
                               changed content, so neither a tick nor a cross is
                               honest (issue #326). -->
                          <svg aria-hidden="true" class="w-3 h-3 text-text-dim shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2.5" d={ICONS.minus}/></svg>
                        {:else if item.status === 'ok'}
                          <svg aria-hidden="true" class="w-3 h-3 text-success shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2.5" d={ICONS.check}/></svg>
                        {:else}
                          <svg aria-hidden="true" class="w-3 h-3 text-danger shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2.5" d={ICONS.close}/></svg>
                        {/if}
                        {item.name}
                        {#if item.status === 'ok' && item.unchanged}
                          <span class="text-text-dim">· unchanged</span>
                        {/if}
                      </span>
                    {/each}
                    {#if more}
                      <a href="#/history?run={run.id}" class="inline-flex items-center min-h-6 text-xs px-1.5 rounded text-vault-text hover:underline">{more}</a>
                    {/if}
                  </div>
                {/if}
                <div class="flex flex-wrap items-center gap-x-3 gap-y-0.5 mt-1 text-xs text-text-dim tabular-nums" data-run-meta>
                  <!-- The group header above names the day, so only the time shows here. -->
                  <time datetime={run.started_at} title={formatDate(run.started_at)}>{clockTime(run.started_at)}</time>
                  {#if durationStr(run)}
                    <span>{durationStr(run)}</span>
                  {/if}
                  {#if run.size_bytes}
                    <span>{formatBytes(run.size_bytes)}</span>
                  {/if}
                  {#if speed}
                    <span>{speed}</span>
                  {/if}
                  {#if run.items_total}
                    <span>{run.items_done || 0}/{run.items_total} items</span>
                  {/if}
                </div>
                {#if getFailureReason(run)}
                  <p class="text-xs text-danger mt-1 whitespace-pre-wrap break-words line-clamp-3" title={getFailureReason(run)}>{getFailureReason(run)}</p>
                {/if}
              </div>
            </div>
          {/each}
        </div>
      {/each}
    </div>
  {/if}
</div>
