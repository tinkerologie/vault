<script>
  import { ICONS } from '../../lib/icons.js'

  let {
    session,
    busy = false,
    importResult = null,
    onImport,
    onRefresh,
    onBack,
  } = $props()

  let selectedIds = $state({})
  let scheduleOverrides = $state({})
  let localError = $state('')

  const sets = $derived(session?.sets ?? [])
  const schedules = $derived(session?.schedules ?? [])
  const conflicts = $derived(importResult?.conflicts ?? [])
  const unavailableSets = $derived(sets.filter((s) => !s.available))
  const sourceUnavailable = $derived(
    session?.status === 'source_unavailable' || unavailableSets.length > 0,
  )
  const selectedIdList = $derived(
    Object.entries(selectedIds)
      .filter(([, checked]) => Boolean(checked))
      .map(([id]) => Number(id)),
  )

  function toggleSet(id) {
    selectedIds = { ...selectedIds, [id]: !selectedIds[id] }
    localError = ''
  }

  function selectAllAvailable() {
    const next = {}
    for (const s of sets) {
      if (s.available) next[s.id] = true
    }
    selectedIds = next
    localError = ''
  }

  function clearSelection() {
    selectedIds = {}
    localError = ''
  }

  function setOverrideField(scheduleKey, field, value) {
    const current = scheduleOverrides[scheduleKey] || {}
    scheduleOverrides = {
      ...scheduleOverrides,
      [scheduleKey]: {
        ...current,
        [field]: value,
      },
    }
  }

  function buildOverridesPayload() {
    const out = {}
    for (const [key, val] of Object.entries(scheduleOverrides)) {
      const legacyJobName = (val?.legacy_job_name || '').trim()
      const storageName = (val?.storage_name || '').trim()
      if (legacyJobName || storageName) {
        out[key] = {}
        if (legacyJobName) out[key].legacy_job_name = legacyJobName
        if (storageName) out[key].storage_name = storageName
      }
    }
    return Object.keys(out).length > 0 ? out : undefined
  }

  async function submitImport(confirmConflicts = false) {
    if (selectedIdList.length === 0) {
      localError = 'Select at least one backup set to import.'
      return
    }
    localError = ''
    const payload = {
      set_ids: selectedIdList,
      confirm_conflicts: confirmConflicts,
    }
    const overrides = buildOverridesPayload()
    if (overrides) {
      payload.schedule_overrides = overrides
    }
    await onImport?.(payload)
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

  function stateBadgeClass(state, available) {
    if (!available) return 'bg-danger/10 text-danger border border-danger/30'
    switch (state) {
      case 'ok':
        return 'bg-success/10 text-success border border-success/30'
      case 'flash_only':
        return 'bg-info/10 text-info border border-info/30'
      case 'failed':
        return 'bg-danger/10 text-danger border border-danger/30'
      case 'incomplete':
        return 'bg-warning/10 text-warning border border-warning/30'
      default:
        return 'bg-surface-3 text-text-muted border border-border'
    }
  }

  function setArtifactStats(s) {
    const arts = s?.artifacts ?? []
    let valid = 0
    let warned = 0
    for (const a of arts) {
      const badIntegrity = ['corrupt', 'checksum_mismatch', 'failed', 'missing'].includes(
        (a.integrity_status || '').toLowerCase(),
      )
      if (a.available && a.supported && !badIntegrity) {
        valid++
      } else {
        warned++
      }
    }
    return { total: arts.length, valid, warned }
  }

  function scheduleLabel(key) {
    const sc = schedules.find((item) => item.schedule_key === key)
    return sc?.label || key
  }
</script>

<div class="space-y-6">
  <!-- Header & Guardrails Summary -->
  <section class="bg-surface-2 border border-border rounded-xl p-5" aria-labelledby="import-step-heading">
    <div class="flex flex-wrap items-start justify-between gap-4">
      <div class="space-y-1 min-w-0">
        <h2 id="import-step-heading" class="text-lg font-semibold text-text">
          Import Legacy History
        </h2>
        <p class="text-sm text-text-muted">
          Select legacy AppData Backup sets to adopt into read-only Legacy History Jobs.
          Existing Vault Jobs and Destinations are never modified or overwritten.
        </p>
        <p class="text-xs text-text-dim">
          Protection guards: imported legacy history is excluded from scheduling, retention,
          garbage collection, replication, orphan cleanup, ordinary deletion, and current Protected Item status.
        </p>
      </div>

      <div class="flex flex-wrap items-center gap-2 shrink-0">
        <button type="button" class="btn btn-secondary" onclick={() => onBack?.()} disabled={busy}>
          Back to Inventory
        </button>
        <button
          type="button"
          class="btn btn-primary"
          onclick={() => submitImport(false)}
          disabled={busy || selectedIdList.length === 0}
        >
          {busy ? 'Importing...' : `Import Selected (${selectedIdList.length})`}
        </button>
      </div>
    </div>
  </section>

  <!-- Source loss & reconnection banner -->
  {#if sourceUnavailable}
    <section
      role="status"
      aria-label="Source availability warning"
      class="bg-danger/10 border border-danger/30 text-danger rounded-xl p-4 flex flex-wrap items-start justify-between gap-3"
    >
      <div class="flex items-start gap-3 min-w-0 flex-1">
        <svg aria-hidden="true" class="w-5 h-5 shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.error} />
        </svg>
        <div class="text-sm space-y-1">
          <div class="font-semibold">Legacy source currently unavailable</div>
          <p class="text-xs text-text-muted">
            {unavailableSets.length} backup set(s) are unreachable on disk. Vault preserves all imported
            Restore Points and prior integrity verification evidence. Reconnect the storage source and
            refresh to restore availability.
          </p>
        </div>
      </div>
      <button
        type="button"
        class="btn btn-secondary shrink-0"
        onclick={() => onRefresh?.(session.id)}
        disabled={busy}
      >
        Reconnect &amp; Refresh
      </button>
    </section>
  {/if}

  <!-- Validation error -->
  {#if localError}
    <div role="alert" class="bg-danger/10 border border-danger/30 text-danger rounded-xl p-4 text-sm">
      {localError}
    </div>
  {/if}

  <!-- Conflict resolution panel (409 Conflict) -->
  {#if conflicts.length > 0}
    <section
      role="alert"
      aria-labelledby="conflict-heading"
      class="bg-warning/10 border border-warning/30 rounded-xl p-5 space-y-4"
    >
      <div class="space-y-1">
        <h3 id="conflict-heading" class="text-base font-semibold text-warning">
          Name conflicts require confirmation
        </h3>
        <p class="text-sm text-text-muted">
          Vault never renames, merges, moves, or overwrites existing Jobs or Storage Destinations.
          Choose custom names below or confirm to create disambiguated legacy resources.
        </p>
      </div>

      <div class="space-y-3">
        {#each conflicts as conflict (`${conflict.schedule_key}:${conflict.resource_type}:${conflict.proposed_name}`)}
          <div class="bg-surface-2 border border-border rounded-lg p-3 space-y-2">
            <div class="flex flex-wrap items-center justify-between gap-2">
              <span class="text-sm font-medium text-text">
                {conflict.resource_type === 'job' ? 'Legacy History Job' : 'Read-only Storage Destination'}
                ({scheduleLabel(conflict.schedule_key)})
              </span>
              <span class="text-xs text-warning font-mono">{conflict.proposed_name}</span>
            </div>
            <p class="text-xs text-text-muted">{conflict.reason}</p>
            <div class="flex flex-col sm:flex-row sm:items-center gap-2">
              <label
                class="text-xs text-text-dim shrink-0"
                for={`override-${conflict.schedule_key}-${conflict.resource_type}`}
              >
                Custom name:
              </label>
              <input
                id={`override-${conflict.schedule_key}-${conflict.resource_type}`}
                type="text"
                class="input flex-1 text-sm"
                placeholder={conflict.suggested_name}
                value={conflict.resource_type === 'job'
                  ? scheduleOverrides[conflict.schedule_key]?.legacy_job_name ?? ''
                  : scheduleOverrides[conflict.schedule_key]?.storage_name ?? ''}
                oninput={(e) =>
                  setOverrideField(
                    conflict.schedule_key,
                    conflict.resource_type === 'job' ? 'legacy_job_name' : 'storage_name',
                    e.currentTarget.value,
                  )}
              />
            </div>
          </div>
        {/each}
      </div>

      <div class="flex flex-wrap items-center gap-2">
        <button
          type="button"
          class="btn btn-primary"
          onclick={() => submitImport(true)}
          disabled={busy}
        >
          Confirm &amp; Use Suggested Names
        </button>
        <button
          type="button"
          class="btn btn-secondary"
          onclick={() => submitImport(false)}
          disabled={busy}
        >
          Retry with Custom Names
        </button>
      </div>
    </section>
  {/if}

  <!-- Idempotent import / resume outcome banner -->
  {#if importResult && conflicts.length === 0}
    <section
      role="status"
      aria-label="Import summary"
      class="bg-success/10 border border-success/30 rounded-xl p-4 space-y-2"
    >
      <div class="text-sm font-semibold text-success">
        Import complete — {importResult.imported_sets ?? 0} imported, {importResult.reused_sets ?? 0} already imported (reused)
        {#if (importResult.skipped_unavailable ?? 0) > 0}
          , {importResult.skipped_unavailable} skipped (unavailable)
        {/if}
      </div>
      <div class="text-xs text-text-muted">
        Legacy History Jobs: {importResult.created_jobs ?? 0} created, {importResult.reused_jobs ?? 0} reused ·
        Read-only Destinations: {importResult.created_destinations ?? 0} created, {importResult.reused_destinations ?? 0} reused
      </div>
      {#if (importResult.warnings ?? []).length > 0}
        <ul class="text-xs text-warning space-y-1 pt-1 list-disc list-inside">
          {#each importResult.warnings as w, idx (`${w.code}-${w.subject || idx}`)}
            <li>{w.message}</li>
          {/each}
        </ul>
      {/if}
    </section>
  {/if}

  <!-- Backup sets selection table -->
  <section class="bg-surface-2 border border-border rounded-xl p-5 space-y-4" aria-labelledby="set-selection-heading">
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div>
        <h3 id="set-selection-heading" class="text-base font-semibold text-text">
          Backup Sets ({sets.length})
        </h3>
        <p class="text-xs text-text-muted">
          Valid artifacts import independently; failed, incomplete, unknown, or unavailable artifacts keep visible warnings.
        </p>
      </div>
      <div class="flex flex-wrap items-center gap-2">
        <button type="button" class="btn btn-secondary text-xs" onclick={selectAllAvailable} disabled={busy}>
          Select All Available
        </button>
        <button type="button" class="btn btn-secondary text-xs" onclick={clearSelection} disabled={busy}>
          Clear Selection
        </button>
      </div>
    </div>

    {#if sets.length === 0}
      <p class="text-sm text-text-muted">No legacy backup sets were discovered in this session.</p>
    {:else}
      <div class="space-y-3">
        {#each sets as s (s.id)}
          {@const stats = setArtifactStats(s)}
          <div class="bg-surface-3/50 border border-border rounded-lg p-4 space-y-2">
            <div class="flex flex-wrap items-start justify-between gap-3">
              <label class="flex items-start gap-3 cursor-pointer min-w-0 flex-1">
                <input
                  type="checkbox"
                  class="mt-1"
                  checked={Boolean(selectedIds[s.id])}
                  onchange={() => toggleSet(s.id)}
                  disabled={busy}
                  aria-label={`Select backup set ${s.set_name}`}
                />
                <div class="min-w-0 space-y-1">
                  <div class="flex flex-wrap items-center gap-2">
                    <span class="font-mono text-sm font-semibold text-text break-all">{s.set_name}</span>
                    <span class="px-2 py-0.5 rounded-full text-xs font-medium {stateBadgeClass(s.set_state, s.available)}">
                      {!s.available ? 'Unavailable' : s.set_state}
                    </span>
                    {#if s.imported_restore_point_id}
                      <span class="px-2 py-0.5 rounded-full text-xs font-medium bg-success/10 text-success border border-success/30">
                        Imported (RP #{s.imported_restore_point_id})
                      </span>
                    {/if}
                  </div>
                  <div class="text-xs text-text-muted">
                    Schedule: {scheduleLabel(s.schedule_key)} · {formatBytes(s.size_bytes)} ·
                    {stats.valid} valid artifact{stats.valid === 1 ? '' : 's'}
                    {#if stats.warned > 0}
                      · <span class="text-warning">{stats.warned} with warning{stats.warned === 1 ? '' : 's'}</span>
                    {/if}
                  </div>
                </div>
              </label>
            </div>

            {#if (s.warnings ?? []).length > 0 || stats.warned > 0}
              <div class="pl-7 space-y-1">
                {#each s.warnings ?? [] as w, idx (`set-${s.id}-${w.code}-${idx}`)}
                  <div class="text-xs text-warning">Warning: {w.message}</div>
                {/each}
                {#each (s.artifacts ?? []).filter((a) => !a.available || !a.supported || ['corrupt', 'checksum_mismatch', 'failed', 'missing'].includes((a.integrity_status || '').toLowerCase())) as a (a.id)}
                  <div class="text-xs text-warning">
                    Artifact <span class="font-mono">{a.artifact_name}</span>:
                    {!a.available
                      ? 'unavailable on disk'
                      : !a.supported
                        ? 'unknown or unsupported format'
                        : `integrity ${a.integrity_status}`}
                  </div>
                {/each}
              </div>
            {/if}
          </div>
        {/each}
      </div>
    {/if}
  </section>
</div>
