<script>
  import { onMount } from 'svelte'
  import { api } from '../lib/api.js'
  import { formatDate } from '../lib/utils.js'
  import { ICONS } from '../lib/icons.js'

  let { history = false } = $props()
  const heading = $props.id()
  const listId = `${heading}-list`
  let requests = $state([])
  let cursor = $state('')
  let loading = $state(true)
  let error = $state('')
  let warning = $state('')
  // Hide the panel when neither Assistant Keys nor Restore Requests exist, so
  // standalone Unraid users aren't shown unused MCP chrome (#749).
  let hasAssistantKeys = $state(typeof api.listAssistantKeys !== 'function')
  // History requests collapse by default behind a count disclosure so backup
  // runs stay above the fold (#749). Pending requests always stay expanded.
  let historyExpanded = $state(false)
  const isExpanded = $derived(!history || historyExpanded)

  async function load(before = '') {
    loading = true
    error = ''
    try {
      const page = await api.listRestoreRequests({ status: history ? 'withdrawn,expired,invalidated,running,completed,failed,partial,interrupted,cancelled' : 'pending', before })
      requests = before ? [...requests, ...page.requests] : page.requests
      cursor = page.next_before || ''
      warning = page.persistence_warning || ''
    } catch (e) {
      error = e.status === 403 ? 'Operator access required to view Restore Requests.' : 'Could not load Restore Requests.'
    } finally {
      loading = false
    }
  }

  onMount(() => {
    void load()
    if (typeof api.listAssistantKeys === 'function') {
      api.listAssistantKeys()
        .then((keys) => { hasAssistantKeys = Array.isArray(keys) && keys.length > 0 })
        .catch(() => { hasAssistantKeys = false })
    }
  })

  // Hide completely when empty and no Assistant Keys are configured (no errors
  // or warnings to surface).
  const hidden = $derived(requests.length === 0 && !error && !warning && !cursor && !hasAssistantKeys)
  // With nothing to show (when an Assistant Key exists), or when History
  // requests are collapsed, render as a compact one-line bar.
  const compact = $derived((requests.length === 0 || (history && !historyExpanded)) && !error && !warning)
  const countLabel = $derived(requests.length > 0 ? `${requests.length}${cursor ? '+' : ''}` : '')
</script>

{#if !hidden}
  <section aria-labelledby={heading} data-compact={compact || undefined}
    class="mb-4 rounded-xl border border-border bg-surface-2 {compact ? 'flex flex-wrap items-center gap-x-3 gap-y-1 px-4 py-2' : 'p-4'}">
    <div class="flex flex-wrap items-center gap-x-3 gap-y-1 {compact ? 'contents' : 'justify-between'}">
      {#if history && requests.length > 0}
        <h2 id={heading} class="text-sm font-medium text-text">
          <button
            type="button"
            class="hit-target inline-flex items-center gap-2 text-left text-sm font-medium text-text hover:text-vault-text transition-colors"
            aria-expanded={historyExpanded}
            aria-controls={listId}
            onclick={() => { historyExpanded = !historyExpanded }}
          >
            <svg aria-hidden="true" class="w-4 h-4 text-text-muted transition-transform {historyExpanded ? 'rotate-90' : ''}" fill="none" viewBox="0 0 24 24" stroke="currentColor">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronRight}/>
            </svg>
            <span>Request history</span>
            <span class="px-1.5 py-0.5 text-2xs font-medium rounded-full bg-surface-3 text-text-muted tabular-nums">{countLabel}</span>
          </button>
        </h2>
      {:else}
        <h2 id={heading} class={compact ? 'text-sm font-medium text-text' : 'text-base font-semibold text-text'}>{history ? 'Request history' : 'Pending Restore Requests'}</h2>
      {/if}
      <button type="button" class="hit-target text-sm font-medium text-vault-text hover:underline disabled:opacity-50 {compact ? 'order-last ml-auto' : ''}"
        disabled={loading} onclick={() => load()}>Refresh requests</button>
    </div>

    {#if error}
      <p role="alert" class="text-sm text-danger {compact ? 'w-full' : 'mt-2'}">{error}</p>
    {:else if loading && requests.length === 0}
      <p role="status" class="text-sm text-text-muted">Loading Restore Requests…</p>
    {:else if requests.length === 0}
      <p class="text-sm text-text-muted">{history ? 'No Restore Requests in history.' : 'No pending Restore Requests.'}</p>
    {/if}

    {#if warning}
      <p role="status" class="text-sm text-warning {compact ? 'w-full' : 'mt-2'}">{warning}</p>
    {/if}

    {#if requests.length > 0 && isExpanded}
      <div id={listId} class="mt-2">
        <ul class="divide-y divide-border">
          {#each requests as request (request.id)}
            <li class="flex flex-wrap items-center justify-between gap-x-4 gap-y-1 py-2">
              <a class="hit-target text-sm font-medium text-vault-text [overflow-wrap:anywhere] hover:underline"
                href={'#/restore?request=' + encodeURIComponent(request.id)}>{request.item.item_name} · {request.job_name}</a>
              <span class="text-xs text-text-muted">
                {#if history}
                  <span class="capitalize">{request.status}</span>
                  {#if request.run_id} · Restore Run #{request.run_id}{/if}
                  {#if request.approval} · {request.approval.operator_name || 'Signed-in Unraid operator'}{/if}
                  {#if request.terminal_at} · <time datetime={request.terminal_at}>{formatDate(request.terminal_at)}</time>{/if}
                {:else}
                  Expires <time datetime={request.expires_at}>{formatDate(request.expires_at)}</time>
                {/if}
              </span>
            </li>
          {/each}
        </ul>
        {#if cursor}
          <button type="button" class="hit-target text-sm font-medium text-vault-text hover:underline disabled:opacity-50 mt-1"
            disabled={loading} onclick={() => load(cursor)}>Load more requests</button>
        {/if}
      </div>
    {/if}
  </section>
{/if}
