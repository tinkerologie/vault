<script>
  import { api } from '../../lib/api.js'
  import { ICONS } from '../../lib/icons.js'
  import Spinner from '../Spinner.svelte'

  let {
    sessionId,
    artifact,
    onClose,
  } = $props()

  const PAGE_SIZE = 100

  let loading = $state(true)
  let errorMsg = $state('')
  let result = $state(null)
  let searchQuery = $state('')
  let offset = $state(0)
  let dialogEl = $state(null)
  let requestSeq = 0

  async function loadContents(nextOffset = 0, prefix = '') {
    const seq = ++requestSeq
    loading = true
    errorMsg = ''
    try {
      const res = await api.getMigrationArtifactContents(sessionId, artifact.id, {
        limit: PAGE_SIZE,
        offset: nextOffset,
        prefix: prefix.trim(),
      })
      if (seq !== requestSeq) return
      result = res
      offset = nextOffset
    } catch (err) {
      if (seq !== requestSeq) return
      result = null
      errorMsg = err?.message || 'Failed to inspect archive contents.'
    } finally {
      if (seq === requestSeq) {
        loading = false
      }
    }
  }

  $effect(() => {
    if (sessionId && artifact?.id) {
      searchQuery = ''
      offset = 0
      loadContents(0, '')
    }
  })

  $effect(() => {
    if (dialogEl) {
      dialogEl.focus()
    }
  })

  function handleKeydown(e) {
    if (e.key === 'Escape') {
      e.preventDefault()
      onClose?.()
    }
  }

  function handleFilterSubmit(e) {
    e.preventDefault()
    loadContents(0, searchQuery)
  }

  function formatBytes(bytes) {
    if (!bytes || bytes <= 0) return '0 B'
    const units = ['B', 'KB', 'MB', 'GB', 'TB']
    let val = bytes
    let idx = 0
    while (val >= 1024 && idx < units.length - 1) {
      val /= 1024
      idx++
    }
    return `${val.toFixed(idx === 0 ? 0 : 1)} ${units[idx]}`
  }

  function entryIcon(type) {
    switch (type) {
      case 'dir': return ICONS.folder
      case 'symlink':
      case 'hardlink': return ICONS.chevronRight
      default: return ICONS.file
    }
  }

  function entryTypeLabel(type) {
    switch (type) {
      case 'dir': return 'Dir'
      case 'symlink': return 'Symlink'
      case 'hardlink': return 'Hardlink'
      default: return 'File'
    }
  }

  let hasPrev = $derived(offset > 0)
  let hasNext = $derived(Boolean(result?.truncated))
</script>

<svelte:window onkeydown={handleKeydown} />

<div class="fixed inset-0 z-50 flex items-center justify-center p-3 sm:p-6 bg-black/60 backdrop-blur-xs">
  <button
    type="button"
    class="fixed inset-0 cursor-default"
    aria-label="Close archive browser backdrop"
    tabindex="-1"
    onclick={() => onClose?.()}
  ></button>

  <div
    bind:this={dialogEl}
    role="dialog"
    aria-modal="true"
    aria-labelledby="archive-browser-title"
    tabindex="-1"
    class="relative z-10 w-full max-w-4xl max-h-[85vh] flex flex-col bg-surface-2 border border-border rounded-xl shadow-2xl overflow-hidden focus:outline-none"
  >
    <!-- Header -->
    <div class="flex items-start justify-between gap-3 px-4 sm:px-5 py-4 border-b border-border bg-surface">
      <div class="min-w-0">
        <h2 id="archive-browser-title" class="text-base sm:text-lg font-semibold text-text font-mono break-all">
          {artifact?.artifact_name || 'Archive Contents'}
        </h2>
        <p class="text-xs text-text-muted mt-0.5">
          Read-only archive preview · {artifact?.compression || 'archive'}
          {#if result}
            · {result.total_entries} entry(s)
          {/if}
        </p>
      </div>
      <button
        type="button"
        class="btn btn-secondary shrink-0"
        aria-label="Close archive browser"
        onclick={() => onClose?.()}
      >
        <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.close}/>
        </svg>
        <span class="hidden sm:inline">Close</span>
      </button>
    </div>

    <!-- Search / prefix filter -->
    <form class="flex flex-col sm:flex-row gap-2 px-4 sm:px-5 py-3 border-b border-border bg-surface-2" onsubmit={handleFilterSubmit}>
      <label class="sr-only" for="archive-prefix-filter">Filter by path prefix</label>
      <div class="relative flex-1">
        <svg aria-hidden="true" class="w-4 h-4 text-text-dim absolute left-3 top-1/2 -translate-y-1/2 pointer-events-none" fill="none" viewBox="0 0 24 24" stroke="currentColor">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.search}/>
        </svg>
        <input
          id="archive-prefix-filter"
          type="text"
          class="input w-full pl-9 text-sm font-mono"
          placeholder="Filter by path prefix (e.g. mnt/user/appdata)"
          bind:value={searchQuery}
        />
      </div>
      <div class="flex items-center gap-2">
        <button type="submit" class="btn btn-primary text-xs" disabled={loading}>Filter</button>
        {#if searchQuery}
          <button
            type="button"
            class="btn btn-secondary text-xs"
            disabled={loading}
            onclick={() => { searchQuery = ''; loadContents(0, '') }}
          >
            Clear
          </button>
        {/if}
      </div>
    </form>

    <!-- Body -->
    <div class="flex-1 overflow-y-auto p-4 sm:p-5">
      {#if loading}
        <Spinner text="Validating and reading archive contents..." />
      {:else if errorMsg}
        <div role="alert" class="bg-danger/10 border border-danger/30 text-danger rounded-lg p-4 flex items-start gap-3">
          <svg aria-hidden="true" class="w-5 h-5 shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.error}/>
          </svg>
          <div class="text-sm space-y-1">
            <div class="font-semibold">Archive inspection blocked or failed</div>
            <div>{errorMsg}</div>
          </div>
        </div>
      {:else if !result?.entries || result.entries.length === 0}
        <p class="text-sm text-text-muted text-center py-8">
          No entries match the current filter.
        </p>
      {:else}
        <div class="overflow-x-auto">
          <table class="w-full text-left text-xs">
            <thead>
              <tr class="border-b border-border text-text-muted">
                <th class="py-2 pr-3 font-medium">Path</th>
                <th class="py-2 pr-3 font-medium">Type</th>
                <th class="py-2 pr-3 font-medium">Size</th>
                <th class="py-2 pr-3 font-medium hidden sm:table-cell">Mode</th>
                <th class="py-2 font-medium hidden md:table-cell">Modified</th>
              </tr>
            </thead>
            <tbody class="divide-y divide-border/60">
              {#each result.entries as entry (entry.path)}
                <tr>
                  <td class="py-2 pr-3 font-mono text-text break-all">
                    <div class="flex items-start gap-1.5">
                      <svg aria-hidden="true" class="w-3.5 h-3.5 mt-0.5 shrink-0 text-text-muted" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={entryIcon(entry.type)}/>
                      </svg>
                      <div class="min-w-0">
                        <span>{entry.path}</span>
                        {#if entry.had_leading_slash}
                          <span class="ml-1.5 px-1.5 py-0.5 rounded bg-surface-3 text-text-dim font-sans" title="Leading slash stripped safely during normalization">
                            leading / normalized
                          </span>
                        {/if}
                        {#if entry.link_target}
                          <span class="block text-text-dim">→ {entry.link_target}</span>
                        {/if}
                      </div>
                    </div>
                  </td>
                  <td class="py-2 pr-3 text-text-muted whitespace-nowrap">{entryTypeLabel(entry.type)}</td>
                  <td class="py-2 pr-3 text-text-muted whitespace-nowrap">
                    {entry.type === 'dir' ? '–' : formatBytes(entry.size)}
                  </td>
                  <td class="py-2 pr-3 font-mono text-text-dim whitespace-nowrap hidden sm:table-cell">{entry.mode || '–'}</td>
                  <td class="py-2 text-text-dim whitespace-nowrap hidden md:table-cell">
                    {entry.mod_time ? new Date(entry.mod_time).toLocaleString() : '–'}
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}
    </div>

    <!-- Footer / Pagination -->
    {#if result && !loading && !errorMsg}
      <div class="flex flex-wrap items-center justify-between gap-2 px-4 sm:px-5 py-3 border-t border-border bg-surface text-xs text-text-muted">
        <div>
          Showing {result.entries.length === 0 ? 0 : offset + 1}–{offset + result.entries.length} of {result.total_entries}
          {#if result.truncated}
            <span class="text-warning ml-1">(more entries available)</span>
          {/if}
        </div>
        <div class="flex items-center gap-2">
          <button
            type="button"
            class="btn btn-secondary text-xs"
            disabled={!hasPrev}
            onclick={() => loadContents(Math.max(0, offset - PAGE_SIZE), searchQuery)}
          >
            Previous
          </button>
          <button
            type="button"
            class="btn btn-secondary text-xs"
            disabled={!hasNext}
            onclick={() => loadContents(offset + PAGE_SIZE, searchQuery)}
          >
            Next
          </button>
        </div>
      </div>
    {/if}
  </div>
</div>
