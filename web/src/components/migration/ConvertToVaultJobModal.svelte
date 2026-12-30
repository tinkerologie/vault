<script>
  import { api } from '../../lib/api.js'
  import { targetRefusal } from '../../lib/supports.js'
  import { isReadOnlyLegacyDestination } from '../../lib/imported-history.js'
  import {
    buildChecklistItems,
    defaultCheckedMap,
    destinationOverlapsRoots,
    getSelectedItemKeys,
    sessionHasConfig,
    validateDestPathAgainstRoots,
  } from '../../lib/migration-checklist.js'
  import Modal from '../Modal.svelte'
  import StorageForm from '../StorageForm.svelte'

  let {
    show = false,
    session = null,
    scheduleKey = '',
    onclose = null,
    onconverted = null,
  } = $props()

  let loadedDestinations = $state([])
  let loadingDestinations = $state(false)
  let scheduleConfigs = $state({})
  let submitting = $state(false)
  let localError = $state('')
  let conflicts = $state([])
  let showCreateDestModal = $state(false)
  let createDestScheduleKey = $state('')
  let createDestError = $state('')

  const allSchedules = $derived(session?.schedules ?? [])
  const hasConfig = $derived(sessionHasConfig(session))
  const legacySourceRoots = $derived(
    allSchedules.map((sc) => (sc?.source_root || '').trim()).filter(Boolean),
  )

  const targetSchedules = $derived.by(() => {
    if (!session) return []
    if (scheduleKey) {
      return allSchedules.filter((sc) => sc.schedule_key === scheduleKey)
    }
    const unconverted = allSchedules.filter((sc) => !(sc.production_job_id > 0))
    return unconverted.length > 0 ? unconverted : allSchedules
  })

  const writableDestinations = $derived(
    loadedDestinations.filter((d) => !isReadOnlyLegacyDestination(d) && !targetRefusal(d, 'primary', { items: [{ item_type: 'container' }] })),
  )

  const usableTargetSchedules = $derived(
    targetSchedules.filter((sc) => buildChecklistItems(sc).length > 0),
  )

  const allTargetSchedulesEmpty = $derived(
    targetSchedules.length > 0 && usableTargetSchedules.length === 0,
  )

  let initKey = ''

  $effect(() => {
    if (!show || !session) {
      initKey = ''
      return
    }
    const key = `${session.id}:${scheduleKey}:${targetSchedules.map((s) => s.schedule_key).join(',')}`
    if (key === initKey) return
    initKey = key

    localError = ''
    conflicts = []
    const next = {}
    for (const sc of targetSchedules) {
      next[sc.schedule_key] = {
        jobName: sc.proposed_production_job_name || 'AppData Backup',
        destinationChoice: '',
        checkedItems: defaultCheckedMap(sc),
      }
    }
    scheduleConfigs = next
    void loadDestinations()
  })

  async function loadDestinations() {
    loadingDestinations = true
    try {
      const res = await api.listStorage()
      loadedDestinations = Array.isArray(res) ? res : (res?.destinations ?? [])
    } catch {
      loadedDestinations = []
    } finally {
      loadingDestinations = false
    }
  }

  function updateConfig(key, patch) {
    const cur = scheduleConfigs[key] || {}
    scheduleConfigs = {
      ...scheduleConfigs,
      [key]: { ...cur, ...patch },
    }
    localError = ''
    conflicts = []
  }

  function toggleItem(key, itemKey) {
    const cur = scheduleConfigs[key] || {}
    const checkedItems = { ...(cur.checkedItems || {}) }
    checkedItems[itemKey] = !checkedItems[itemKey]
    updateConfig(key, { checkedItems })
  }

  function setAllItems(sc, checked) {
    const map = {}
    for (const item of buildChecklistItems(sc)) {
      map[item.key] = checked
    }
    updateConfig(sc.schedule_key, { checkedItems: map })
  }

  function openCreateDest(key) {
    createDestScheduleKey = key
    createDestError = ''
    showCreateDestModal = true
  }

  function closeCreateDest() {
    showCreateDestModal = false
    createDestScheduleKey = ''
    createDestError = ''
  }

  function handleDestinationCreated(created) {
    if (created && created.id) {
      const exists = loadedDestinations.some((d) => d.id === created.id)
      loadedDestinations = exists
        ? loadedDestinations.map((d) => (d.id === created.id ? created : d))
        : [...loadedDestinations, created]
      // A Destination that cannot hold this Job is not in the list (#1118).
      if (createDestScheduleKey && writableDestinations.some((d) => d.id === created.id)) {
        updateConfig(createDestScheduleKey, { destinationChoice: String(created.id) })
      }
    }
    closeCreateDest()
  }

  function handleClose() {
    if (submitting) return
    onclose?.()
  }

  async function handleSubmit(e) {
    e.preventDefault()
    if (!session || submitting) return
    localError = ''
    conflicts = []

    const usableTargetKeys = new Set(usableTargetSchedules.map((sc) => sc.schedule_key))
    if (usableTargetKeys.size === 0) {
      localError = 'No convertible items were found for any selected schedule.'
      return
    }
    const payloadSchedules = []

    for (const sc of allSchedules) {
      if (!usableTargetKeys.has(sc.schedule_key)) {
        payloadSchedules.push({
          schedule_key: sc.schedule_key,
          mode: 'skip',
        })
        continue
      }

      const cfg = scheduleConfigs[sc.schedule_key] || {}
      const jobName = (cfg.jobName || '').trim()
      if (!jobName) {
        localError = `Enter a Vault Job name for "${sc.label || sc.schedule_key}".`
        return
      }

      const destId = Number(cfg.destinationChoice)
      if (!destId) {
        localError = `Select a writable Destination for "${sc.label || sc.schedule_key}" or create a new one.`
        return
      }

      const chosenDest = writableDestinations.find((d) => d.id === destId)
      if (chosenDest && destinationOverlapsRoots(chosenDest, legacySourceRoots)) {
        localError = `Destination "${chosenDest.name}" overlaps the AppData Backup source folder. Choose a different Destination.`
        return
      }

      const selectedItemKeys = getSelectedItemKeys(sc, cfg.checkedItems)
      if (!selectedItemKeys || selectedItemKeys.length === 0) {
        localError =
          selectedItemKeys === null
            ? `No convertible items were found for "${sc.label || sc.schedule_key}".`
            : `Select at least one item to include for "${sc.label || sc.schedule_key}".`
        return
      }

      const entry = {
        schedule_key: sc.schedule_key,
        mode: 'create_new',
        production_job_name: jobName,
        destination_id: destId,
      }
      if (selectedItemKeys !== null) {
        entry.selected_item_keys = selectedItemKeys
      }
      payloadSchedules.push(entry)
    }

    submitting = true
    try {
      const res = await api.reconstructMigrationJobs(session.id, { schedules: payloadSchedules })
      if (res?.conflicts?.length > 0) {
        conflicts = res.conflicts
        return
      }
      onconverted?.(res)
      onclose?.()
    } catch (err) {
      if (err?.conflicts?.length > 0) {
        conflicts = err.conflicts
      } else {
        localError = err?.message || 'Failed to create Vault Job.'
      }
    } finally {
      submitting = false
    }
  }
</script>

<Modal {show} title="Convert to Vault Job" size="lg" onclose={handleClose}>
  <form class="space-y-4" onsubmit={handleSubmit}>
    <p class="text-xs text-text-muted">
      Create a standard Vault Job backed by a new writable Destination. Your existing imported Restore Points
      and AppData Backup archives stay untouched and read-only.
    </p>

    {#if !hasConfig}
      <div class="bg-info/10 border border-info/30 rounded-lg p-3 text-xs text-text-muted">
        No <code class="font-mono text-text">config.json</code> was found for this session — container candidates
        were inferred from imported <code class="font-mono text-text">ab_*</code> archives and matched against
        live Docker containers.
      </div>
    {/if}

    {#if localError}
      <div role="alert" class="bg-danger/10 border border-danger/30 text-danger rounded-lg p-3 text-xs">
        {localError}
      </div>
    {/if}

    {#if conflicts.length > 0}
      <div role="alert" class="bg-warning/10 border border-warning/30 rounded-lg p-3 space-y-1.5">
        <div class="text-xs font-semibold text-warning">Vault Job naming or Destination conflict</div>
        <ul class="text-xs text-text-muted list-disc list-inside space-y-0.5">
          {#each conflicts as conflict, idx (`${conflict.schedule_key}-${conflict.field}-${idx}`)}
            <li>{conflict.reason}</li>
          {/each}
        </ul>
      </div>
    {/if}

    {#each targetSchedules as sc (sc.schedule_key)}
      {@const cfg = scheduleConfigs[sc.schedule_key] || {
        jobName: sc.proposed_production_job_name || 'AppData Backup',
        destinationChoice: '',
        checkedItems: defaultCheckedMap(sc),
      }}
      {@const checklistItems = buildChecklistItems(sc)}
      {@const checkedCount = checklistItems.filter((it) => Boolean(cfg.checkedItems?.[it.key])).length}

      <div class="bg-surface-3/40 border border-border rounded-xl p-4 space-y-4">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="text-sm font-semibold text-text">{sc.label || sc.schedule_key}</div>
          {#if sc.source_root}
            <span class="text-xs font-mono text-text-dim">{sc.source_root}</span>
          {/if}
        </div>

        {#if checklistItems.length > 0}
          <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
            <div class="space-y-1">
              <label class="text-xs font-medium text-text-muted" for={`convert-job-name-${sc.schedule_key}`}>
                Vault Job name
              </label>
              <input
                id={`convert-job-name-${sc.schedule_key}`}
                type="text"
                class="input w-full text-sm"
                value={cfg.jobName}
                oninput={(e) => updateConfig(sc.schedule_key, { jobName: e.currentTarget.value })}
                disabled={submitting}
              />
            </div>

            <div class="space-y-1">
              <label class="text-xs font-medium text-text-muted" for={`convert-dest-select-${sc.schedule_key}`}>
                Storage Destination
              </label>
              <div class="flex items-center gap-2">
                <select
                  id={`convert-dest-select-${sc.schedule_key}`}
                  class="input flex-1 text-sm"
                  value={cfg.destinationChoice}
                  onchange={(e) => updateConfig(sc.schedule_key, { destinationChoice: e.currentTarget.value })}
                  disabled={submitting || loadingDestinations}
                >
                  <option value="">Select a writable Destination…</option>
                  {#each writableDestinations as dest (dest.id)}
                    <option value={String(dest.id)}>{dest.name} ({dest.type})</option>
                  {/each}
                </select>
                <button
                  type="button"
                  class="btn btn-secondary text-xs shrink-0"
                  onclick={() => openCreateDest(sc.schedule_key)}
                  disabled={submitting}
                >
                  Create new destination
                </button>
              </div>
            </div>
          </div>

          <div class="bg-surface-2 border border-border rounded-lg p-3 space-y-2.5" aria-label={`Backup items for ${sc.label || sc.schedule_key}`}>
            <div class="flex flex-wrap items-center justify-between gap-2">
              <div class="text-xs font-semibold text-text">
                Backup items ({checkedCount} of {checklistItems.length} selected)
              </div>
              <div class="flex items-center gap-2">
                <button
                  type="button"
                  class="text-xs text-vault-text hover:underline disabled:opacity-50"
                  onclick={() => setAllItems(sc, true)}
                  disabled={submitting}
                >
                  Select all
                </button>
                <span class="text-text-dim text-xs">·</span>
                <button
                  type="button"
                  class="text-xs text-text-muted hover:text-text hover:underline disabled:opacity-50"
                  onclick={() => setAllItems(sc, false)}
                  disabled={submitting}
                >
                  Clear
                </button>
              </div>
            </div>

            <div class="space-y-1.5 max-h-56 overflow-y-auto pr-1">
              {#each checklistItems as item (item.key)}
                <label class="flex items-center justify-between gap-2 px-2.5 py-1.5 rounded-md bg-surface-3/40 hover:bg-surface-3/70 cursor-pointer">
                  <span class="flex items-center gap-2.5 min-w-0">
                    <input
                      type="checkbox"
                      checked={Boolean(cfg.checkedItems?.[item.key])}
                      onchange={() => toggleItem(sc.schedule_key, item.key)}
                      disabled={submitting}
                      aria-label={item.preset === 'flash'
                        ? 'Include Flash Drive Backup'
                        : item.item_type === 'folder'
                          ? `Include folder ${item.item_name}`
                          : `Include container ${item.item_name}`}
                    />
                    <span class="text-xs font-medium text-text truncate">
                      {item.preset === 'flash' ? 'Flash Drive Backup' : item.item_name}
                    </span>
                    {#if item.path}
                      <span class="text-xs font-mono text-text-dim truncate">{item.path}</span>
                    {/if}
                  </span>

                  <span class="flex items-center gap-1.5 shrink-0">
                    {#if item.group}
                      <span class="px-2 py-0.5 rounded-full text-xs font-medium bg-info/10 text-info border border-info/30">
                        Group: {item.group}
                      </span>
                    {/if}
                    {#if item.stale}
                      <span class="px-2 py-0.5 rounded-full text-xs font-medium bg-warning/10 text-warning border border-warning/30">
                        Stale Item
                      </span>
                    {/if}
                    {#if item.preset === 'flash'}
                      <span class="px-2 py-0.5 rounded-full text-xs font-medium bg-vault/10 text-vault-text border border-vault/30">
                        Flash
                      </span>
                    {:else if item.item_type === 'folder'}
                      <span class="px-2 py-0.5 rounded-full text-xs font-medium bg-surface-4 text-text-muted border border-border">
                        Folder
                      </span>
                    {/if}
                  </span>
                </label>
              {/each}
            </div>
          </div>
        {:else}
          <div role="status" class="bg-warning/10 border border-warning/30 rounded-lg p-3 text-xs text-text-muted">
            {#if allTargetSchedulesEmpty}
              No convertible items were found for this schedule (for example, flash-only archives with no container backups). Create a standard Job on the Jobs page instead.
            {:else}
              No convertible items were found for this schedule (for example, flash-only archives with no container backups). This schedule will be skipped when creating your Vault Job.
            {/if}
          </div>
        {/if}
      </div>
    {/each}

    <div class="flex items-center justify-end gap-2 pt-2 border-t border-border">
      <button type="button" class="btn btn-secondary" onclick={handleClose} disabled={submitting}>
        Cancel
      </button>
      <button
        type="submit"
        class="btn btn-primary"
        disabled={submitting || targetSchedules.length === 0 || allTargetSchedulesEmpty}
      >
        {submitting ? 'Creating...' : 'Create Vault Job'}
      </button>
    </div>
  </form>
</Modal>

<Modal
  show={showCreateDestModal}
  title="Create Storage Destination"
  size="lg"
  onclose={closeCreateDest}
>
  {#if createDestError}
    <div role="alert" class="bg-danger/10 border border-danger/30 text-danger rounded-lg p-3 text-xs mb-4">
      {createDestError}
    </div>
  {/if}
  <StorageForm
    submitLabel="Create Destination"
    validateLocalPath={(p) => validateDestPathAgainstRoots(p, legacySourceRoots)}
    onsaved={handleDestinationCreated}
    oncancel={closeCreateDest}
    ontoast={(msg, type) => {
      if (type === 'error') createDestError = msg
    }}
  />
</Modal>
