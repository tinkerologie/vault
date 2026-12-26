<script>
  /**
   * DrillScheduleOptions – a Job's scheduled Restore Drills (#795).
   *
   * Props:
   * - value (bindable): the drill_schedule cron; '' means manual drills only
   * - onerror: receives why the schedule cannot be saved, or ''
   * - disabled: read-only (a replica never runs drills)
   */
  import ScheduleBuilder from './ScheduleBuilder.svelte'
  import { WEEKLY_DRILL_SCHEDULE } from '../lib/jobForm.js'

  let { value = $bindable(''), disabled = false, onerror = () => {} } = $props()

  const uid = $props.id()
  let enabled = $derived((value || '').trim() !== '')

  function toggle(e) {
    value = e.currentTarget.checked ? value || WEEKLY_DRILL_SCHEDULE : ''
  }
</script>

<div class="space-y-3">
  <label class="flex items-center gap-2 min-h-6 text-sm text-text-muted">
    <input type="checkbox" checked={enabled} onchange={toggle} {disabled} aria-describedby="{uid}-help" class="accent-vault" />
    Run Restore Drills on a schedule
  </label>
  <p id="{uid}-help" class="text-xs text-text-dim">
    A Restore Drill restores each Database Dump in the Job's latest Restore Point into throwaway staging and proves it loads.
    {#if enabled}
      A due drill starts within 10 minutes of its time, runs one at a time, and waits while a Backup Run or Restore Run
      uses the same Destination. A failed drill alerts your Notification Channels and raises an Anomaly.
    {:else}
      Manual only: run drills from Disaster Recovery or the Restore Points list.
    {/if}
  </p>
  {#if enabled}
    <button
      type="button"
      class="px-3 py-1.5 max-lg:min-h-11 text-xs font-medium rounded-lg border border-border bg-surface-3 text-text hover:bg-surface-4 aria-pressed:border-vault aria-pressed:text-vault-text"
      aria-pressed={value === WEEKLY_DRILL_SCHEDULE}
      {disabled}
      onclick={() => (value = WEEKLY_DRILL_SCHEDULE)}
    >
      Use weekly preset (Sunday 05:00)
    </button>
    <fieldset {disabled} class="bg-surface-3/50 border border-border rounded-lg p-3 disabled:opacity-60">
      <ScheduleBuilder bind:value {onerror} />
    </fieldset>
  {/if}
</div>
