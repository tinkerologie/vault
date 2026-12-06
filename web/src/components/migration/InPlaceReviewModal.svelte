<script>
  import { api } from '../../lib/api.js'
  import { ICONS } from '../../lib/icons.js'
  import InlineSpinner from '../InlineSpinner.svelte'

  let {
    sessionId,
    artifact,
    onClose,
    onRestored,
  } = $props()

  const INPLACE_ELIGIBLE_TYPES = new Set(['container_archive', 'template', 'extra_files'])

  let loadingPlan = $state(false)
  let plan = $state(null)
  let planError = $state('')
  let confirmed = $state(false)
  let executing = $state(false)
  let cancelling = $state(false)
  let execError = $state('')
  let needsReReview = $state(false)
  let result = $state(null)
  let dialogEl = $state(null)

  let isExportOnly = $derived(
    artifact?.artifact_type === 'vm_metadata' || artifact?.artifact_type === 'flash_backup',
  )
  let isEligible = $derived(INPLACE_ELIGIBLE_TYPES.has(artifact?.artifact_type))
  let integrityFailed = $derived(artifact?.integrity_status === 'failed')

  async function loadPlan() {
    if (!artifact?.id || !isEligible || integrityFailed) return
    loadingPlan = true
    planError = ''
    execError = ''
    needsReReview = false
    confirmed = false
    result = null
    try {
      plan = await api.planInPlaceLegacyRestore(sessionId, artifact.id)
    } catch (err) {
      plan = null
      planError = err?.message || 'Failed to build in-place restore review plan.'
    } finally {
      loadingPlan = false
    }
  }

  $effect(() => {
    if (artifact?.id && isEligible && !integrityFailed) {
      loadPlan()
    } else {
      plan = null
      planError = ''
      execError = ''
      needsReReview = false
      confirmed = false
      result = null
    }
  })

  $effect(() => {
    if (dialogEl) {
      dialogEl.focus()
    }
  })

  function handleKeydown(e) {
    if (e.key === 'Escape' && !executing) {
      e.preventDefault()
      onClose?.()
    }
  }

  function isPlanChangedError(err) {
    const msg = (err?.message || '').toLowerCase()
    return err?.status === 409 || msg.includes('plan changed') || msg.includes('new review') || msg.includes('expired')
  }

  async function handleApproveAndExecute(e) {
    e.preventDefault()
    if (!plan || !confirmed || executing || integrityFailed) return

    executing = true
    execError = ''
    needsReReview = false
    try {
      const approval = await api.approveInPlaceLegacyRestore(sessionId, artifact.id, {
        plan_hash: plan.plan_hash,
        confirmed: true,
      })
      const res = await api.executeInPlaceLegacyRestore(sessionId, artifact.id, {
        approval_id: approval.approval_id,
        plan_hash: approval.plan_hash,
      })
      result = res
      onRestored?.(res)
    } catch (err) {
      execError = err?.message || 'In-place legacy restore failed.'
      if (isPlanChangedError(err)) {
        needsReReview = true
        confirmed = false
      }
    } finally {
      executing = false
      cancelling = false
    }
  }

  async function handleCancelExecution() {
    if (!executing || cancelling) return
    cancelling = true
    try {
      await api.cancelAppdataMigrationOperation(sessionId)
    } catch {
      // Ignore cancel transport errors; the active restore request will settle.
    }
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
</script>

<svelte:window onkeydown={handleKeydown} />

<div class="fixed inset-0 z-50 flex items-center justify-center p-3 sm:p-6 bg-black/60 backdrop-blur-xs">
  <button
    type="button"
    class="fixed inset-0 cursor-default"
    aria-label="Close in-place restore review dialog backdrop"
    tabindex="-1"
    onclick={() => { if (!executing) onClose?.() }}
  ></button>

  <div
    bind:this={dialogEl}
    role="dialog"
    aria-modal="true"
    aria-labelledby="inplace-review-title"
    tabindex="-1"
    class="relative z-10 w-full max-w-3xl max-h-[90vh] flex flex-col rounded-xl bg-surface border border-border shadow-xl overflow-hidden focus:outline-none"
  >
    <div class="flex items-start justify-between gap-3 px-5 py-4 border-b border-border bg-surface-2">
      <div class="min-w-0">
        <div class="flex items-center gap-2 flex-wrap">
          <h2 id="inplace-review-title" class="text-base font-semibold text-text">
            Review In-Place Legacy Restore
          </h2>
          <span class="px-2 py-0.5 rounded-full text-2xs font-medium bg-warning/10 text-warning border border-warning/30">
            Live Host Write
          </span>
        </div>
        <p class="text-xs text-text-muted font-mono mt-0.5 break-all">
          {artifact?.artifact_name}
          {#if artifact?.compression}
            · {artifact.compression}
          {/if}
        </p>
      </div>
      <button
        type="button"
        class="btn btn-secondary text-xs shrink-0"
        aria-label="Close in-place restore review dialog"
        disabled={executing}
        onclick={() => onClose?.()}
      >
        Close
      </button>
    </div>

    <div class="p-5 overflow-y-auto space-y-4">
      {#if !isEligible}
        <div role="alert" class="rounded-lg border border-danger/30 bg-danger/10 p-4 text-xs text-danger space-y-1.5">
          <div class="font-semibold text-sm flex items-center gap-1.5">
            <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/>
            </svg>
            <span>In-place restoration is not allowed for this artifact</span>
          </div>
          {#if isExportOnly}
            <p class="text-text">
              {artifact?.artifact_type === 'vm_metadata' ? 'VM metadata (vm_meta.tgz)' : 'Flash backup ZIP archives'} remain alternate-location export-only and cannot enter in-place host recovery. Use "Export to Alternate" instead.
            </p>
          {:else}
            <p class="text-text">
              This artifact type ({artifact?.artifact_type}) is not eligible for in-place host restoration.
            </p>
          {/if}
        </div>
      {:else if integrityFailed}
        <div role="alert" class="rounded-lg border border-danger/30 bg-danger/10 p-4 text-xs text-danger space-y-1">
          <div class="font-semibold">Integrity verification failed</div>
          <p>
            This artifact failed checksum or archive verification and cannot be restored in place.
            {#if artifact?.integrity_error}
              ({artifact.integrity_error})
            {/if}
          </p>
        </div>
      {:else if loadingPlan}
        <div class="flex items-center gap-2.5 py-8 justify-center text-xs text-text-muted" role="status">
          <InlineSpinner size="sm" />
          <span>Inspecting legacy archive and host targets...</span>
        </div>
      {:else if planError}
        <div role="alert" class="rounded-lg border border-danger/30 bg-danger/10 p-4 text-xs text-danger space-y-2">
          <div class="font-semibold">Could not generate in-place restore plan</div>
          <p>{planError}</p>
          <button type="button" class="btn btn-secondary text-xs" onclick={loadPlan}>
            Retry Review
          </button>
        </div>
      {:else if result}
        <div
          role="status"
          class="rounded-lg border p-4 space-y-3 text-xs {result.status === 'partial' ? 'border-warning/40 bg-warning/10' : 'border-success/30 bg-success/10'}"
        >
          <div class="font-semibold text-sm flex items-center gap-1.5 {result.status === 'partial' ? 'text-warning' : 'text-success'}">
            <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={result.status === 'partial' ? ICONS.warning : ICONS.check}/>
            </svg>
            <span>
              {result.status === 'partial' ? 'In-place restore completed with container restart warnings' : 'In-place restore completed'}
            </span>
          </div>
          <div class="text-text space-y-1">
            <div>
              Restored {result.files_restored} file(s) ({formatBytes(result.bytes_restored)})
              {#if result.job_run_id}
                · History Run #{result.job_run_id}
              {/if}
            </div>
            {#if result.resolved_targets?.length > 0}
              <div>
                Targets: <span class="font-mono break-all">{result.resolved_targets.join(', ')}</span>
              </div>
            {/if}
          </div>

          {#if result.container_outcomes?.length > 0}
            <div class="pt-2 border-t border-border/60 space-y-1.5">
              <div class="font-semibold text-text">Container Lifecycle Outcomes</div>
              <ul class="space-y-1">
                {#each result.container_outcomes as c (c.name)}
                  <li class="flex flex-wrap items-center justify-between gap-2 rounded bg-surface px-2.5 py-1.5 border border-border">
                    <span class="font-mono font-medium text-text">{c.name}</span>
                    <span class={c.restart_error || c.stop_error ? 'text-danger font-medium' : 'text-success'}>
                      {#if c.stop_error}
                        Stop failed: {c.stop_error}
                      {:else if c.restart_error}
                        Restart failed: {c.restart_error}
                      {:else if c.stopped && c.restarted}
                        Stopped &amp; restarted
                      {:else}
                        Not running (unchanged)
                      {/if}
                    </span>
                  </li>
                {/each}
              </ul>
            </div>
          {/if}
        </div>
      {:else if plan}
        <!-- Plan metadata -->
        <div class="rounded-lg border border-border bg-surface-2 p-3.5 text-xs space-y-1.5">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="font-semibold text-text">Reviewed Plan Binding</span>
            <span class="font-mono text-2xs text-text-muted" title={plan.plan_hash}>
              Hash: {plan.plan_hash?.slice(0, 16)}…
            </span>
          </div>
          <div class="text-text-muted break-all">
            Target(s): <span class="font-mono text-text">{plan.resolved_targets?.join(', ') || '–'}</span>
          </div>
        </div>

        {#if plan.unverified_warning}
          <div role="status" class="rounded-lg border border-warning/30 bg-warning/10 p-3 text-xs text-warning">
            <span class="font-semibold">Unverified artifact:</span> {plan.unverified_warning}
          </div>
        {/if}

        <!-- Containers to stop -->
        <section class="rounded-lg border border-border bg-surface-2/60 p-3.5 space-y-1.5 text-xs" aria-label="Containers to stop">
          <div class="font-semibold text-text">Containers to Stop &amp; Restart</div>
          {#if plan.containers_to_stop?.length > 0}
            <ul class="space-y-1">
              {#each plan.containers_to_stop as c (c.name)}
                <li class="flex items-center justify-between gap-2">
                  <span class="font-mono text-text">{c.name}</span>
                  <span class="px-2 py-0.5 rounded-full text-2xs font-medium bg-warning/10 text-warning border border-warning/30">
                    {c.running ? 'Running — will stop & restart' : 'Stopped'}
                  </span>
                </li>
              {/each}
            </ul>
          {:else}
            <p class="text-text-muted">No running containers will be stopped.</p>
          {/if}
        </section>

        <!-- Write effects breakdown -->
        <div class="grid grid-cols-1 md:grid-cols-3 gap-3 text-xs">
          <section class="rounded-lg border border-danger/30 bg-danger/5 p-3 space-y-1.5" aria-label="Replaced paths">
            <div class="font-semibold text-danger">Replaced Paths ({plan.replaced_paths?.length ?? 0})</div>
            {#if plan.replaced_paths?.length > 0}
              <ul class="space-y-0.5 font-mono text-2xs text-text max-h-36 overflow-y-auto break-all">
                {#each plan.replaced_paths as p (p)}
                  <li>{p}</li>
                {/each}
              </ul>
            {:else}
              <p class="text-text-muted">None</p>
            {/if}
          </section>

          <section class="rounded-lg border border-warning/30 bg-warning/5 p-3 space-y-1.5" aria-label="Merged paths">
            <div class="font-semibold text-warning">Merged Directories ({plan.merged_paths?.length ?? 0})</div>
            {#if plan.merged_paths?.length > 0}
              <ul class="space-y-0.5 font-mono text-2xs text-text max-h-36 overflow-y-auto break-all">
                {#each plan.merged_paths as p (p)}
                  <li>{p}</li>
                {/each}
              </ul>
            {:else}
              <p class="text-text-muted">None</p>
            {/if}
          </section>

          <section class="rounded-lg border border-info/30 bg-info/5 p-3 space-y-1.5" aria-label="Created paths">
            <div class="font-semibold text-info">Created Paths ({plan.created_paths?.length ?? 0})</div>
            {#if plan.created_paths?.length > 0}
              <ul class="space-y-0.5 font-mono text-2xs text-text max-h-36 overflow-y-auto break-all">
                {#each plan.created_paths as p (p)}
                  <li>{p}</li>
                {/each}
              </ul>
            {:else}
              <p class="text-text-muted">None</p>
            {/if}
          </section>
        </div>

        <!-- Host-level effects & Unsupported operations -->
        <div class="grid grid-cols-1 sm:grid-cols-2 gap-3 text-xs">
          <section class="rounded-lg border border-warning/30 bg-warning/5 p-3 space-y-1" aria-label="Host-level effects">
            <div class="font-semibold text-warning">Host-Level Effects</div>
            <ul class="list-disc pl-4 space-y-1 text-text">
              {#each plan.host_level_effects || [] as item, idx (idx)}
                <li>{item}</li>
              {/each}
            </ul>
          </section>

          <section class="rounded-lg border border-border bg-surface-2 p-3 space-y-1" aria-label="Unsupported operations">
            <div class="font-semibold text-text">Unsupported Operations (Not Performed)</div>
            <ul class="list-disc pl-4 space-y-1 text-text-muted">
              {#each plan.unsupported_operations || [] as item, idx (idx)}
                <li>{item}</li>
              {/each}
            </ul>
          </section>
        </div>

        {#if execError}
          <div role="alert" class="rounded-lg border border-danger/30 bg-danger/10 p-3 text-xs text-danger space-y-2">
            <div>{execError}</div>
            {#if needsReReview}
              <div class="flex items-center justify-between gap-2 flex-wrap">
                <span class="text-text font-medium">The target state or archive changed since review. Re-review the plan before approving again.</span>
                <button type="button" class="btn btn-secondary text-xs" onclick={loadPlan}>
                  Re-review Plan
                </button>
              </div>
            {/if}
          </div>
        {/if}

        <form onsubmit={handleApproveAndExecute} class="space-y-4 pt-2 border-t border-border">
          <label class="flex items-start gap-2.5 text-xs text-text cursor-pointer">
            <input
              type="checkbox"
              bind:checked={confirmed}
              disabled={executing || needsReReview}
              class="mt-0.5 rounded border-border"
            />
            <span>
              I have reviewed the exact host targets, container stops, replaced/merged/created paths, and host-level effects above, and I approve executing this in-place restore.
            </span>
          </label>

          <div class="flex items-center justify-end gap-2">
            {#if executing}
              <button
                type="button"
                class="btn btn-secondary text-xs"
                disabled={cancelling}
                onclick={handleCancelExecution}
              >
                {cancelling ? 'Cancelling...' : 'Cancel Restore'}
              </button>
            {:else}
              <button
                type="button"
                class="btn btn-secondary text-xs"
                onclick={() => onClose?.()}
              >
                Cancel
              </button>
            {/if}
            <button
              type="submit"
              class="btn btn-danger text-xs inline-flex items-center gap-1.5"
              disabled={!confirmed || executing || needsReReview}
            >
              {#if executing}
                <InlineSpinner size="xs" />
                <span>Executing In-Place Restore...</span>
              {:else}
                <span>Approve &amp; Execute In-Place Restore</span>
              {/if}
            </button>
          </div>
        </form>
      {/if}
    </div>
  </div>
</div>
