<script>
  import { api } from '../lib/api.js'
  import RestoreDrillLimits from './RestoreDrillLimits.svelte'
  import Switch from './Switch.svelte'

  // Drill settings on the Disaster Recovery page (#855): the Restore Drills
  // switch (restore_drills_enabled) and the throwaway container limits, which
  // used to live in Settings → General.
  /** @type {{
   *   settings?: Record<string, string>,
   *   readOnly?: boolean,
   *   onsaved?: (settings: Record<string, string>) => void,
   *   ondirtychange?: ((dirty: boolean) => void) | null,
   * }} */
  let { settings = {}, readOnly = false, onsaved = () => {}, ondirtychange = null } = $props()

  const uid = $props.id()
  let saving = $state(false)
  let error = $state('')
  const enabled = $derived(settings?.restore_drills_enabled !== 'false')

  async function setEnabled(next) {
    saving = true
    error = ''
    try {
      const saved = await api.updateSettings({ restore_drills_enabled: String(next) })
      onsaved(saved)
    } catch (e) {
      error = `Could not turn Restore Drills ${next ? 'on' : 'off'}: ${e?.message || 'request failed'}`
    } finally {
      saving = false
    }
  }
</script>

<section class="bg-surface-2 border border-border rounded-xl p-5 mb-8 space-y-5" aria-labelledby="{uid}-title" data-drill-settings>
  <div>
    <h2 id="{uid}-title" class="text-base font-semibold text-text">Drill settings</h2>
    <p class="text-xs text-text-muted mt-0.5">Whether Restore Drills run, and the limits of the throwaway database containers they start.</p>
  </div>

  <div class="flex items-start gap-3">
    <Switch checked={enabled} label="Restore Drills" disabled={readOnly || saving} onchange={setEnabled} aria-describedby="{uid}-switch-help" />
    <div class="min-w-0">
      <p class="text-sm text-text">Restore Drills {enabled ? 'on' : 'off'}</p>
      <p id="{uid}-switch-help" class="text-xs text-text-muted mt-0.5">
        {#if enabled}
          Manual and scheduled drills run. Turn them off to stop every drill without losing the Job drill schedules.
        {:else}
          No Restore Drill runs, manual or scheduled. Job drill schedules are kept and resume when you turn drills back on. The Setup Readiness Checklist and health summary leave drills out.
        {/if}
      </p>
      {#if error}<p class="text-xs text-danger mt-1" role="alert">{error}</p>{/if}
    </div>
  </div>

  <div class="border-t border-border pt-4">
    <h3 class="text-sm font-medium text-text mb-2">Drill containers</h3>
    <RestoreDrillLimits
      memoryMiB={settings?.drill_container_memory_mib ?? '1024'}
      timeoutMinutes={settings?.drill_container_timeout_minutes ?? '10'}
      {readOnly}
      {onsaved}
      {ondirtychange}
    />
  </div>
</section>
