<script>
  import { api } from '../lib/api.js'
  import LoadError from './LoadError.svelte'
  import Modal from './Modal.svelte'
  import { ICONS } from '../lib/icons.js'

  let { value = $bindable(''), label = 'Script', placeholder = '/path/to/script.sh' } = $props()
  let inputId = $derived(`script-browser-${label.toLowerCase().replace(/[^a-z0-9]+/g, '-')}`)

  const titleId = $props.id()
  let open = $state(false)
  let entries = $state([])
  let currentPath = $state('')
  let loading = $state(false)
  // Why the folder could not be listed: not the same as an empty one (#1053).
  let listError = $state('')
  let breadcrumbs = $derived(
    currentPath
      ? currentPath.split('/').filter(Boolean).map((seg, i, arr) => ({
          name: seg,
          path: '/' + arr.slice(0, i + 1).join('/'),
        }))
      : []
  )

  // Returns whether the listing succeeded.
  async function browse(path = '') {
    loading = true
    listError = ''
    try {
      const res = await api.browseFiles(path)
      entries = res.entries || []
      currentPath = res.path || ''
    } catch (e) {
      entries = []
      currentPath = path
      listError = e?.message || 'Request failed'
    }
    loading = false
    return !listError
  }

  async function openBrowser() {
    open = true
    // If we have a value, browse to its parent directory.
    const startDir = value ? value.substring(0, value.lastIndexOf('/')) || '' : ''
    // The folder may be gone; the root listing always opens somewhere usable.
    if (!(await browse(startDir)) && startDir) await browse('')
  }

  function selectEntry(entry) {
    if (entry.is_dir) {
      browse(entry.path)
    } else {
      value = entry.path
      open = false
    }
  }

  function goTo(path) {
    browse(path)
  }

  function clearValue() {
    value = ''
  }
</script>

<div class="space-y-1">
  <label for={inputId} class="block text-xs font-medium text-text-muted mb-1">{label}</label>
  <div class="flex gap-2">
    <div class="relative flex-1">
      <input
        id={inputId}
        type="text"
        bind:value
        {placeholder}
        class="w-full bg-surface-3 border border-border rounded-lg px-3 py-2 text-sm text-text font-mono placeholder-text-muted focus:outline-none focus:ring-2 focus:ring-vault/50 pr-8 max-lg:min-h-11"
      />
      {#if value}
        <button
          type="button"
          onclick={clearValue}
          class="absolute right-2 top-1/2 -translate-y-1/2 text-text-dim hover:text-text"
          aria-label="Clear"
        >
          <svg aria-hidden="true" class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.close}/></svg>
        </button>
      {/if}
    </div>
    <button
      type="button"
      onclick={openBrowser}
      class="px-3 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text-muted hover:text-text hover:bg-surface-2 transition-colors"
      aria-label="Browse for script"
    >
      <svg aria-hidden="true" class="w-5 h-5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ICONS.folder}/></svg>
    </button>
  </div>

  <Modal show={open} labelledby={titleId} onclose={() => open = false}>
      <div class="max-h-[80vh] flex flex-col min-h-0">
        <!-- Header -->
        <div class="flex items-center justify-between px-5 py-3 border-b border-border">
          <h3 id={titleId} class="text-base font-semibold text-text">Select Script</h3>
          <button type="button" onclick={() => open = false} class="text-text-muted hover:text-text p-1" aria-label="Close">
            <svg aria-hidden="true" class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.close}/></svg>
          </button>
        </div>

        <!-- Breadcrumbs -->
        <div class="px-5 py-2 border-b border-border/50 flex items-center gap-1 text-xs text-text-muted overflow-x-auto">
          <button type="button" onclick={() => goTo('')} class="hover:text-vault-text shrink-0">/</button>
          {#each breadcrumbs as crumb, i (crumb.path)}
            {#if i > 0}<span class="text-text-dim">/</span>{/if}
            <button type="button" onclick={() => goTo(crumb.path)} class="hover:text-vault-text shrink-0">{crumb.name}</button>
          {/each}
        </div>

        <!-- Directory listing -->
        <div class="flex-1 overflow-y-auto min-h-[200px] max-h-[400px]">
          {#if loading}
            <div class="flex items-center justify-center py-8 text-text-dim text-sm">Loading...</div>
          {:else if listError}
            <div class="p-4"><LoadError title="This folder could not be listed" message={listError} onretry={() => browse(currentPath)} compact /></div>
          {:else if entries.length === 0}
            <div class="flex items-center justify-center py-8 text-text-dim text-sm">Empty directory</div>
          {:else}
            <div class="divide-y divide-border/30">
              {#each entries as entry (entry.path)}
                <button
                  type="button"
                  onclick={() => selectEntry(entry)}
                  class="w-full flex items-center gap-3 px-5 py-2.5 text-left hover:bg-surface-3 transition-colors group"
                >
                  {#if entry.is_dir}
                    <svg aria-hidden="true" class="w-5 h-5 text-vault/70 group-hover:text-vault shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ICONS.folder}/></svg>
                  {:else}
                    <svg aria-hidden="true" class="w-5 h-5 text-text-muted group-hover:text-vault shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ICONS.file}/></svg>
                  {/if}
                  <div class="min-w-0 flex-1">
                    <div class="text-sm text-text group-hover:text-vault-text truncate">{entry.name}</div>
                  </div>
                  {#if !entry.is_dir}
                    <span class="text-xs text-text-dim shrink-0">Select</span>
                  {/if}
                </button>
              {/each}
            </div>
          {/if}
        </div>

        <!-- Footer -->
        <div class="flex justify-end gap-3 px-5 py-3 border-t border-border">
          <button type="button" onclick={() => open = false} class="px-4 py-2 text-sm text-text-muted hover:text-text rounded-lg">Cancel</button>
        </div>
      </div>
  </Modal>
</div>
