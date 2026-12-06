<script>
  import { ICONS } from '../../lib/icons.js'

  let {
    session,
    cutover = null,
    loading = false,
    busy = false,
    unmetGates = [],
    onRefreshCutover,
    onComplete,
    onBack,
  } = $props()

  let confirmed = $state(false)

  let gates = $derived(cutover?.gates || [])
  let checklist = $derived(cutover?.manual_checklist || [])
  let schedules = $derived(cutover?.schedules || [])
  let effectiveUnmet = $derived(
    unmetGates?.length
      ? unmetGates
      : (cutover?.unmet_gates || [])
  )
  let readyForCutover = $derived(Boolean(cutover?.ready_for_cutover))
  let completed = $derived(Boolean(cutover?.completed || session?.status === 'completed'))
  let confirmedAt = $derived(cutover?.cutover_confirmed_at || session?.cutover_confirmed_at || null)
  let canSubmit = $derived(readyForCutover && confirmed && !busy && !loading && !completed)

  function handleSubmit() {
    if (!canSubmit) return
    onComplete?.(session.id, { confirmed: true })
  }

  function formatTimestamp(ts) {
    if (!ts) return ''
    try {
      return new Date(ts).toLocaleString()
    } catch {
      return String(ts)
    }
  }
</script>

<div class="space-y-6">
  <div class="flex flex-wrap items-center justify-between gap-3">
    <div>
      <h2 class="text-lg font-semibold text-text">Guided Cutover &amp; Completion</h2>
      <p class="text-sm text-text-muted mt-0.5">
        Verify every migration readiness gate, follow the manual Unraid cutover checklist, and explicitly confirm when you are ready to mark this Migration Session Completed.
      </p>
    </div>
    <div class="flex flex-wrap items-center gap-2">
      <button
        type="button"
        class="btn btn-secondary"
        disabled={busy || loading}
        onclick={() => onRefreshCutover?.(session.id)}
      >
        {loading ? 'Checking…' : 'Re-check Readiness'}
      </button>
      <button type="button" class="btn btn-secondary" onclick={() => onBack?.()}>
        Back to Validation
      </button>
    </div>
  </div>

  {#if completed}
    <div
      role="status"
      class="bg-success/10 border border-success/30 text-success rounded-xl p-4 flex items-start gap-3"
    >
      <svg aria-hidden="true" class="w-5 h-5 shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.checkCircle} />
      </svg>
      <div class="text-sm space-y-1">
        <div class="font-semibold">Migration Session Completed</div>
        <p class="text-text-muted">
          Cutover was explicitly confirmed{confirmedAt ? ` on ${formatTimestamp(confirmedAt)}` : ''}.
          Your Legacy History Jobs remain read-only for historical recovery, and Vault has not modified your AppData Backup plugin or legacy archives.
        </p>
      </div>
    </div>
  {/if}

  {#if loading && !cutover}
    <div class="bg-surface-2 border border-border rounded-xl p-6 text-sm text-text-muted">
      Evaluating cutover readiness gates…
    </div>
  {:else if cutover}
    <!-- Readiness Gates Summary -->
    <section aria-labelledby="cutover-gates-heading" class="bg-surface-2 border border-border rounded-xl p-5 space-y-4">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <h3 id="cutover-gates-heading" class="text-base font-semibold text-text">
          Cutover Readiness Gates
        </h3>
        {#if completed}
          <span class="px-2.5 py-0.5 rounded-full text-xs font-medium bg-success/10 text-success border border-success/30">
            Completed
          </span>
        {:else if readyForCutover}
          <span class="px-2.5 py-0.5 rounded-full text-xs font-medium bg-success/10 text-success border border-success/30">
            Ready for Cutover
          </span>
        {:else}
          <span class="px-2.5 py-0.5 rounded-full text-xs font-medium bg-warning/10 text-warning border border-warning/30">
            Not Ready ({effectiveUnmet.length} gate{effectiveUnmet.length === 1 ? '' : 's'} unmet)
          </span>
        {/if}
      </div>

      <ul class="divide-y divide-border" aria-label="Cutover readiness gates">
        {#each gates as gate (gate.key)}
          <li class="py-3 flex flex-wrap items-start justify-between gap-3">
            <div class="space-y-0.5 min-w-0 flex-1">
              <div class="text-sm font-medium text-text">{gate.label}</div>
              {#if !gate.passed && gate.reason}
                <p class="text-xs text-warning">{gate.reason}</p>
              {/if}
            </div>
            <span
              class="shrink-0 px-2.5 py-0.5 rounded-full text-xs font-medium {gate.passed
                ? 'bg-success/10 text-success border border-success/30'
                : 'bg-warning/10 text-warning border border-warning/30'}"
            >
              {gate.passed ? 'Passed' : 'Action Required'}
            </span>
          </li>
        {/each}
      </ul>

      {#if schedules.length > 0}
        <div class="pt-2 border-t border-border">
          <div class="text-xs font-semibold uppercase tracking-wide text-text-muted mb-2">
            Schedule Readiness
          </div>
          <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
            {#each schedules as sc (sc.schedule_key)}
              <div class="bg-surface-3 border border-border rounded-lg p-3 text-xs space-y-1">
                <div class="flex items-center justify-between gap-2">
                  <span class="font-semibold text-text">{sc.label || sc.schedule_key}</span>
                  <span
                    class="px-2 py-0.5 rounded-full font-medium {sc.ready
                      ? 'bg-success/10 text-success border border-success/30'
                      : 'bg-warning/10 text-warning border border-warning/30'}"
                  >
                    {sc.ready ? 'Ready' : 'Pending'}
                  </span>
                </div>
                <div class="text-text-muted">
                  Review: <span class="text-text">{sc.review_status}</span> ·
                  Backup Verification: <span class="text-text">{sc.archive_verification_status}</span> ·
                  Restore Drill: <span class="text-text">{sc.restore_drill_status}</span>
                </div>
              </div>
            {/each}
          </div>
        </div>
      {/if}
    </section>

    <!-- Manual Cutover Checklist -->
    <section aria-labelledby="manual-checklist-heading" class="bg-surface-2 border border-border rounded-xl p-5 space-y-4">
      <div class="space-y-1">
        <h3 id="manual-checklist-heading" class="text-base font-semibold text-text">
          Manual Cutover Checklist
        </h3>
        <div
          role="note"
          class="bg-info/10 border border-info/30 text-text rounded-lg p-3 text-sm"
        >
          <strong class="text-info">Manual actions only:</strong>
          {cutover.manual_only_notice || 'Vault will NOT disable AppData Backup schedules, uninstall the AppData Backup plugin, edit config.json, or delete legacy ab_* archives automatically.'}
        </div>
      </div>

      <ol class="space-y-3" aria-label="Manual Unraid cutover steps">
        {#each checklist as item, idx (item.key)}
          <li class="bg-surface-3 border border-border rounded-lg p-4 space-y-1">
            <div class="flex flex-wrap items-center justify-between gap-2">
              <div class="text-sm font-semibold text-text">
                {idx + 1}. {item.title}
              </div>
              <span class="px-2 py-0.5 rounded-full text-xs font-medium bg-surface-2 text-text-muted border border-border">
                {item.optional ? 'Optional · Manual' : 'Manual'}
              </span>
            </div>
            {#if item.location}
              <div class="text-xs font-mono text-vault-text">{item.location}</div>
            {/if}
            <p class="text-xs text-text-muted">{item.detail}</p>
          </li>
        {/each}
      </ol>
    </section>

    <!-- Explicit Completion Confirmation -->
    {#if !completed}
      <section aria-labelledby="confirm-cutover-heading" class="bg-surface-2 border border-border rounded-xl p-5 space-y-4">
        <h3 id="confirm-cutover-heading" class="text-base font-semibold text-text">
          Confirm Migration Completion
        </h3>

        {#if !readyForCutover && effectiveUnmet.length > 0}
          <div role="alert" class="bg-warning/10 border border-warning/30 rounded-lg p-3.5 space-y-1.5">
            <div class="text-sm font-semibold text-warning">
              Cutover cannot be completed until all readiness gates pass:
            </div>
            <ul class="list-disc list-inside text-xs text-text space-y-1">
              {#each effectiveUnmet as reason, i (i)}
                <li>{reason}</li>
              {/each}
            </ul>
          </div>
        {/if}

        <label class="flex items-start gap-3 text-sm text-text cursor-pointer">
          <input
            type="checkbox"
            class="mt-1 h-4 w-4 rounded border-border accent-vault"
            bind:checked={confirmed}
            disabled={!readyForCutover || busy}
          />
          <span>
            I understand that Vault does not disable AppData Backup schedules, uninstall the plugin, or delete legacy <code class="font-mono text-xs">ab_*</code> archives, and I confirm this Migration Session is ready to be marked Completed.
          </span>
        </label>

        <div class="flex flex-wrap items-center justify-end gap-3">
          <button
            type="button"
            class="btn btn-primary"
            disabled={!canSubmit}
            onclick={handleSubmit}
          >
            {busy ? 'Completing…' : 'Mark Migration Completed'}
          </button>
        </div>
      </section>
    {/if}
  {/if}
</div>
