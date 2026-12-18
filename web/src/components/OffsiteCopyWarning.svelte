<script>
  // No Offsite Copy warning (#785). The health summary decides when it shows:
  // backups exist, none are on a Destination that counts as offsite, and the
  // operator hasn't said they're copied offsite another way. The Dashboard and
  // Disaster Recovery share this so both offer the same acknowledge action.
  import { api } from '../lib/api.js'
  import { formatInt } from '../lib/utils.js'
  import { ICONS } from '../lib/icons.js'

  let {
    summary = null,
    // Called with the new acknowledgement after it is saved.
    onchange = undefined,
    // Disaster Recovery also shows the acknowledged state, so it can be withdrawn.
    showAcknowledged = false,
  } = $props()

  let saving = $state(false)
  let saveError = $state('')

  const offsite = $derived(summary?.offsite_copy ?? null)
  const warn = $derived(Boolean(summary?.no_offsite_copy))
  const acknowledged = $derived(Boolean(offsite?.acknowledged))
  const retained = $derived(offsite?.retained_restore_points ?? 0)

  async function setAcknowledged(value) {
    saving = true
    saveError = ''
    try {
      await api.updateSettings({ offsite_copy_acknowledged: value ? 'true' : 'false' })
      onchange?.(value)
    } catch (e) {
      saveError = e?.message || 'Could not save'
    } finally {
      saving = false
    }
  }
</script>

{#if warn}
  <div data-offsite-warning>
    <h3 class="flex items-center gap-1.5 text-sm font-medium text-text">
      <svg aria-hidden="true" class="w-4 h-4 text-warning shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg>
      No offsite copy
    </h3>
    <p class="text-xs text-text-muted mt-0.5">
      {retained > 0 ? `All ${formatInt(retained)} ${retained === 1 ? 'Restore Point is' : 'Restore Points are'}` : 'Every Restore Point is'}
      on a Destination that doesn't count as offsite. A fire, theft or power surge that takes this server could take your backups with it.
    </p>
    <div class="flex flex-wrap items-center gap-3 mt-1.5">
      <a href="#/storage" class="hit-target text-xs text-vault-text hover:underline font-medium">Back up to an offsite Destination →</a>
      <button type="button" onclick={() => setAcknowledged(true)} disabled={saving} class="hit-target text-xs font-medium text-text-muted hover:text-text underline disabled:opacity-50">
        {saving ? 'Saving…' : 'My backups are copied offsite outside Vault, or pulled by another Vault'}
      </button>
      {#if saveError}<span class="text-xs text-danger" role="alert">{saveError}</span>{/if}
    </div>
  </div>
{:else if showAcknowledged && acknowledged}
  <div class="flex flex-wrap items-center gap-3 text-xs text-text-muted" data-offsite-acknowledged>
    <span>You confirmed your backups are copied offsite outside Vault, so the No Offsite Copy warning is off.</span>
    <button type="button" onclick={() => setAcknowledged(false)} disabled={saving} class="hit-target font-medium hover:text-text underline disabled:opacity-50">
      {saving ? 'Saving…' : 'Show the warning again'}
    </button>
    {#if saveError}<span class="text-danger" role="alert">{saveError}</span>{/if}
  </div>
{/if}
