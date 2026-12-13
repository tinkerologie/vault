<script>
  /**
   * DrillHealthSummary – compact Restore Drill counts for the Dashboard (#795),
   * from the health summary's drills_passing, drills_failing and last_drill_at.
   * Shows nothing until a drill has finished.
   */
  import { ICONS } from '../lib/icons.js'
  import { formatInt, relTime } from '../lib/utils.js'

  let { summary = null } = $props()

  const passing = $derived(Number(summary?.drills_passing ?? 0))
  const failing = $derived(Number(summary?.drills_failing ?? 0))
  const lastAt = $derived(summary?.last_drill_at ?? null)
  const dumps = (n) => `${formatInt(n)} Database Dump${n === 1 ? '' : 's'}`
</script>

{#if passing + failing > 0}
  <div
    role="region"
    aria-label="Restore Drills"
    class="flex flex-wrap items-center gap-x-3 gap-y-1 rounded-xl px-4 py-2.5 mb-4 text-sm border {failing > 0 ? 'bg-danger/10 border-danger/30' : 'bg-surface-2 border-border'}"
  >
    <svg aria-hidden="true" class="w-4 h-4 shrink-0 {failing > 0 ? 'text-danger' : 'text-success'}" fill="none" viewBox="0 0 24 24" stroke="currentColor">
      <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={failing > 0 ? ICONS.warning : ICONS.shield} />
    </svg>
    <p class="flex-1 min-w-0 text-text">
      {#if failing > 0}
        <span class="font-semibold">{dumps(failing)} failing {failing === 1 ? 'its' : 'their'} latest Restore Drill</span>{#if passing > 0}<span class="text-text-muted">, {formatInt(passing)} passing</span>{/if}
      {:else}
        <span class="font-semibold">{dumps(passing)} proven restorable</span> <span class="text-text-muted">by the latest Restore Drill</span>
      {/if}
      {#if lastAt}<span class="text-text-dim tabular-nums"> · Last drill {relTime(lastAt)}</span>{/if}
    </p>
    <a href="#/recovery/drills" class="text-xs font-medium text-vault-text hover:underline">View Restore Drills</a>
  </div>
{/if}
