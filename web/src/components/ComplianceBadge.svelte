<script>
  import { ICONS } from '../lib/icons.js'
  import { backupRuleProgress, GOAL_LABELS, GOAL_ORDER } from '../lib/backup-rule.js'

  let {
    storage = [],
    jobs = [],
    replicationSources = [],
    ondismiss,
    goalSetting = '',
    onGoalChange,
    // Items in a restore point, from the health summary; null when unknown.
    protectedCount = null,
    // Recent failed backup runs and unhealthy destinations: either keeps a
    // configured goal from reading "Met" (#885).
    failingRuns = 0,
    unhealthyDestinations = 0,
  } = $props()

  // A calm, neutral progress card (#885): it sits under the status banner, so it
  // reports progress toward the goal rather than a competing green or red verdict.
  let rule = $derived(backupRuleProgress({ storage, jobs, replicationSources, goalSetting, protectedCount, failingRuns, unhealthyDestinations }))
  let met = $derived(rule.state === 'met')

  let expanded = $state(false)

  function selectGoal(g) {
    // Choosing the default full goal saves it, so it stays chosen.
    if ((g !== rule.goal || !rule.isExplicit) && onGoalChange) onGoalChange(g)
  }
</script>

{#snippet checkIcon()}<svg aria-hidden="true" class="w-3.5 h-3.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="3" d={ICONS.check}/></svg>{/snippet}
{#snippet xMark()}<svg aria-hidden="true" class="w-3.5 h-3.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.close}/></svg>{/snippet}

{#snippet goalPicker()}
  <div class="inline-flex items-center gap-1 bg-surface-3 rounded-lg p-0.5" role="group" aria-label="Backup goal">
    {#each GOAL_ORDER as g (g)}
      <button
        type="button"
        onclick={() => selectGoal(g)}
        class="text-xs px-2.5 py-1 rounded-md transition-colors cursor-pointer whitespace-nowrap {rule.goal === g ? 'bg-surface-2 text-text font-medium shadow-sm' : 'text-text-muted hover:text-text'}"
        aria-pressed={rule.goal === g}
      >{GOAL_LABELS[g]}</button>
    {/each}
  </div>
{/snippet}

<div class="bg-surface-2 border border-border rounded-xl mb-8">
  <!-- The toggle's ::after stretches over the row, so the whole header stays
       clickable while the goal and dismiss buttons remain its siblings. -->
  <div class="relative px-5 py-4 flex items-center justify-between gap-3">
    <h2 class="min-w-0">
      <button
        type="button"
        onclick={() => expanded = !expanded}
        aria-expanded={expanded}
        class="flex flex-wrap items-center gap-x-3 gap-y-1 min-w-0 text-left cursor-pointer after:absolute after:inset-0 after:content-['']"
      >
        <span class="text-sm font-semibold text-text whitespace-nowrap">3-2-1 Backup Rule</span>
        <span class="text-xs px-2.5 py-1 rounded-full font-medium inline-flex items-center gap-1 whitespace-nowrap bg-surface-3 {met ? 'text-text' : 'text-text-muted'}">
          {#if met}{@render checkIcon()}{/if}{rule.label}
        </span>
      </button>
    </h2>
    <div class="relative flex items-center gap-3 pointer-events-none">
      {#if onGoalChange}<div class="hidden md:block pointer-events-auto">{@render goalPicker()}</div>{/if}
      {#if ondismiss}
        <button
          type="button"
          onclick={ondismiss}
          class="hit-target pointer-events-auto text-text-muted hover:text-text p-1 -m-1 rounded transition-colors cursor-pointer"
          title="Hide – re-enable in Settings"
          aria-label="Hide 3-2-1 Backup Rule"
        >
          {@render xMark()}
        </button>
      {/if}
      <svg aria-hidden="true" class="w-4 h-4 text-text-muted transition-transform {expanded ? 'rotate-180' : ''}" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronDown}/></svg>
    </div>
  </div>
  {#if expanded}
    <div class="px-5 pb-4 space-y-3 border-t border-border/50 pt-3">
      <!-- On small screens the picker lives here instead of the header. -->
      {#if onGoalChange}<div class="md:hidden">{@render goalPicker()}</div>{/if}

      <p class="text-xs text-text-muted">
        Goal: <strong class="text-text">{GOAL_LABELS[rule.goal]}</strong>{rule.isExplicit ? '' : ' (the default — choose a simpler goal if it suits your setup)'}
      </p>

      <div class="text-xs flex flex-wrap gap-x-4 gap-y-1.5">
        {#each rule.criteria as c (c.label)}
          <p class="inline-flex items-center gap-1.5 {c.met ? 'text-text' : 'text-text-muted'}">
            {#if c.met}{@render checkIcon()}{:else}{@render xMark()}{/if}{c.label}
          </p>
        {/each}
      </div>

      {#if rule.message}
        <div class="text-xs text-text-muted bg-surface-3 rounded-lg p-3 inline-flex items-center gap-1.5">
          {#if met}{@render checkIcon()}{/if}{rule.message}
        </div>
      {:else}
        <div class="text-xs text-text-muted bg-surface-3 rounded-lg p-3 space-y-1">
          <p class="font-medium text-text mb-1">To reach this goal:</p>
          {#each rule.criteria.filter(c => !c.met) as c (c.label)}
            <p>• {c.hint}</p>
          {/each}
        </div>
      {/if}
    </div>
  {/if}
</div>
