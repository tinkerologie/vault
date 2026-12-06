<script>
  import { untrack } from 'svelte'
  import { ICONS } from '../../lib/icons.js'

  let {
    session,
    busy = false,
    conflicts = [],
    onReconstruct,
    onResolveReview,
    onBack,
  } = $props()

  let scheduleInputs = $state({})

  $effect(() => {
    const schedules = session?.schedules || []
    const current = untrack(() => scheduleInputs)
    let changed = false
    const next = { ...current }
    for (const sc of schedules) {
      if (!next[sc.schedule_key]) {
        changed = true
        next[sc.schedule_key] = {
          production_job_name: sc.proposed_production_job_name || (sc.schedule_key === 'main' ? 'AppData Backup' : `AppData Backup ${sc.schedule_key}`),
          destination_name: sc.proposed_dest_name || (sc.schedule_key === 'main' ? 'Vault AppData Backups' : `Vault AppData Backups ${sc.schedule_key}`),
          destination_path: '',
        }
      }
    }
    if (changed) {
      scheduleInputs = next
    }
  })

  let reviews = $derived(session?.reviews || [])
  let staleReviews = $derived(reviews.filter((r) => r.category === 'stale_items'))
  let otherReviews = $derived(reviews.filter((r) => r.category !== 'stale_items'))
  let pendingCount = $derived(reviews.filter((r) => !r.resolution || r.resolution === 'pending').length)
  let resolvedCount = $derived(reviews.length - pendingCount)
  let allReconstructed = $derived(
    (session?.schedules?.length || 0) > 0 &&
    session.schedules.every((sc) => sc.production_job_id > 0),
  )

  function handleSubmitReconstruct(e) {
    e.preventDefault()
    const payload = {
      schedules: (session?.schedules || []).map((sc) => {
        const entry = scheduleInputs[sc.schedule_key] || {}
        return {
          schedule_key: sc.schedule_key,
          production_job_name: (entry.production_job_name || '').trim(),
          destination_name: (entry.destination_name || '').trim(),
          destination_path: (entry.destination_path || '').trim(),
        }
      }),
    }
    onReconstruct?.(session.id, payload)
  }

  function scheduleConflicts(scheduleKey) {
    return (conflicts || []).filter((c) => c.schedule_key === scheduleKey)
  }

  function formatCompression(val) {
    switch (val) {
      case 'no': return 'None'
      case 'yes': return 'Gzip'
      case 'yesMulticore': return 'Zstd'
      default: return 'Zstd (default)'
    }
  }

  function formatMethod(val) {
    switch (val) {
      case 'stopAll': return 'Stop all (batch)'
      case 'flashOnly': return 'Flash only (review required)'
      case 'oneAfterTheOther':
      default: return 'One by one'
    }
  }

  function formatRetention(summary) {
    if (!summary) return 'Default'
    if (summary.retention_mode === 'gfs') {
      return `GFS (${summary.keep_daily || 0}d / ${summary.keep_weekly || 0}w / ${summary.keep_monthly || 0}m / ${summary.keep_yearly || 0}y)`
    }
    return `Age (${summary.delete_backups_older_than || 0}d, min ${summary.keep_min_backups || 0})`
  }

  function resolutionBadgeClass(resolution) {
    switch (resolution) {
      case 'accepted': return 'bg-success/10 text-success border border-success/30'
      case 'replaced': return 'bg-info/10 text-info border border-info/30'
      case 'removed': return 'bg-surface-3 text-text-muted border border-border'
      default: return 'bg-warning/10 text-warning border border-warning/30'
    }
  }
</script>

<div class="space-y-6">
  <!-- Schedule-lock status banner -->
  <section
    class="bg-info/10 border border-info/30 rounded-xl p-4 flex items-start gap-3"
    aria-label="Production schedule lock status"
  >
    <svg aria-hidden="true" class="w-5 h-5 text-info shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
      <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.info} />
    </svg>
    <div class="text-sm text-text space-y-1 flex-1">
      <div class="font-semibold text-info">Production Schedules Are Locked Until Review & Validation Pass</div>
      <p class="text-xs text-text-muted">
        Reconstructed Production Jobs are created disabled and schedule-locked on new Vault-owned Destinations.
        Existing Vault Jobs and Destinations are never renamed or overwritten, and legacy read-only archives are never used as production targets.
      </p>
    </div>
    {#if onBack}
      <button type="button" class="btn btn-secondary shrink-0" onclick={() => onBack?.()} disabled={busy}>
        Back to Inventory
      </button>
    {/if}
  </section>

  <!-- Global conflicts banner -->
  {#if conflicts?.length > 0}
    <section role="alert" class="bg-danger/10 border border-danger/30 rounded-xl p-4 space-y-2">
      <div class="flex items-center gap-2 text-sm font-semibold text-danger">
        <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.error} />
        </svg>
        <span>Name or Destination Conflicts Detected ({conflicts.length})</span>
      </div>
      <ul class="space-y-1 text-xs text-text">
        {#each conflicts as c, idx (idx)}
          <li>
            <span class="font-semibold">[{c.schedule_key} · {c.field}]</span> {c.reason}
          </li>
        {/each}
      </ul>
    </section>
  {/if}

  <!-- Production Job & Destination Configuration per schedule -->
  <form onsubmit={handleSubmitReconstruct} class="bg-surface-2 border border-border rounded-xl p-5 space-y-5">
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div>
        <h3 class="text-base font-semibold text-text">Reconstruct Production Jobs</h3>
        <p class="text-xs text-text-muted mt-0.5">
          Confirm the Production Job name and Vault-owned Storage Destination for each discovered schedule.
        </p>
      </div>
      <button type="submit" class="btn btn-primary shrink-0" disabled={busy}>
        {allReconstructed ? 'Update Production Jobs' : 'Reconstruct Production Jobs'}
      </button>
    </div>

    <div class="space-y-4">
      {#each session?.schedules || [] as sc (sc.schedule_key)}
        {@const input = scheduleInputs[sc.schedule_key] || { production_job_name: '', destination_name: '', destination_path: '' }}
        {@const scConflicts = scheduleConflicts(sc.schedule_key)}
        <div class="bg-surface-3/40 border border-border rounded-lg p-4 space-y-4">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div class="flex flex-wrap items-center gap-2">
              <span class="text-sm font-semibold text-text">{sc.label || sc.schedule_key}</span>
              <span class="px-2 py-0.5 rounded-full text-xs font-medium bg-surface-3 text-text-muted">
                {sc.schedule_key}
              </span>
              {#if sc.production_job_id > 0}
                <span class="px-2 py-0.5 rounded-full text-xs font-medium bg-info/10 text-info border border-info/30">
                  Locked · Job #{sc.production_job_id}
                </span>
              {/if}
              <span class="px-2 py-0.5 rounded-full text-xs font-medium {sc.review_status === 'completed' ? 'bg-success/10 text-success border border-success/30' : 'bg-warning/10 text-warning border border-warning/30'}">
                Review: {sc.review_status || 'pending'}
              </span>
            </div>
            <span class="text-xs text-text-dim font-mono break-all">Legacy: {sc.source_root}</span>
          </div>

          {#if sc.settings_summary}
            <dl class="grid grid-cols-2 sm:grid-cols-4 gap-3 text-xs bg-surface-2/80 border border-border rounded-lg p-3">
              <div>
                <dt class="text-text-dim">Frequency</dt>
                <dd class="font-medium text-text mt-0.5">{sc.settings_summary.frequency || 'disabled'}</dd>
              </div>
              <div>
                <dt class="text-text-dim">Compression</dt>
                <dd class="font-medium text-text mt-0.5">{formatCompression(sc.settings_summary.compression)}</dd>
              </div>
              <div>
                <dt class="text-text-dim">Container Mode</dt>
                <dd class="font-medium text-text mt-0.5">{formatMethod(sc.settings_summary.backup_method)}</dd>
              </div>
              <div>
                <dt class="text-text-dim">Retention</dt>
                <dd class="font-medium text-text mt-0.5">{formatRetention(sc.settings_summary)}</dd>
              </div>
            </dl>
          {/if}

          <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
            <label class="block text-xs space-y-1">
              <span class="font-medium text-text-muted">Production Job Name</span>
              <input
                type="text"
                class="input w-full"
                value={input.production_job_name}
                oninput={(e) => {
                  scheduleInputs = {
                    ...scheduleInputs,
                    [sc.schedule_key]: { ...input, production_job_name: e.currentTarget.value },
                  }
                }}
                disabled={busy}
              />
            </label>
            <label class="block text-xs space-y-1">
              <span class="font-medium text-text-muted">Vault Destination Name</span>
              <input
                type="text"
                class="input w-full"
                value={input.destination_name}
                oninput={(e) => {
                  scheduleInputs = {
                    ...scheduleInputs,
                    [sc.schedule_key]: { ...input, destination_name: e.currentTarget.value },
                  }
                }}
                disabled={busy}
              />
            </label>
            <label class="block text-xs space-y-1">
              <span class="font-medium text-text-muted">Vault Destination Path (optional)</span>
              <input
                type="text"
                class="input w-full font-mono"
                placeholder="/mnt/user/vault-appdatabackups"
                value={input.destination_path}
                oninput={(e) => {
                  scheduleInputs = {
                    ...scheduleInputs,
                    [sc.schedule_key]: { ...input, destination_path: e.currentTarget.value },
                  }
                }}
                disabled={busy}
              />
            </label>
          </div>

          {#if scConflicts.length > 0}
            <div class="text-xs text-danger space-y-1">
              {#each scConflicts as c, i (i)}
                <p>{c.reason}</p>
              {/each}
            </div>
          {/if}
        </div>
      {/each}
    </div>
  </form>

  <!-- Stale Items review section -->
  {#if staleReviews.length > 0}
    <section class="bg-warning/10 border border-warning/30 rounded-xl p-5 space-y-3" aria-labelledby="stale-items-heading">
      <div class="flex items-center justify-between gap-2">
        <h3 id="stale-items-heading" class="text-base font-semibold text-warning">
          Stale Items ({staleReviews.length})
        </h3>
        <span class="text-xs text-text-muted">Missing containers preserved for explicit review</span>
      </div>
      <div class="space-y-3">
        {#each staleReviews as rev (rev.id)}
          <div class="bg-surface-2 border border-border rounded-lg p-4 flex flex-wrap items-start justify-between gap-3">
            <div class="space-y-1 min-w-0 flex-1">
              <div class="flex flex-wrap items-center gap-2">
                <span class="text-sm font-semibold text-text">{rev.title}</span>
                <span class="px-2 py-0.5 rounded-full text-xs font-medium bg-surface-3 text-text-muted">{rev.schedule_key}</span>
                <span class="px-2 py-0.5 rounded-full text-xs font-medium {resolutionBadgeClass(rev.resolution)}">
                  {rev.resolution || 'pending'}
                </span>
              </div>
              <p class="text-xs text-text-muted">{rev.description}</p>
            </div>
            <div class="flex items-center gap-2 shrink-0">
              <button
                type="button"
                class="btn btn-secondary text-xs"
                aria-label={`Accept ${rev.title}`}
                disabled={busy || rev.resolution === 'accepted'}
                onclick={() => onResolveReview?.(session.id, rev.id, 'accepted')}
              >Accept</button>
              <button
                type="button"
                class="btn btn-secondary text-xs"
                aria-label={`Replace ${rev.title}`}
                disabled={busy || rev.resolution === 'replaced'}
                onclick={() => onResolveReview?.(session.id, rev.id, 'replaced')}
              >Replace</button>
              <button
                type="button"
                class="btn btn-secondary text-xs"
                aria-label={`Remove ${rev.title}`}
                disabled={busy || rev.resolution === 'removed'}
                onclick={() => onResolveReview?.(session.id, rev.id, 'removed')}
              >Remove</button>
            </div>
          </div>
        {/each}
      </div>
    </section>
  {/if}

  <!-- Mandatory unmatched behavior review items -->
  <section class="bg-surface-2 border border-border rounded-xl p-5 space-y-4" aria-labelledby="settings-reviews-heading">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <div>
        <h3 id="settings-reviews-heading" class="text-base font-semibold text-text">
          Settings Review Decisions
        </h3>
        <p class="text-xs text-text-muted mt-0.5">
          {resolvedCount} of {reviews.length} review item(s) resolved.
        </p>
      </div>
      {#if allReconstructed && pendingCount === 0}
        <span class="px-2.5 py-1 rounded-full text-xs font-semibold bg-success/10 text-success border border-success/30">
          All reviews complete — ready for validation
        </span>
      {:else if pendingCount > 0}
        <span class="px-2.5 py-1 rounded-full text-xs font-semibold bg-warning/10 text-warning border border-warning/30">
          {pendingCount} pending review(s)
        </span>
      {/if}
    </div>

    {#if otherReviews.length === 0 && staleReviews.length === 0}
      <p class="text-sm text-text-muted">
        {allReconstructed
          ? 'No unmatched settings require manual review for this session.'
          : 'Reconstruct Production Jobs above to translate settings and surface any items requiring review.'}
      </p>
    {:else if otherReviews.length > 0}
      <div class="space-y-3">
        {#each otherReviews as rev (rev.id)}
          <div class="bg-surface-3/40 border border-border rounded-lg p-4 flex flex-wrap items-start justify-between gap-3">
            <div class="space-y-1 min-w-0 flex-1">
              <div class="flex flex-wrap items-center gap-2">
                <span class="text-sm font-semibold text-text">{rev.title}</span>
                <span class="px-2 py-0.5 rounded-full text-xs font-medium bg-surface-3 text-text-muted">{rev.category}</span>
                <span class="px-2 py-0.5 rounded-full text-xs font-medium bg-surface-3 text-text-dim">{rev.schedule_key}</span>
                <span class="px-2 py-0.5 rounded-full text-xs font-medium {resolutionBadgeClass(rev.resolution)}">
                  {rev.resolution || 'pending'}
                </span>
              </div>
              <p class="text-xs text-text-muted">{rev.description}</p>
            </div>
            <div class="flex items-center gap-2 shrink-0">
              <button
                type="button"
                class="btn btn-secondary text-xs"
                aria-label={`Accept ${rev.title}`}
                disabled={busy || rev.resolution === 'accepted'}
                onclick={() => onResolveReview?.(session.id, rev.id, 'accepted')}
              >Accept</button>
              <button
                type="button"
                class="btn btn-secondary text-xs"
                aria-label={`Replace ${rev.title}`}
                disabled={busy || rev.resolution === 'replaced'}
                onclick={() => onResolveReview?.(session.id, rev.id, 'replaced')}
              >Replace</button>
              <button
                type="button"
                class="btn btn-secondary text-xs"
                aria-label={`Remove ${rev.title}`}
                disabled={busy || rev.resolution === 'removed'}
                onclick={() => onResolveReview?.(session.id, rev.id, 'removed')}
              >Remove</button>
            </div>
          </div>
        {/each}
      </div>
    {/if}
  </section>
</div>
