<script>
  import { ICONS } from '../lib/icons.js'
  /**
   * Non-blocking warning for a Flash Drive Backup that lands unencrypted
   * (#796). Advisory only: no role="alert"; the Job still saves and runs.
   *
   * Props:
   * - id: string – element id for aria-describedby (optional)
   * - compact: boolean – one line for Job cards
   */
  let { id = undefined, compact = false } = $props()
</script>

{#if compact}
  <span {id} class="inline-flex items-center gap-1 text-xs text-warning" data-flash-unencrypted>
    <svg aria-hidden="true" class="w-3.5 h-3.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg>
    <span>Flash Drive Backup not encrypted</span>
  </span>
{:else}
  <div {id} class="mt-3 bg-warning/10 border border-warning/30 rounded-xl p-4 flex items-start gap-3" data-flash-unencrypted>
    <svg aria-hidden="true" class="w-5 h-5 text-warning shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg>
    <div class="space-y-1">
      <p class="text-sm font-medium text-warning">Warning: Flash Drive Backup without encryption</p>
      <p class="text-xs text-text-muted">
        <code class="font-mono">/boot/config</code> holds server secrets such as your licence key, user passwords, WireGuard keys and
        <code class="font-mono">vault.key</code>. Encrypt the Job, or use a Destination that encrypts what it stores, such as a
        Deduplicated Destination, unless this Destination is already encrypted or kept offline.
      </p>
    </div>
  </div>
{/if}
