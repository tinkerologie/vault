<script>
  import { api } from '../lib/api.js'
  import LoadError from './LoadError.svelte'
  import Modal from './Modal.svelte'
  import { ICONS } from '../lib/icons.js'

  let {
    value = $bindable(''),
    onselect = () => {},
    label = 'File',
    title = 'Select File',
    placeholder = '/path/to/file',
    ariaLabel = 'Browse files',
    id = undefined,
    describedby = undefined,
    invalid = false,
    disabled = false,
    includeZfs = false,
  } = $props()

  const titleId = $props.id()
  let open = $state(false)
  let entries = $state([])
  let currentPath = $state('')
  let loading = $state(false)
  // Why the folder could not be listed: not the same as an empty one (#1053).
  let listError = $state('')
  let breadcrumbs = $derived(
    currentPath
      ? currentPath
          .split('/')
          .filter(Boolean)
          .map((seg, i, arr) => ({
            name: seg,
            path: '/' + arr.slice(0, i + 1).join('/'),
          }))
      : [],
  )

  async function browse(path = '') {
    loading = true
    listError = ''
    let ok = false
    try {
      const res = await api.browseFiles(path, { includeZfs })
      entries = res.entries || []
      currentPath = res.path || ''
      ok = true
    } catch (e) {
      entries = []
      currentPath = path
      listError = e?.message || 'Request failed'
    }
    loading = false
    return ok
  }

  async function openBrowser() {
    if (disabled) return
    open = true
    const startDir = value ? value.substring(0, value.lastIndexOf('/')) || '' : ''
    if (await browse(startDir)) return
    if (startDir) {
      await browse('')
    }
  }

  function selectEntry(entry) {
    if (entry.is_dir) {
      browse(entry.path)
    } else {
      value = entry.path
      onselect(entry.path)
      open = false
    }
  }

  function goTo(path) {
    browse(path)
  }

  function clearValue() {
    value = ''
    onselect('')
  }
</script>

<div class="space-y-1">
  <div class="flex gap-2">
    <div class="relative flex-1 min-w-0">
      <input
        {id}
        type="text"
        bind:value
        aria-label={label}
        aria-describedby={describedby}
        aria-invalid={invalid ? 'true' : undefined}
        {placeholder}
        {disabled}
        class="w-full bg-surface-3 border {invalid ? 'border-danger' : 'border-border'} rounded-lg px-3 py-2 text-sm text-text font-mono placeholder-text-muted focus:outline-none focus:ring-2 focus:ring-vault/50 pr-8 max-lg:min-h-11 disabled:opacity-50"
      />
      {#if value && !disabled}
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
      {disabled}
      class="px-3 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text-muted hover:text-text hover:bg-surface-2 transition-colors disabled:opacity-50 disabled:cursor-not-allowed"
      aria-label={ariaLabel}
    >
      <svg aria-hidden="true" class="w-5 h-5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ICONS.folder}/></svg>
    </button>
  </div>

  <Modal show={open} labelledby={titleId} onclose={() => { open = false }}>
    <div class="max-h-[80vh] flex flex-col min-h-0">
      <div class="flex items-center justify-between px-5 py-3 border-b border-border">
        <h3 id={titleId} class="text-base font-semibold text-text">{title}</h3>
        <button type="button" onclick={() => { open = false }} class="text-text-muted hover:text-text p-1" aria-label="Close">
          <svg aria-hidden="true" class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.close}/></svg>
        </button>
      </div>

      <div class="px-5 py-2 border-b border-border/50 flex items-center gap-1 text-xs text-text-muted overflow-x-auto">
        <button type="button" onclick={() => goTo('')} class="hover:text-vault-text shrink-0">/</button>
        {#each breadcrumbs as crumb, i (crumb.path)}
          {#if i > 0}<span class="text-text-dim">/</span>{/if}
          <button type="button" onclick={() => goTo(crumb.path)} class="hover:text-vault-text shrink-0">{crumb.name}</button>
        {/each}
      </div>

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

      <div class="flex justify-end gap-3 px-5 py-3 border-t border-border">
        <button type="button" onclick={() => { open = false }} class="px-4 py-2 text-sm text-text-muted hover:text-text rounded-lg">Cancel</button>
      </div>
    </div>
  </Modal>
</div>
