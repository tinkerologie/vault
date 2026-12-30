<script>
  import { ICONS } from '../lib/icons.js'
  import { supports, targetRefusal } from '../lib/supports.js'
  import {
    availableSecondaryDestinations,
    emptySecondaryDestination,
    isSecondaryLtrActive,
    toggleSecondaryInheritRetention,
  } from '../lib/multi-dest.js'

  let {
    primaryDestId = 0,
    writableStorageList = [],
    secondaryDestinations = $bindable([]),
    jobRetentionDefaults = { retention_count: 5, retention_days: 30 },
    job = {}, // what the Job stores, to say which Destinations cannot take it
  } = $props()

  const uid = $props.id()
  let pendingDestId = $state(0)

  let available = $derived(
    availableSecondaryDestinations(writableStorageList, primaryDestId, secondaryDestinations),
  )

  // Reset pending selection if it is no longer available (e.g. primary changed or already added).
  $effect(() => {
    if (pendingDestId !== 0 && !available.some((d) => d.id === pendingDestId)) {
      pendingDestId = 0
    }
  })

  function destInfo(id) {
    return writableStorageList.find((d) => d.id === Number(id)) || null
  }

  function destName(entry) {
    return destInfo(entry.storage_dest_id)?.name || entry.storage_dest_name || `Destination #${entry.storage_dest_id}`
  }

  function addSecondary() {
    const id = Number(pendingDestId)
    if (!id || !available.some((d) => d.id === id)) return
    const info = destInfo(id)
    secondaryDestinations = [
      ...secondaryDestinations,
      {
        ...emptySecondaryDestination(id, secondaryDestinations.length),
        storage_dest_name: info?.name || '',
      },
    ]
    pendingDestId = 0
  }

  function removeSecondary(id) {
    secondaryDestinations = secondaryDestinations
      .filter((d) => Number(d.storage_dest_id) !== Number(id))
      .map((d, idx) => ({ ...d, sort_order: idx }))
  }

  function setInherit(idx, inherit) {
    secondaryDestinations = secondaryDestinations.map((d, i) =>
      i === idx ? toggleSecondaryInheritRetention(d, inherit, jobRetentionDefaults) : d,
    )
  }

  function setField(idx, key, rawValue) {
    // Kept as typed: numberErrors refuses a value the daemon would (#1048).
    const val = rawValue === '' ? 0 : Number(rawValue)
    secondaryDestinations = secondaryDestinations.map((d, i) => (i === idx ? { ...d, [key]: val } : d))
  }
</script>

<div class="space-y-3 pt-2" data-secondary-destinations>
  <div>
    <div class="flex items-center justify-between gap-2">
      <span class="block text-sm font-medium text-text-muted">Additional Destinations</span>
      {#if secondaryDestinations.length > 0}
        <span class="text-xs px-2 py-0.5 rounded-full bg-surface-3 text-text-muted tabular-nums">
          {secondaryDestinations.length} attached
        </span>
      {/if}
    </div>
    <p class="text-xs text-text-dim mt-0.5">
      Optional secondary targets that receive the same single-capture backup in this run. Each Destination keeps its own backup chain and optional retention override.
    </p>
  </div>

  {#if secondaryDestinations.length > 0}
    <div class="space-y-2.5">
      {#each secondaryDestinations as entry, idx (entry.storage_dest_id)}
        {@const info = destInfo(entry.storage_dest_id)}
        {@const name = destName(entry)}
        {@const ltrOn = !entry.inherit_retention && isSecondaryLtrActive(entry)}
        <div
          class="bg-surface-3/50 border border-border rounded-lg p-3 space-y-3"
          data-secondary-dest-id={entry.storage_dest_id}
        >
          <div class="flex items-center justify-between gap-2 flex-wrap">
            <div class="flex items-center gap-2 min-w-0 flex-wrap">
              <span class="text-sm font-medium text-text truncate">{name}</span>
              <span class="text-2xs px-1.5 py-0.5 rounded-full bg-surface-4 text-text-muted font-medium">Secondary</span>
              {#if info?.type}
                <span class="text-2xs px-1.5 py-0.5 rounded-full bg-surface-3 text-text-dim uppercase">{info.type}</span>
              {/if}
              {#if info?.dedup_enabled}
                <span class="text-2xs px-1.5 py-0.5 rounded-full bg-vault/15 text-vault-text font-medium">Dedup</span>
              {/if}
            </div>
            <button
              type="button"
              onclick={() => removeSecondary(entry.storage_dest_id)}
              class="inline-flex items-center gap-1 px-2 py-1 text-xs font-medium text-text-muted hover:text-danger hover:bg-danger/10 rounded-lg transition-colors cursor-pointer"
              aria-label="Remove secondary destination: {name}"
            >
              <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.trash} />
              </svg>
              Remove
            </button>
          </div>

          {#if supports(info, 'delete_backups')}
            <label class="inline-flex items-center gap-2 text-xs text-text-muted cursor-pointer">
              <input
                type="checkbox"
                checked={entry.inherit_retention}
                onchange={(e) => setInherit(idx, e.currentTarget.checked)}
                class="size-4 accent-vault rounded"
              />
              <span>Inherit Job retention</span>
            </label>
          {:else}
            <p class="text-xs text-text-dim">Retention is managed there, not by Vault.</p>
          {/if}

          {#if !entry.inherit_retention && supports(info, 'delete_backups')}
            <div class="space-y-3 pt-2 border-t border-border/70">
              <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
                <div>
                  <label for="{uid}-rc-{entry.storage_dest_id}" class="block text-xs font-medium text-text-muted mb-1">
                    Keep Last
                  </label>
                  <div class="flex items-center gap-2">
                    <input
                      id="{uid}-rc-{entry.storage_dest_id}"
                      type="number"
                      min="0"
                      value={entry.retention_count}
                      oninput={(e) => setField(idx, 'retention_count', e.currentTarget.value)}
                      class="w-full px-2.5 py-1.5 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text"
                    />
                    <span class="text-xs text-text-dim shrink-0">backups</span>
                  </div>
                </div>
                <div>
                  <label for="{uid}-rd-{entry.storage_dest_id}" class="block text-xs font-medium text-text-muted mb-1">
                    Keep For
                  </label>
                  <div class="flex items-center gap-2">
                    <input
                      id="{uid}-rd-{entry.storage_dest_id}"
                      type="number"
                      min="0"
                      value={entry.retention_days}
                      oninput={(e) => setField(idx, 'retention_days', e.currentTarget.value)}
                      class="w-full px-2.5 py-1.5 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text"
                    />
                    <span class="text-xs text-text-dim shrink-0">days</span>
                  </div>
                </div>
              </div>

              <div>
                <p class="text-xs font-medium text-text-muted mb-1.5">Long-Term Retention (LTR)</p>
                <div class="grid grid-cols-2 sm:grid-cols-5 gap-2">
                  <div>
                    <label for="{uid}-kl-{entry.storage_dest_id}" class="block text-xs text-text-dim mb-1">Latest</label>
                    <input
                      id="{uid}-kl-{entry.storage_dest_id}"
                      type="number"
                      min="0"
                      value={entry.keep_latest}
                      oninput={(e) => setField(idx, 'keep_latest', e.currentTarget.value)}
                      class="w-full px-2.5 py-1.5 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text"
                    />
                  </div>
                  <div>
                    <label for="{uid}-kd-{entry.storage_dest_id}" class="block text-xs text-text-dim mb-1">Daily</label>
                    <input
                      id="{uid}-kd-{entry.storage_dest_id}"
                      type="number"
                      min="0"
                      value={entry.keep_daily}
                      oninput={(e) => setField(idx, 'keep_daily', e.currentTarget.value)}
                      class="w-full px-2.5 py-1.5 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text"
                    />
                  </div>
                  <div>
                    <label for="{uid}-kw-{entry.storage_dest_id}" class="block text-xs text-text-dim mb-1">Weekly</label>
                    <input
                      id="{uid}-kw-{entry.storage_dest_id}"
                      type="number"
                      min="0"
                      value={entry.keep_weekly}
                      oninput={(e) => setField(idx, 'keep_weekly', e.currentTarget.value)}
                      class="w-full px-2.5 py-1.5 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text"
                    />
                  </div>
                  <div>
                    <label for="{uid}-km-{entry.storage_dest_id}" class="block text-xs text-text-dim mb-1">Monthly</label>
                    <input
                      id="{uid}-km-{entry.storage_dest_id}"
                      type="number"
                      min="0"
                      value={entry.keep_monthly}
                      oninput={(e) => setField(idx, 'keep_monthly', e.currentTarget.value)}
                      class="w-full px-2.5 py-1.5 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text"
                    />
                  </div>
                  <div>
                    <label for="{uid}-ky-{entry.storage_dest_id}" class="block text-xs text-text-dim mb-1">Yearly</label>
                    <input
                      id="{uid}-ky-{entry.storage_dest_id}"
                      type="number"
                      min="0"
                      value={entry.keep_yearly}
                      oninput={(e) => setField(idx, 'keep_yearly', e.currentTarget.value)}
                      class="w-full px-2.5 py-1.5 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text"
                    />
                  </div>
                </div>
                {#if ltrOn}
                  <p class="mt-1.5 text-xs text-warning">
                    Long-Term Retention is active for {name} — Keep Last / Keep For above are ignored on this Destination.
                  </p>
                {/if}
              </div>
            </div>
          {/if}
        </div>
      {/each}
    </div>
  {/if}

  {#if available.length > 0}
    <div class="flex items-center gap-2">
      <label for="{uid}-add-secondary" class="sr-only">Add Secondary Destination</label>
      <select
        id="{uid}-add-secondary"
        bind:value={pendingDestId}
        class="flex-1 min-w-0 px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text"
      >
        <option value={0}>– Select an additional destination –</option>
        {#each available as s (s.id)}
          {@const refusal = targetRefusal(s, 'secondary', job)}
          <option value={s.id} disabled={!!refusal}>{s.name} ({s.type}){s.dedup_enabled ? ' · Dedup' : ''}{refusal ? ` – ${refusal}` : ''}</option>
        {/each}
      </select>
      <button
        type="button"
        onclick={addSecondary}
        disabled={pendingDestId === 0}
        class="inline-flex items-center gap-1.5 px-3 py-2 max-lg:min-h-11 text-xs font-medium rounded-lg border border-border bg-surface-3 hover:bg-surface-4 text-text transition-colors disabled:opacity-40 disabled:cursor-not-allowed shrink-0 cursor-pointer"
      >
        <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.plus} />
        </svg>
        Add Destination
      </button>
    </div>
  {:else if writableStorageList.length > 1 && secondaryDestinations.length > 0}
    <p class="text-xs text-text-dim">All configured writable storage destinations are already attached to this job.</p>
  {/if}
</div>
