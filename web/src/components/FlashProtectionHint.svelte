<script>
  // A light hint on Disaster Recovery when the Flash Drive is in no backup job
  // (#796). It sits outside the Setup Readiness Checklist on purpose.
  import { ICONS } from '../lib/icons.js'

  /** @type {{ protection: { known: boolean, groups: { flash?: Array<{ state: string }> } } }} */
  let { protection } = $props()

  let show = $derived(Boolean(protection?.known) && (protection?.groups?.flash ?? []).some((it) => it.state === 'unprotected'))
</script>

{#if show}
  <div class="bg-surface-2 border border-border rounded-xl p-4 mb-8 flex items-start gap-3" data-flash-hint>
    <svg aria-hidden="true" class="w-5 h-5 text-info shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.info}/></svg>
    <div class="space-y-1">
      <p class="text-sm font-medium text-text">Your flash drive is not backed up</p>
      <p class="text-xs text-text-muted">
        The USB Database Shadow keeps Vault's own database only. Your array assignments, licence key and plugin settings live in
        <code class="font-mono">/boot/config</code>, and a new flash drive needs them.
      </p>
      <a href="#/jobs" class="action-link inline-block text-xs text-vault-text hover:underline font-medium">Add the Flash Drive to a backup job →</a>
    </div>
  </div>
{/if}
