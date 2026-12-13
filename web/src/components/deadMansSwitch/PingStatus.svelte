<script>
  // Last ping status for a Dead Man's Switch (#788): a word and an icon, so
  // the state never rests on colour alone. Quiet when off or never used.
  import { formatDate } from '../../lib/utils.js'
  import { lastPing } from '../../lib/deadMansSwitch.js'

  /** @type {{ sw: { enabled?: boolean, last_status?: string, last_ping_at?: string | null, last_error?: string, last_error_at?: string | null } }} */
  let { sw } = $props()

  let status = $derived(lastPing(sw, formatDate))
  const STYLES = {
    ok: 'bg-success/10 text-success',
    unhealthy: 'bg-warning/10 text-warning',
    error: 'bg-danger/10 text-danger',
    none: 'bg-surface-4 text-text-muted',
  }
  const ICONS = { ok: '✓', unhealthy: '!', error: '×', none: '–' }
</script>

{#if sw.enabled || sw.last_status}
  <div class="text-right min-w-0" data-testid="dms-status">
    <span class="inline-flex items-center gap-1 text-xs px-2.5 py-1 rounded-full font-medium whitespace-nowrap {STYLES[status.kind]}">
      <span aria-hidden="true">{ICONS[status.kind]}</span>Last ping: {status.label}
    </span>
    <p class="mt-1 text-xs text-text-muted break-words">{status.text}</p>
  </div>
{:else}
  <span class="text-xs text-text-dim" data-testid="dms-status">Off</span>
{/if}
