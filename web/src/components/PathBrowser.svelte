<script>
  import { api } from '../lib/api.js'
  import LoadError from './LoadError.svelte'
  import Modal from './Modal.svelte'
  import { ICONS } from '../lib/icons.js'

  // validate(path) may return a reason string that blocks "Select This Path"
  // for the current directory (the storage form uses it to refuse unsafe
  // destination roots, #514). The root listing itself is never selectable:
  // it is a list of shortcuts, not a directory, and selecting it used to
  // yield an empty path.
  // id, describedby and invalid let a host form link its own hint or error
  // to the text field (#688).
  let {
    value = $bindable(''),
    onselect = () => {},
    includeZfs = false,
    label = 'Path',
    placeholder = 'e.g. /mnt/user/backups',
    validate = () => '',
    id = undefined,
    describedby = undefined,
    invalid = false,
    disabled = false,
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
      ? currentPath.split('/').filter(Boolean)
          .map((seg, i, arr) => ({
            name: seg,
            path: '/' + arr.slice(0, i + 1).join('/'),
          }))
      : []
  )

  // Returns whether the listing succeeded, so openBrowser can fall back
  // rather than leaving the dialog blank. Browsing the root legitimately
  // yields an empty currentPath, so success cannot be inferred from it.
  async function browse(path = '') {
    loading = true
    listError = ''
    let ok = false
    try {
      const res = await api.browse(path, { includeZfs })
      entries = res.entries || []
      // The root listing answers /mnt, but it is a list of shortcuts.
      currentPath = path ? res.path || '' : ''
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
    const start = value || ''
    if (await browse(start)) return
    // The field may hold a file path — the database location is a vault.db
    // file, which the browse API rejects — or a directory that no longer
    // exists. Fall back to the containing directory, then to the root
    // listing, so the dialog always opens somewhere usable.
    const parent = start.slice(0, start.lastIndexOf('/'))
    if (parent && (await browse(parent))) return
    await browse('')
  }

  function selectDir(entry) {
    browse(entry.path)
  }

  let selectBlockedReason = $derived(
    loading ? 'Loading…' : listError ? 'Open a directory that can be listed to select it.' : !currentPath ? 'Open a directory to select it.' : validate(currentPath) || ''
  )

  // Only reachable while selectBlockedReason is empty: the button is disabled
  // otherwise.
  function confirm() {
    value = currentPath
    onselect(currentPath)
    open = false
  }

  function goTo(path) {
    browse(path)
  }
</script>

<div class="space-y-1">
  <div class="flex gap-2">
    <input
      type="text"
      {id}
      bind:value
      aria-label={label}
      aria-describedby={describedby}
      aria-invalid={invalid ? 'true' : undefined}
      {placeholder}
      {disabled}
      class="flex-1 min-w-0 bg-surface-3 border {invalid ? 'border-danger' : 'border-border'} rounded-lg px-3 py-2 max-lg:min-h-11 text-sm text-text placeholder-text-muted focus:outline-none focus:ring-2 focus:ring-vault/50 disabled:opacity-50"
    />
    <button
      type="button"
      onclick={openBrowser}
      {disabled}
      class="px-3 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text-muted hover:text-text hover:bg-surface-2 transition-colors disabled:opacity-50 disabled:cursor-not-allowed"
      aria-label="Browse directories"
    >
      <svg aria-hidden="true" class="w-5 h-5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ICONS.folder}/></svg>
    </button>
  </div>

  <Modal show={open} labelledby={titleId} onclose={() => open = false}>
      <div class="max-h-[80vh] flex flex-col min-h-0">
        <!-- Header -->
        <div class="flex items-center justify-between px-5 py-3 border-b border-border">
          <h3 id={titleId} class="text-base font-semibold text-text">Browse Server</h3>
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

        <!-- Current path -->
        <div class="px-5 py-2 bg-surface-3/50">
          <div class="text-xs text-text-dim">Selected path</div>
          <div class="text-sm font-mono text-vault-text">{currentPath || 'None'}</div>
        </div>

        <!-- Directory listing -->
        <div class="flex-1 overflow-y-auto min-h-[200px] max-h-[400px]">
          {#if loading}
            <div class="flex items-center justify-center py-8 text-text-dim text-sm">Loading...</div>
          {:else if listError}
            <div class="p-4"><LoadError title="This folder could not be listed" message={listError} onretry={() => browse(currentPath)} compact /></div>
          {:else if entries.length === 0}
            <div class="flex items-center justify-center py-8 text-text-dim text-sm">No subdirectories</div>
          {:else}
            <div class="divide-y divide-border/30">
              {#each entries as entry (entry.path)}
                <button
                  type="button"
                  onclick={() => selectDir(entry)}
                  class="w-full flex items-center gap-3 px-5 py-2.5 text-left hover:bg-surface-3 transition-colors group"
                >
                  <svg aria-hidden="true" class="w-5 h-5 text-vault/70 group-hover:text-vault shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ICONS.folder}/></svg>
                  <div class="min-w-0">
                    <div class="text-sm text-text group-hover:text-vault-text truncate">{entry.name}</div>
                    <div class="text-xs text-text-dim truncate">{entry.path}</div>
                  </div>
                </button>
              {/each}
            </div>
          {/if}
        </div>

        <!-- Footer: select button -->
        {#if selectBlockedReason && !loading}
          <p class="px-5 pt-3 text-xs text-warning" role="status" data-testid="path-select-blocked">{selectBlockedReason}</p>
        {/if}
        <div class="flex justify-end gap-3 px-5 py-3 border-t border-border">
          <button type="button" onclick={() => open = false} class="px-4 py-2 text-sm text-text-muted hover:text-text rounded-lg">Cancel</button>
          <button type="button" onclick={confirm} disabled={!!selectBlockedReason} class="px-4 py-2 text-sm font-medium bg-vault text-on-vault rounded-lg hover:bg-vault/90 transition-colors disabled:opacity-40 disabled:cursor-not-allowed">
            Select This Path
          </button>
        </div>
      </div>
  </Modal>
</div>
