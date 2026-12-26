<script>
  import { onMount, untrack } from 'svelte'
  import { SvelteMap } from 'svelte/reactivity'
  import { api } from '../lib/api.js'
  import { itemDisplayLabel } from '../lib/utils.js'
  import Spinner from './Spinner.svelte'
  import PathBrowser from './PathBrowser.svelte'
  import { ICONS } from '../lib/icons.js'
  import ItemIcon from './ItemIcon.svelte'
  import InlineNotice from './InlineNotice.svelte'

  /** @type {{ items: Array<{item_type: string, item_name: string, item_id: string, settings: string, sort_order?: number}>, allowedTypes?: string[], onchange?: (items: any[]) => void, blockedContainers?: Record<string, string> }} */
  let { items = $bindable([]), allowedTypes = null, onchange = () => {}, blockedContainers = {} } = $props()

  // Containers a Job cannot back up, with the reason shown in place of
  // selecting them: Drill Targets, whose data every drill replaces (#856).
  // One already selected stays deselectable.
  function blockedReason(name) {
    return Object.hasOwn(blockedContainers, name) ? blockedContainers[name] : ''
  }

  // The containers Select all acts on, counts and labels: not a blocked
  // one, unless it is already selected (so it can be deselected).
  function selectableContainers(list) {
    return list.filter((it) => !blockedReason(it.name) || selected.has(`container:${it.name}`))
  }

  let containers = $state([])
  let vms = $state([])
  let folders = $state([])
  let plugins = $state([])
  let zfsDatasets = $state([])
  let containersAvailable = $state(false)
  let vmsAvailable = $state(false)
  let foldersAvailable = $state(false)
  let pluginsAvailable = $state(false)
  let zfsAvailable = $state(false)
  let loading = $state(true)
  let error = $state('')
  let search = $state('')
  let activeTab = $state('containers')
  let showAddFolder = $state(false)
  let customFolderPath = $state('')
  let customFolderError = $state('')
  let customFolderChecking = $state(false)

  // Determine which tabs to show based on allowedTypes
  function isTabAllowed(tabId) {
    if (!allowedTypes) return true
    return allowedTypes.includes(tabId)
  }

  let singleTab = $derived(allowedTypes && allowedTypes.length === 1 ? allowedTypes[0] : null)

  const uid = $props.id()

  // Tabs pattern: arrow keys, Home and End move between the visible tabs and
  // select the one they land on (#683).
  function onTabKeydown(e) {
    const keys = ['ArrowLeft', 'ArrowRight', 'Home', 'End']
    if (!keys.includes(e.key)) return
    const tabs = [...e.currentTarget.querySelectorAll('[role="tab"]')]
    if (tabs.length === 0) return
    const current = tabs.findIndex((t) => t.getAttribute('aria-selected') === 'true')
    let next
    if (e.key === 'ArrowLeft') next = (current - 1 + tabs.length) % tabs.length
    else if (e.key === 'ArrowRight') next = (current + 1) % tabs.length
    else if (e.key === 'Home') next = 0
    else next = tabs.length - 1
    e.preventDefault()
    tabs[next].click()
    tabs[next].focus()
  }

  // Map allowedTypes IDs to item_type values used in the selected map
  function itemTypeAllowed(item) {
    if (item.item_type === 'container') return allowedTypes.includes('containers')
    if (item.item_type === 'vm') return allowedTypes.includes('vms')
    if (item.item_type === 'plugin') return allowedTypes.includes('plugins')
    if (item.item_type === 'zfs') return allowedTypes.includes('zfs')
    if (item.item_type === 'folder') {
      const s = safeParseSettings(item.settings)
      return s.preset === 'flash' ? allowedTypes.includes('flash') : allowedTypes.includes('folders')
    }
    return false
  }

  function safeParseSettings(s) {
    if (!s) return {}
    try { return JSON.parse(s) } catch { return {} }
  }

  function itemPath(item) {
    return item.item_type === 'folder' ? safeParseSettings(item.settings).path || '' : ''
  }

  // The last folder name, or with as many parent names as it takes to differ
  // from every selected item: items of one name share a folder on the
  // Destination, whatever their type (#1037).
  function customFolderName(path) {
    const parts = path.split('/').filter(Boolean)
    const taken = new Set(Array.from(selected.values(), (it) => it.item_name))
    for (let n = 1; n <= parts.length; n++) {
      const name = parts.slice(-n).join('-')
      if (!taken.has(name)) return name
    }
    const base = parts.join('-') || path
    let n = 2
    while (taken.has(`${base}-${n}`)) n++
    return `${base}-${n}`
  }

  // Selected items tracked as map: "type:name" -> item
  let selected = $state(new SvelteMap())

  // Tracks per-key existence for custom folder items. Custom folders never
  // appear in /api/v1/folders (which only enumerates discoverable presets
  // like Flash Drive), so the inventory-based stale check would falsely
  // flag every custom folder a user has ever added. Instead we async-call
  // /api/v1/path-exists on mount for each selected custom folder and
  // populate this map; isStaleItem consults it for folder items without a
  // preset. Values: true = exists, false = missing, undefined = not yet
  // checked (don't flag).
  let customFolderExists = $state(new SvelteMap())

  // Items left out on opening because an earlier item has the same name.
  let droppedDuplicates = $state([])

  // Drag state for reorder
  let dragIndex = $state(-1)

  // Initialize selected from prop, filtering out items whose type is no longer allowed
  $effect(() => {
    if (items.length > 0 && selected.size === 0) {
      const m = new SvelteMap()
      const dropped = []
      for (const it of items) {
        if (allowedTypes && !itemTypeAllowed(it)) continue
        const key = `${it.item_type}:${it.item_name}`
        // A Job saved before names had to differ can hold two folders of one
        // name. Its runs back up the first (#1045), so the first is kept.
        if (m.has(key)) {
          dropped.push(itemPath(it) || it.item_name)
          continue
        }
        m.set(key, it)
      }
      selected = m
      droppedDuplicates = dropped
      // If some items were filtered, sync the bound items prop
      if (m.size < items.length) emitChange()
      // Kick off async existence checks for custom folder items.
      verifyCustomFolders()
    }
  })

  // verifyCustomFolders calls /api/v1/path-exists for every selected
  // folder item without a preset. Updates customFolderExists. Idempotent;
  // re-running after addCustomFolder is cheap.
  async function verifyCustomFolders() {
    for (const [key, item] of selected) {
      if (item.item_type !== 'folder') continue
      const s = safeParseSettings(item.settings)
      if (s.preset) continue // preset folders are inventory-tracked
      const p = s.path
      if (!p || customFolderExists.has(key)) continue
      try {
        const res = await api.pathExists(p)
        customFolderExists.set(key, !!res?.exists)
      } catch {
        // Network failure – leave undefined so we don't false-alarm.
      }
    }
  }

  // Prune selected items when allowed types change while component is mounted.
  $effect(() => {
    if (!allowedTypes) return
    // Track allowedTypes *content* (joined), not just its length — otherwise a
    // same-length switch (e.g. containers → vms) wouldn't re-run and the picker
    // would keep showing/holding the old type. The wizard now lets you toggle
    // types on the same screen as the picker, which is what exposed this.
    allowedTypes.join(',')
    untrack(() => {
      let changed = false
      for (const [key, item] of selected) {
        if (!itemTypeAllowed(item)) {
          selected.delete(key)
          changed = true
        }
      }
      if (changed) emitChange()
    })
  })

  // Keep the active tab valid as allowed types change. Content is gated on
  // activeTab, and tabs are hidden entirely for a single type, so a stale
  // activeTab renders the wrong list (e.g. "VMs selected" showing containers).
  $effect(() => {
    if (!allowedTypes || allowedTypes.length === 0) return
    allowedTypes.join(',') // track content
    untrack(() => {
      if (!isTabAllowed(activeTab)) activeTab = allowedTypes[0]
    })
  })

  async function discover() {
    loading = true
    error = ''
    try {
      const [cRes, vRes, fRes, pluginRes, zfsRes] = await Promise.all([
        api.listContainers(),
        api.listVMs(),
        api.listFolders().catch(() => ({ items: [], available: true })),
        api.listPlugins().catch(() => ({ items: [], available: false })),
        api.listZFSDatasets().catch(() => ({ items: [], available: false })),
      ])
      containers = cRes.items || []
      containersAvailable = cRes.available
      vms = vRes.items || []
      vmsAvailable = vRes.available
      folders = fRes.items || []
      foldersAvailable = true
      plugins = pluginRes.items || []
      pluginsAvailable = pluginRes.available
      zfsDatasets = zfsRes.items || []
      zfsAvailable = zfsRes.available
      if (!containersAvailable && vmsAvailable) activeTab = 'vms'
      else if (!containersAvailable && !vmsAvailable) activeTab = 'folders'
      // Set activeTab to first allowed type if filtering is active
      if (allowedTypes && allowedTypes.length > 0) {
        const firstAllowed = allowedTypes[0]
        activeTab = firstAllowed
      }
    } catch (e) {
      error = e.message
    } finally {
      loading = false
    }
  }

  // Discover on mount
  onMount(() => {
    discover()
  })

  function filteredContainers() {
    if (!search) return containers
    const q = search.toLowerCase()
    return containers.filter(
      (c) => c.name.toLowerCase().includes(q) || (c.settings?.image || '').toLowerCase().includes(q),
    )
  }

  function filteredVMs() {
    if (!search) return vms
    const q = search.toLowerCase()
    return vms.filter((v) => v.name.toLowerCase().includes(q))
  }

  let customFolders = $derived(folders.filter(f => f.settings?.preset !== 'flash'))
  let flashItems = $derived(folders.filter(f => f.settings?.preset === 'flash'))

  function filteredFolders() {
    if (!search) return customFolders
    const q = search.toLowerCase()
    return customFolders.filter((f) => f.name.toLowerCase().includes(q) || (f.settings?.path || '').toLowerCase().includes(q))
  }

  function filteredFlash() {
    if (!search) return flashItems
    const q = search.toLowerCase()
    return flashItems.filter((f) => f.name.toLowerCase().includes(q))
  }

  function filteredPlugins() {
    if (!search) return plugins
    const q = search.toLowerCase()
    return plugins.filter(
      (p) => p.name.toLowerCase().includes(q) || (p.settings?.display_name || '').toLowerCase().includes(q),
    )
  }

  function filteredZFS() {
    if (!search) return zfsDatasets
    const q = search.toLowerCase()
    return zfsDatasets.filter((d) => d.name.toLowerCase().includes(q))
  }

  function isSelected(type, name) {
    return selected.has(`${type}:${name}`)
  }

  function toggle(type, item) {
    const _key = `${type}:${item.name}`
    if (selected.has(_key)) {
      selected.delete(_key)
    } else {
      const initialSettings = { ...(item.settings || {}) }
      if (type === 'container') {
        initialSettings.appdata_only = true
      }
      selected.set(_key, {
        item_type: type,
        item_name: item.name,
        item_id: item.settings?.id || item.name,
        settings: JSON.stringify(initialSettings),
      })
    }
    emitChange()
  }

  function selectAll(type) {
    let list, itemType = type
    if (type === 'flash') {
      list = filteredFlash()
      itemType = 'folder'
    } else if (type === 'container') {
      list = filteredContainers()
    } else if (type === 'vm') {
      list = filteredVMs()
    } else if (type === 'plugin') {
      list = filteredPlugins()
    } else if (type === 'zfs') {
      list = filteredZFS()
    } else {
      list = filteredFolders()
    }
    if (itemType === 'container') list = selectableContainers(list)
    const allSelected = list.every((it) => selected.has(`${itemType}:${it.name}`))
    for (const it of list) {
      const key = `${itemType}:${it.name}`
      if (allSelected) {
        selected.delete(key)
      } else {
        const initialSettings = { ...(it.settings || {}) }
        if (itemType === 'container') {
          initialSettings.appdata_only = true
        }
        selected.set(key, {
          item_type: itemType,
          item_name: it.name,
          item_id: it.settings?.id || it.name,
          settings: JSON.stringify(initialSettings),
        })
      }
    }
    emitChange()
  }

  async function addCustomFolder() {
	const path = customFolderPath.trim()
	customFolderError = ''
	if (!path) return
	customFolderChecking = true
	try {
	  const result = await api.pathExists(path)
	  if (customFolderPath.trim() !== path) return
	  if (!result?.exists || !result?.is_dir) {
		customFolderError = 'Choose an existing folder under /mnt, /boot, or a discovered ZFS mountpoint.'
		return
	  }
	} catch {
	  if (customFolderPath.trim() === path) {
		customFolderError = 'Could not validate this folder. Check the connection and try again.'
	  }
	  return
	} finally {
	  customFolderChecking = false
	}
	if (customFolderPath.trim() !== path) return
	const samePath = (it) => it.item_type === 'folder' && itemPath(it).replace(/\/+$/, '') === path.replace(/\/+$/, '')
	if (Array.from(selected.values()).some(samePath)) {
	  customFolderError = 'This folder is already selected.'
	  return
	}
	const name = customFolderName(path)
    const fKey = `folder:${name}`
    selected.set(fKey, {
      item_type: 'folder',
      item_name: name,
	  item_id: path,
	  settings: JSON.stringify({ path, preset: '' }),
    })
    // PathBrowser only exposes paths under allowed roots that already
    // exist, so we can pre-populate as exists=true and skip the probe.
    customFolderExists.set(fKey, true)
    customFolderPath = ''
    showAddFolder = false
    emitChange()
  }

  function removeItem(key) {
    selected.delete(key)
    emitChange()
  }

  function emitChange() {
    const arr = Array.from(selected.values()).map((it, i) => ({ ...it, sort_order: i }))
    items = arr
    onchange(arr)
  }

  function moveItem(fromIdx, toIdx) {
    const arr = Array.from(selected.entries())
    const [moved] = arr.splice(fromIdx, 1)
    arr.splice(toIdx, 0, moved)
    selected.clear()
    for (const [k, v] of arr) {
      selected.set(k, v)
    }
    emitChange()
  }

  let selectedCount = $derived(selected.size)
  let containerCount = $derived(
    Array.from(selected.values()).filter((i) => i.item_type === 'container').length,
  )
  let vmCount = $derived(Array.from(selected.values()).filter((i) => i.item_type === 'vm').length)
  let folderCount = $derived(
    Array.from(selected.values()).filter((i) => i.item_type === 'folder' && safeParseSettings(i.settings).preset !== 'flash').length,
  )
  let flashCount = $derived(
    Array.from(selected.values()).filter((i) => i.item_type === 'folder' && safeParseSettings(i.settings).preset === 'flash').length,
  )
  let pluginCount = $derived(Array.from(selected.values()).filter((i) => i.item_type === 'plugin').length)
  let zfsCount = $derived(Array.from(selected.values()).filter((i) => i.item_type === 'zfs').length)
  let selectedArray = $derived(Array.from(selected.entries()))

  // Set of all live inventory keys for stale detection
  let inventoryKeys = $derived(new Set([
    ...containers.map(c => `container:${c.name}`),
    ...vms.map(v => `vm:${v.name}`),
    ...folders.map(f => `folder:${f.name}`),
    ...plugins.map(p => `plugin:${p.name}`),
    ...zfsDatasets.map(d => `zfs:${d.name}`),
  ]))

  function isStaleItem(key) {
    const item = selected.get(key)
    if (item?.item_type === 'folder') {
      const s = safeParseSettings(item.settings)
      // Custom folders (no preset) aren't in /api/v1/folders, so the
      // inventory check would always fire. Use the path-exists probe
      // result instead – undefined means "not yet checked", treat as
      // healthy to avoid a false-alarm flash.
      if (!s.preset) {
        const present = customFolderExists.get(key)
        return present === false
      }
    }
    return !inventoryKeys.has(key)
  }
</script>

<div class="space-y-3">
  {#if droppedDuplicates.length > 0}
    <InlineNotice tone="warning">
      Left out because another selected item has the same name: {droppedDuplicates.join(', ')}. Its backups were stored in the same folder and replaced each other. Add it again to give it a name of its own, then save the job.
    </InlineNotice>
  {/if}
  {#if loading}
    <div class="flex items-center justify-center py-8">
      <Spinner size="md" />
      <span class="ml-2 text-sm text-text-muted">Discovering items...</span>
    </div>
  {:else if error}
    <div class="px-4 py-3 bg-danger/10 border border-danger/30 rounded-lg text-sm text-danger">
      Failed to discover items: {error}
      <button onclick={discover} class="ml-2 underline hover:no-underline">Retry</button>
    </div>
  {:else if allowedTypes && allowedTypes.length === 0}
    <p class="text-sm text-text-muted py-6 text-center">Select a backup type above to choose items.</p>
  {:else}
    <!-- Tabs (hidden when single type selected) -->
    {#if !singleTab}
    <div class="flex items-center gap-1 border-b border-border">
    <div role="tablist" aria-label="Item types" tabindex="-1" onkeydown={onTabKeydown} class="flex items-center gap-1 overflow-x-auto min-w-0">
      {#if containersAvailable && isTabAllowed('containers')}
        <button
          type="button"
          role="tab"
          id="{uid}-tab-containers"
          aria-selected={activeTab === 'containers'}
          aria-controls="{uid}-panel"
          tabindex={activeTab === 'containers' ? 0 : -1}
          onclick={() => (activeTab = 'containers')}
          class="px-4 py-2.5 max-lg:min-h-11 text-sm font-medium border-b-2 transition-colors {activeTab === 'containers'
            ? 'border-vault text-vault-text'
            : 'border-transparent text-text-muted hover:text-text'}"
        >
          Containers
          {#if containerCount > 0}
            <span class="ml-1.5 px-1.5 py-0.5 bg-vault/20 text-vault-text text-xs rounded-full"
              >{containerCount}</span
            >
          {/if}
        </button>
      {/if}
      {#if vmsAvailable && isTabAllowed('vms')}
        <button
          type="button"
          role="tab"
          id="{uid}-tab-vms"
          aria-selected={activeTab === 'vms'}
          aria-controls="{uid}-panel"
          tabindex={activeTab === 'vms' ? 0 : -1}
          onclick={() => (activeTab = 'vms')}
          class="px-4 py-2.5 max-lg:min-h-11 text-sm font-medium border-b-2 transition-colors {activeTab === 'vms'
            ? 'border-vault text-vault-text'
            : 'border-transparent text-text-muted hover:text-text'}"
        >
          Virtual Machines
          {#if vmCount > 0}
            <span class="ml-1.5 px-1.5 py-0.5 bg-vault/20 text-vault-text text-xs rounded-full"
              >{vmCount}</span
            >
          {/if}
        </button>
      {/if}
      {#if foldersAvailable && isTabAllowed('folders')}
        <button
          type="button"
          role="tab"
          id="{uid}-tab-folders"
          aria-selected={activeTab === 'folders'}
          aria-controls="{uid}-panel"
          tabindex={activeTab === 'folders' ? 0 : -1}
          onclick={() => (activeTab = 'folders')}
          class="px-4 py-2.5 max-lg:min-h-11 text-sm font-medium border-b-2 transition-colors {activeTab === 'folders'
            ? 'border-vault text-vault-text'
            : 'border-transparent text-text-muted hover:text-text'}"
        >
          Folders
          {#if folderCount > 0}
            <span class="ml-1.5 px-1.5 py-0.5 bg-vault/20 text-vault-text text-xs rounded-full"
              >{folderCount}</span
            >
          {/if}
        </button>
      {/if}
      {#if flashItems.length > 0 && isTabAllowed('flash')}
        <button
          type="button"
          role="tab"
          id="{uid}-tab-flash"
          aria-selected={activeTab === 'flash'}
          aria-controls="{uid}-panel"
          tabindex={activeTab === 'flash' ? 0 : -1}
          onclick={() => (activeTab = 'flash')}
          class="px-4 py-2.5 max-lg:min-h-11 text-sm font-medium border-b-2 transition-colors {activeTab === 'flash'
            ? 'border-vault text-vault-text'
            : 'border-transparent text-text-muted hover:text-text'}"
        >
          Flash Drive
          {#if flashCount > 0}
            <span class="ml-1.5 px-1.5 py-0.5 bg-vault/20 text-vault-text text-xs rounded-full"
              >{flashCount}</span
            >
          {/if}
        </button>
      {/if}
      {#if pluginsAvailable && isTabAllowed('plugins')}
        <button
          type="button"
          role="tab"
          id="{uid}-tab-plugins"
          aria-selected={activeTab === 'plugins'}
          aria-controls="{uid}-panel"
          tabindex={activeTab === 'plugins' ? 0 : -1}
          onclick={() => (activeTab = 'plugins')}
          class="px-4 py-2.5 max-lg:min-h-11 text-sm font-medium border-b-2 transition-colors {activeTab === 'plugins'
            ? 'border-vault text-vault-text'
            : 'border-transparent text-text-muted hover:text-text'}"
        >
          Plugins
          {#if pluginCount > 0}
            <span class="ml-1.5 px-1.5 py-0.5 bg-vault/20 text-vault-text text-xs rounded-full"
              >{pluginCount}</span
            >
          {/if}
        </button>
      {/if}
      {#if zfsAvailable && isTabAllowed('zfs')}
        <button
          type="button"
          role="tab"
          id="{uid}-tab-zfs"
          aria-selected={activeTab === 'zfs'}
          aria-controls="{uid}-panel"
          tabindex={activeTab === 'zfs' ? 0 : -1}
          onclick={() => (activeTab = 'zfs')}
          class="px-4 py-2.5 max-lg:min-h-11 text-sm font-medium border-b-2 transition-colors {activeTab === 'zfs'
            ? 'border-vault text-vault-text'
            : 'border-transparent text-text-muted hover:text-text'}"
        >
          ZFS Datasets
          {#if zfsCount > 0}
            <span class="ml-1.5 px-1.5 py-0.5 bg-vault/20 text-vault-text text-xs rounded-full"
              >{zfsCount}</span
            >
          {/if}
        </button>
      {/if}
    </div>
      <div class="flex-1"></div>
      <span class="text-xs text-text-muted pr-2 shrink-0">{selectedCount} selected</span>
    </div>
    {/if}

    <div id="{uid}-panel" role={singleTab ? undefined : 'tabpanel'} aria-labelledby={singleTab ? undefined : `${uid}-tab-${activeTab}`} class="space-y-3">

    <!-- Search -->
    <div class="relative">
      <svg
        aria-hidden="true"
        class="absolute left-3 top-1/2 -translate-y-1/2 w-4 h-4 text-text-dim"
        fill="none"
        viewBox="0 0 24 24"
        stroke="currentColor"
        ><path
          stroke-linecap="round"
          stroke-linejoin="round"
          stroke-width="2"
          d={ICONS.search}
        /></svg
      >
      <input
        type="search"
        aria-label="Search {activeTab === 'containers' ? 'containers' : activeTab === 'vms' ? 'VMs' : activeTab === 'plugins' ? 'plugins' : activeTab === 'flash' ? 'flash drive' : activeTab === 'zfs' ? 'ZFS datasets' : 'folders'}"
        bind:value={search}
        placeholder="Search {activeTab === 'containers' ? 'containers' : activeTab === 'vms' ? 'VMs' : activeTab === 'plugins' ? 'plugins' : activeTab === 'flash' ? 'flash drive' : activeTab === 'zfs' ? 'ZFS datasets' : 'folders'}..."
        class="w-full bg-surface-3 border border-border rounded-lg pl-10 pr-3 py-2 max-lg:min-h-11 text-sm text-text placeholder-text-muted focus:outline-none focus:ring-2 focus:ring-vault/50"
      />
    </div>

    <!-- Item list -->
    {#if activeTab === 'containers' && containersAvailable}
      {@const filtered = filteredContainers()}
      {@const selectable = selectableContainers(filtered)}
      {#if filtered.length > 0}
        <!-- Select all -->
        <button
          type="button"
          onclick={() => selectAll('container')}
          class="text-xs text-vault-text hover:underline transition-colors"
        >
          {selectable.length > 0 && selectable.every((c) => isSelected('container', c.name)) ? 'Deselect all' : 'Select all'} ({selectable.length})
        </button>
        <div class="space-y-1 max-h-64 overflow-y-auto pr-1">
          {#each filtered as container (container.name)}
            {@const sel = isSelected('container', container.name)}
            {@const blocked = sel ? '' : blockedReason(container.name)}
            <button
              type="button"
              aria-pressed={sel}
              disabled={!!blocked}
              aria-describedby={blocked ? `${uid}-blocked-${container.name}` : undefined}
              onclick={() => toggle('container', container)}
              class="w-full flex items-center gap-3 px-3 py-2.5 rounded-lg border transition-colors text-left disabled:opacity-60 disabled:cursor-not-allowed {sel
                ? 'border-vault/50 bg-vault/5'
                : 'border-border hover:border-border-hover bg-surface-3/50'}"
            >
              <div
                class="w-5 h-5 rounded border-2 flex items-center justify-center shrink-0 transition-colors {sel
                  ? 'bg-vault border-vault'
                  : 'border-border'}"
              >
                {#if sel}
                  <svg aria-hidden="true" class="w-3 h-3 text-on-vault" fill="none" viewBox="0 0 24 24" stroke="currentColor"
                    ><path
                      stroke-linecap="round"
                      stroke-linejoin="round"
                      stroke-width="3"
                      d={ICONS.check}
                    /></svg
                  >
                {/if}
              </div>
              <ItemIcon type="container" name={container.name} hasIcon={container.has_icon === true} size="md" />
              <div class="flex-1 min-w-0">
                <div class="text-sm font-medium text-text truncate">{container.name}</div>
                <div class="text-xs text-text-muted truncate">
                  {container.settings?.image || 'Unknown image'}
                </div>
                {#if blocked}
                  <div id="{uid}-blocked-{container.name}" class="text-xs text-warning">{blocked}</div>
                {/if}
              </div>
              <span
                class="text-xs px-2 py-0.5 rounded-full shrink-0 {container.settings?.state === 'running'
                  ? 'bg-success/15 text-success'
                  : 'bg-warning/15 text-warning'}"
              >
                {container.settings?.state || 'unknown'}
              </span>
            </button>
          {/each}
        </div>
      {:else}
        <p class="text-sm text-text-muted py-4 text-center">
          {search ? 'No containers match your search' : 'No containers found'}
        </p>
      {/if}
    {:else if activeTab === 'vms' && vmsAvailable}
      {@const filtered = filteredVMs()}
      {#if filtered.length > 0}
        <button
          type="button"
          onclick={() => selectAll('vm')}
          class="text-xs text-vault-text hover:underline transition-colors"
        >
          {filtered.every((v) => isSelected('vm', v.name)) ? 'Deselect all' : 'Select all'} ({filtered.length})
        </button>
        <div class="space-y-1 max-h-64 overflow-y-auto pr-1">
          {#each filtered as vm (vm.name)}
            {@const sel = isSelected('vm', vm.name)}
            <button
              type="button"
              aria-pressed={sel}
              onclick={() => toggle('vm', vm)}
              class="w-full flex items-center gap-3 px-3 py-2.5 rounded-lg border transition-colors text-left {sel
                ? 'border-vault/50 bg-vault/5'
                : 'border-border hover:border-border-hover bg-surface-3/50'}"
            >
              <div
                class="w-5 h-5 rounded border-2 flex items-center justify-center shrink-0 transition-colors {sel
                  ? 'bg-vault border-vault'
                  : 'border-border'}"
              >
                {#if sel}
                  <svg aria-hidden="true" class="w-3 h-3 text-on-vault" fill="none" viewBox="0 0 24 24" stroke="currentColor"
                    ><path
                      stroke-linecap="round"
                      stroke-linejoin="round"
                      stroke-width="3"
                      d={ICONS.check}
                    /></svg
                  >
                {/if}
              </div>
              <ItemIcon type="vm" name={vm.name} hasIcon={vm.has_icon === true} size="md" />
              <div class="flex-1 min-w-0">
                <div class="text-sm font-medium text-text truncate">{vm.name}</div>
                <div class="text-xs text-text-muted">Virtual Machine</div>
              </div>
              <span
                class="text-xs px-2 py-0.5 rounded-full shrink-0 {vm.settings?.state === 'running'
                  ? 'bg-success/15 text-success'
                  : 'bg-surface-3 text-text-muted'}"
              >
                {vm.settings?.state || 'shutoff'}
              </span>
            </button>
          {/each}
        </div>
      {:else}
        <p class="text-sm text-text-muted py-4 text-center">
          {search ? 'No VMs match your search' : 'No virtual machines found'}
        </p>
      {/if}
    {:else if activeTab === 'folders' && foldersAvailable}
      {@const filtered = filteredFolders()}
      <div class="flex items-center justify-between mb-1">
        {#if filtered.length > 0}
          <button
            type="button"
            onclick={() => selectAll('folder')}
            class="text-xs text-vault-text hover:underline transition-colors"
          >
            {filtered.every((f) => isSelected('folder', f.name)) ? 'Deselect all' : 'Select all'} ({filtered.length})
          </button>
        {:else}
          <span></span>
        {/if}
        <button
          type="button"
          onclick={() => (showAddFolder = !showAddFolder)}
          class="text-xs text-vault-text hover:underline transition-colors flex items-center gap-1"
        >
          <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.plus}/></svg>
          Add Custom Folder
        </button>
      </div>
      {#if showAddFolder}
        <div class="bg-surface-3/50 border border-border rounded-lg p-3 mb-2 space-y-2">
          <p class="text-xs text-text-muted">Browse to a folder on the server to add it as a backup item.</p>
		  <PathBrowser bind:value={customFolderPath} label="Custom folder path" />
		  {#if customFolderError}<p class="text-xs text-danger" role="alert">{customFolderError}</p>{/if}
		  <div class="flex justify-end gap-2">
            <button type="button" onclick={() => (showAddFolder = false)} class="px-3 py-1.5 text-xs text-text-muted hover:text-text bg-surface-3 rounded-lg">Cancel</button>
			<button type="button" onclick={addCustomFolder} disabled={!customFolderPath.trim() || customFolderChecking} class="px-3 py-1.5 text-xs text-on-vault bg-vault hover:bg-vault-dark rounded-lg disabled:opacity-40">{customFolderChecking ? 'Checking...' : 'Add Folder'}</button>
          </div>
        </div>
      {/if}
      {#if filtered.length > 0}
        <div class="space-y-1 max-h-64 overflow-y-auto pr-1">
          {#each filtered as folder (folder.name)}
            {@const sel = isSelected('folder', folder.name)}
            <button
              type="button"
              aria-pressed={sel}
              onclick={() => toggle('folder', folder)}
              class="w-full flex items-center gap-3 px-3 py-2.5 rounded-lg border transition-colors text-left {sel
                ? 'border-vault/50 bg-vault/5'
                : 'border-border hover:border-border-hover bg-surface-3/50'}"
            >
              <div
                class="w-5 h-5 rounded border-2 flex items-center justify-center shrink-0 transition-colors {sel
                  ? 'bg-vault border-vault'
                  : 'border-border'}"
              >
                {#if sel}
                  <svg aria-hidden="true" class="w-3 h-3 text-on-vault" fill="none" viewBox="0 0 24 24" stroke="currentColor"
                    ><path stroke-linecap="round" stroke-linejoin="round" stroke-width="3" d={ICONS.check} /></svg
                  >
                {/if}
              </div>
              <div class="flex-1 min-w-0">
                <div class="text-sm font-medium text-text truncate">{folder.name}</div>
                <div class="text-xs text-text-muted truncate" title={folder.settings?.path || ''}>{folder.settings?.path || ''}</div>
              </div>
              {#if folder.settings?.preset}
                <span class="text-xs px-2 py-0.5 rounded-full shrink-0 bg-hue-amber-bg/15 text-hue-amber">{folder.settings.preset}</span>
              {/if}
            </button>
          {/each}
        </div>
      {:else if !showAddFolder}
        <p class="text-sm text-text-muted py-4 text-center">
          {#if search}
            No folders match your search.
          {:else}
            No preset folders to choose from on this system.
            Click <span class="text-vault-text font-medium">Add Custom Folder</span> above to pick any
            path under <code class="text-xs">/mnt</code> or <code class="text-xs">/boot</code>.
          {/if}
        </p>
      {/if}
    {:else if activeTab === 'flash'}
      {@const filtered = filteredFlash()}
      {#if filtered.length > 0}
        <button
          type="button"
          onclick={() => selectAll('flash')}
          class="text-xs text-vault-text hover:underline transition-colors"
        >
          {filtered.every((f) => isSelected('folder', f.name)) ? 'Deselect all' : 'Select all'} ({filtered.length})
        </button>
        <div class="space-y-1 max-h-64 overflow-y-auto pr-1">
          {#each filtered as flash (flash.name)}
            {@const sel = isSelected('folder', flash.name)}
            <button
              type="button"
              aria-pressed={sel}
              onclick={() => toggle('folder', flash)}
              class="w-full flex items-center gap-3 px-3 py-2.5 rounded-lg border transition-colors text-left {sel
                ? 'border-vault/50 bg-vault/5'
                : 'border-border hover:border-border-hover bg-surface-3/50'}"
            >
              <div
                class="w-5 h-5 rounded border-2 flex items-center justify-center shrink-0 transition-colors {sel
                  ? 'bg-vault border-vault'
                  : 'border-border'}"
              >
                {#if sel}
                  <svg aria-hidden="true" class="w-3 h-3 text-on-vault" fill="none" viewBox="0 0 24 24" stroke="currentColor"
                    ><path stroke-linecap="round" stroke-linejoin="round" stroke-width="3" d={ICONS.check} /></svg
                  >
                {/if}
              </div>
              <div class="flex-1 min-w-0">
                <div class="text-sm font-medium text-text truncate">{flash.name}</div>
                <div class="text-xs text-text-muted truncate">{flash.settings?.path || '/boot'}</div>
              </div>
              <span class="text-xs px-2 py-0.5 rounded-full shrink-0 bg-hue-amber-bg/15 text-hue-amber">USB boot drive</span>
            </button>
          {/each}
        </div>
      {:else}
        <p class="text-sm text-text-muted py-4 text-center">
          {search ? 'No flash drive matches your search' : 'Flash drive not detected'}
        </p>
      {/if}
    {:else if activeTab === 'plugins' && pluginsAvailable}
      {@const filtered = filteredPlugins()}
      {#if filtered.length > 0}
        <button
          type="button"
          onclick={() => selectAll('plugin')}
          class="text-xs text-vault-text hover:underline transition-colors"
        >
          {filtered.every((p) => isSelected('plugin', p.name)) ? 'Deselect all' : 'Select all'} ({filtered.length})
        </button>
        <div class="space-y-1 max-h-64 overflow-y-auto pr-1">
          {#each filtered as plugin (plugin.name)}
            {@const sel = isSelected('plugin', plugin.name)}
            <button
              type="button"
              aria-pressed={sel}
              onclick={() => toggle('plugin', plugin)}
              class="w-full flex items-center gap-3 px-3 py-2.5 rounded-lg border transition-colors text-left {sel
                ? 'border-vault/50 bg-vault/5'
                : 'border-border hover:border-border-hover bg-surface-3/50'}"
            >
              <div
                class="w-5 h-5 rounded border-2 flex items-center justify-center shrink-0 transition-colors {sel
                  ? 'bg-vault border-vault'
                  : 'border-border'}"
              >
                {#if sel}
                  <svg aria-hidden="true" class="w-3 h-3 text-on-vault" fill="none" viewBox="0 0 24 24" stroke="currentColor"
                    ><path stroke-linecap="round" stroke-linejoin="round" stroke-width="3" d={ICONS.check} /></svg
                  >
                {/if}
              </div>
              <div class="flex-1 min-w-0">
                <div class="text-sm font-medium text-text truncate">{plugin.settings?.display_name || plugin.name}</div>
                <div class="text-xs text-text-muted">Unraid Plugin</div>
              </div>
              {#if plugin.settings?.has_config}
                <span class="text-xs px-2 py-0.5 rounded-full shrink-0 bg-hue-blue-bg/15 text-hue-blue">config</span>
              {:else}
                <span class="text-xs px-2 py-0.5 rounded-full shrink-0 bg-surface-4 text-text-muted" title="This plugin has no configuration folder, so only its installer is backed up">installer only</span>
              {/if}
            </button>
          {/each}
        </div>
      {:else}
        <p class="text-sm text-text-muted py-4 text-center">
          {search ? 'No plugins match your search' : 'No plugins found'}
        </p>
      {/if}
    {:else if activeTab === 'zfs' && zfsAvailable}
      {@const filtered = filteredZFS()}
      {#if filtered.length > 0}
        <button
          type="button"
          onclick={() => selectAll('zfs')}
          class="text-xs text-vault-text hover:underline transition-colors"
        >
          {filtered.every((d) => isSelected('zfs', d.name)) ? 'Deselect all' : 'Select all'} ({filtered.length})
        </button>
        <div class="space-y-1 max-h-64 overflow-y-auto pr-1">
          {#each filtered as dataset (dataset.name)}
            {@const sel = isSelected('zfs', dataset.name)}
            <button
              type="button"
              aria-pressed={sel}
              onclick={() => toggle('zfs', dataset)}
              class="w-full flex items-center gap-3 px-3 py-2.5 rounded-lg border transition-colors text-left {sel
                ? 'border-vault/50 bg-vault/5'
                : 'border-border hover:border-border-hover bg-surface-3/50'}"
            >
              <div
                class="w-5 h-5 rounded border-2 flex items-center justify-center shrink-0 transition-colors {sel
                  ? 'bg-vault border-vault'
                  : 'border-border'}"
              >
                {#if sel}
                  <svg aria-hidden="true" class="w-3 h-3 text-on-vault" fill="none" viewBox="0 0 24 24" stroke="currentColor"
                    ><path stroke-linecap="round" stroke-linejoin="round" stroke-width="3" d={ICONS.check} /></svg
                  >
                {/if}
              </div>
              <div class="flex-1 min-w-0">
                <div class="text-sm font-medium text-text truncate">{dataset.name}</div>
                <div class="text-xs text-text-muted truncate">
                  {dataset.settings?.type === 'volume' ? 'ZFS Volume' : 'ZFS Filesystem'}
                  {#if dataset.settings?.mountpoint}
                    – {dataset.settings.mountpoint}
                  {/if}
                </div>
              </div>
              {#if dataset.settings?.used}
                <span class="text-xs px-2 py-0.5 rounded-full shrink-0 bg-hue-blue-bg/15 text-hue-blue">
                  {dataset.settings.used}
                </span>
              {/if}
            </button>
          {/each}
        </div>
      {:else}
        <p class="text-sm text-text-muted py-4 text-center">
          {search ? 'No ZFS datasets match your search' : 'No ZFS datasets found'}
        </p>
      {/if}
    {:else}
      <p class="text-sm text-text-muted py-4 text-center">
        {activeTab === 'containers' ? 'Docker service not available' : activeTab === 'vms' ? 'Virtual Machine service not available' : activeTab === 'plugins' ? 'Plugins not available' : activeTab === 'flash' ? 'Flash drive not available' : activeTab === 'zfs' ? 'ZFS is not available' : 'No folders available'}
      </p>
    {/if}

    </div>

    <!-- Selected Items Order -->
    {#if selectedCount > 0}
      <div class="mt-4 pt-3 border-t border-border">
        <p class="text-xs font-medium text-text-muted mb-2">{selectedCount > 1 ? 'Backup Order (drag to reorder)' : 'Selected Items'}</p>
        <div class="space-y-1" role="list">
          {#each selectedArray as [key, item], idx (key)}
            {@const stale = !loading && isStaleItem(key)}
            <div
              class="flex items-center gap-2 px-3 py-2 rounded-lg bg-surface-3/50 border text-sm {stale ? 'border-warning/40' : 'border-border'} {dragIndex === idx ? 'opacity-50' : ''}"
              draggable="true"
              ondragstart={() => (dragIndex = idx)}
              ondragover={(e) => e.preventDefault()}
              ondrop={() => { if (dragIndex >= 0 && dragIndex !== idx) moveItem(dragIndex, idx); dragIndex = -1 }}
              ondragend={() => (dragIndex = -1)}
              role="listitem"
            >
              <svg aria-hidden="true" class="w-4 h-4 text-text-dim cursor-grab shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M4 8h16M4 16h16"/></svg>
              <span class="text-xs px-1.5 py-0.5 rounded bg-surface-4 text-text-muted shrink-0">{item.item_type}</span>
              <span class="text-text truncate" title={itemDisplayLabel(item)}>{itemDisplayLabel(item)}</span>
              {#if stale}
                <span class="flex items-center gap-1 text-xs text-warning shrink-0" title="This item no longer exists on the system">
                  <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg>
                  Not found
                </span>
              {/if}
              <div class="ml-auto flex items-center gap-1 shrink-0">
                {#if selectedCount > 1}
                  <button
                    type="button"
                    onclick={() => { if (idx > 0) moveItem(idx, idx - 1) }}
                    disabled={idx === 0}
                    class="hit-target text-text-dim hover:text-text disabled:opacity-30"
                    aria-label="Move up"
                  >
                    <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronUp}/></svg>
                  </button>
                  <button
                    type="button"
                    onclick={() => { if (idx < selectedArray.length - 1) moveItem(idx, idx + 1) }}
                    disabled={idx === selectedArray.length - 1}
                    class="hit-target text-text-dim hover:text-text disabled:opacity-30"
                    aria-label="Move down"
                  >
                    <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronDown}/></svg>
                  </button>
                {/if}
                <button
                  type="button"
                  onclick={() => removeItem(key)}
                  class="hit-target text-text-dim hover:text-danger transition-colors"
                  aria-label="Remove {itemDisplayLabel(item)}"
                  title="Remove from backup job"
                >
                  <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.close}/></svg>
                </button>
              </div>
            </div>
          {/each}
        </div>
      </div>
    {/if}
  {/if}
</div>
