<script>
  // Setup Readiness Checklist (#789). The health summary judges every step
  // and decides when the Dashboard keeps the card collapsed (all steps met
  // once, or hidden), so this only renders it. Steps are a list that can grow
  // (#795 adds a Restore Drill step): nothing here counts on five.
  import { api } from '../lib/api.js'
  import { formatDate } from '../lib/utils.js'
  import { ICONS } from '../lib/icons.js'

  let {
    checklist = null,
    // 'dashboard': open, with Hide checklist. 'recovery': behind View checklist.
    variant = 'dashboard',
    // Start open on Disaster Recovery (a link straight to the checklist).
    open = false,
    // Called after the dismissal setting is saved.
    onchange = undefined,
  } = $props()

  const uid = $props.id()
  // svelte-ignore state_referenced_locally
  let expanded = $state(variant === 'dashboard' || open)
  let saving = $state(false)
  let saveError = $state('')

  const steps = $derived(checklist?.steps ?? [])
  const total = $derived(checklist?.total_steps ?? steps.length)
  const done = $derived(checklist?.completed_steps ?? steps.filter((/** @type {{ complete: boolean }} */ s) => s.complete).length)
  const onDashboard = $derived(variant === 'dashboard')
  const canShowAgain = $derived(!onDashboard && Boolean(checklist?.dismissed) && !checklist?.completed_at && !checklist?.all_complete)

  /** @param {boolean} value */
  async function setDismissed(value) {
    saving = true
    saveError = ''
    try {
      await api.updateSettings({ setup_checklist_dismissed: value ? 'true' : 'false' })
      onchange?.(value)
    } catch (e) {
      saveError = /** @type {Error} */ (e)?.message || 'Could not save'
    } finally {
      saving = false
    }
  }
</script>

{#if checklist}
  <section id={onDashboard ? undefined : 'setup-checklist'} class="bg-surface-2 border border-border rounded-xl mb-6" aria-labelledby="{uid}-heading" data-setup-checklist={variant}>
    <div class="flex flex-wrap items-center gap-x-4 gap-y-2 px-4 py-3">
      <div class="flex-1 min-w-[12rem]">
        <h2 id="{uid}-heading" class="text-sm font-semibold text-text">Setup Readiness Checklist</h2>
        <div class="flex items-center gap-2 mt-1">
          <div
            class="h-1.5 w-24 rounded-full bg-surface-4 overflow-hidden shrink-0"
            role="progressbar"
            aria-label="Setup Readiness Checklist progress"
            aria-valuemin="0"
            aria-valuemax={total}
            aria-valuenow={done}
          >
            <div class="h-full bg-success" style="width: {total > 0 ? (done * 100) / total : 0}%"></div>
          </div>
          <p class="text-xs text-text-muted tabular-nums">{done} of {total} complete</p>
        </div>
        {#if !onDashboard && checklist.completed_at}
          <p class="text-xs text-text-dim mt-1">All steps complete since {formatDate(checklist.completed_at)}. Later problems show as warnings instead.</p>
        {/if}
      </div>
      <div class="flex flex-wrap items-center gap-2">
        {#if onDashboard}
          <button type="button" onclick={() => setDismissed(true)} disabled={saving} class="btn btn-secondary btn-sm">
            {saving ? 'Saving…' : 'Hide checklist'}
          </button>
        {:else if canShowAgain}
          <button type="button" onclick={() => setDismissed(false)} disabled={saving} class="btn btn-secondary btn-sm">
            {saving ? 'Saving…' : 'Show on the Dashboard again'}
          </button>
        {/if}
        <button
          type="button"
          onclick={() => (expanded = !expanded)}
          aria-expanded={expanded}
          aria-controls="{uid}-steps"
          class="inline-flex items-center gap-1 min-h-[36px] px-2 text-xs font-medium text-text-muted hover:text-text rounded-lg"
        >
          {#if onDashboard}{expanded ? 'Collapse checklist' : 'Expand checklist'}{:else}{expanded ? 'Hide steps' : 'View checklist'}{/if}
          <svg aria-hidden="true" class="w-4 h-4 transition-transform {expanded ? 'rotate-180' : ''}" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronDown}/></svg>
        </button>
      </div>
      {#if saveError}<p class="w-full text-xs text-danger" role="alert">{saveError}</p>{/if}
    </div>
    <div id="{uid}-steps">
      {#if expanded}
        <ol class="border-t border-border px-4 py-3 space-y-3">
          {#each steps as step (step.id)}
            <li class="flex items-start gap-3" data-step={step.id} data-complete={step.complete}>
              <span class="w-5 h-5 mt-0.5 rounded-full flex items-center justify-center shrink-0 {step.complete ? 'bg-success/15 text-success' : 'border border-border text-text-dim'}" aria-hidden="true">
                {#if step.complete}<svg class="w-3 h-3" aria-hidden="true" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="3" d={ICONS.check}/></svg>{/if}
              </span>
              <div class="min-w-0 flex-1">
                <p class="text-sm font-medium {step.complete ? 'text-text-muted' : 'text-text'}">
                  {step.title}
                  <span class="ml-1 text-2xs font-normal {step.complete ? 'text-success' : 'text-text-dim'}">{step.complete ? 'Done' : 'To do'}</span>
                </p>
                <p class="text-xs text-text-muted mt-0.5">{step.description}</p>
                {#if !step.complete && step.href}
                  <a href="#{step.href}" class="inline-block mt-1 text-xs font-medium text-vault-text hover:underline">{step.action || 'Open'} →</a>
                {/if}
              </div>
            </li>
          {/each}
        </ol>
      {/if}
    </div>
  </section>
{/if}
