<script>
  /**
   * ContainerItemOverrides – per-container orchestration settings (#798),
   * the Snapshot-and-Resume override (#799), Container Group membership
   * (#800) and the post-backup auto-update override (#801).
   *
   * Props:
   * - name: container name, used in accessible labels
   * - settings: the item's parsed settings object
   * - groups: Container Group names already used in the Job (suggestions)
   * - onchange(patch): called with the changed keys; a null value removes the key
   */
  import { MAX_STOP_TIMEOUT_SECONDS } from '../lib/jobForm.js'

  let { name, settings = {}, groups = [], onchange } = $props()

  const MAX_GROUP_LENGTH = 64

  const uid = $props.id()

  let noStop = $derived(settings?.no_stop === true)
  let snapshot = $derived(['on', 'off'].includes(settings?.snapshot_resume) ? settings.snapshot_resume : 'inherit')
  let timeout = $derived(Number(settings?.stop_timeout_seconds) > 0 ? Number(settings.stop_timeout_seconds) : '')
  let group = $derived(typeof settings?.group === 'string' ? settings.group.trim() : '')
  let skipBackup = $derived(group !== '' && settings?.skip_backup === true)
  let autoUpdate = $derived(['on', 'off'].includes(settings?.auto_update) ? settings.auto_update : 'inherit')
  // Auto-update replaces a container Vault stopped and backed up in the run.
  let autoUpdateBlocked = $derived(noStop || skipBackup)

  /** @param {Event & { currentTarget: HTMLInputElement }} e */
  function setGroup(e) {
    const value = e.currentTarget.value.trim().slice(0, MAX_GROUP_LENGTH)
    e.currentTarget.value = value
    // Coordinate stop/start only needs a group, so it goes with it.
    onchange(value ? { group: value } : { group: null, skip_backup: null })
  }

  /** @param {Event & { currentTarget: HTMLInputElement }} e */
  function setTimeoutValue(e) {
    const n = Number.parseInt(e.currentTarget.value, 10)
    const value = Number.isFinite(n) && n > 0 ? Math.min(n, MAX_STOP_TIMEOUT_SECONDS) : null
    e.currentTarget.value = value === null ? '' : String(value)
    onchange({ stop_timeout_seconds: value })
  }
</script>

<div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
  <label class="flex items-start gap-2.5 py-1 cursor-pointer">
    <input
      type="checkbox"
      checked={noStop}
      onchange={(e) => onchange({ no_stop: e.currentTarget.checked })}
      aria-label="Keep {name} running"
      class="mt-0.5 w-4 h-4 rounded border-border bg-surface-3 text-vault-text focus:ring-2 focus:ring-vault/50"
    />
    <span class="text-xs">
      <span class="font-medium text-text">Keep running</span>
      <span class="block text-text-dim mt-0.5">Back up this container without stopping it.</span>
    </span>
  </label>
  <div>
    <label for="{uid}-timeout" class="block text-xs font-medium text-text-muted mb-1">
      Stop timeout (seconds)<span class="sr-only"> for {name}</span>
    </label>
    <input
      id="{uid}-timeout"
      type="number"
      inputmode="numeric"
      min="1"
      max={MAX_STOP_TIMEOUT_SECONDS}
      step="1"
      placeholder="Job default"
      value={timeout}
      onchange={setTimeoutValue}
      disabled={noStop}
      class="w-32 px-3 py-1.5 bg-surface-3 border border-border rounded-lg text-sm text-text disabled:opacity-60 max-lg:min-h-11"
    />
  </div>
  <div>
    <label for="{uid}-group" class="block text-xs font-medium text-text-muted mb-1">
      Container Group <span class="sr-only">for {name}</span>
    </label>
    <input
      id="{uid}-group"
      type="text"
      list="{uid}-groups"
      maxlength={MAX_GROUP_LENGTH}
      autocomplete="off"
      placeholder="None"
      value={group}
      onchange={setGroup}
      aria-describedby="{uid}-group-help"
      class="w-48 px-3 py-1.5 bg-surface-3 border border-border rounded-lg text-sm text-text max-lg:min-h-11"
    />
    <datalist id="{uid}-groups">
      {#each groups as g (g)}
        <option value={g}></option>
      {/each}
    </datalist>
    <p id="{uid}-group-help" class="text-xs text-text-dim mt-1">Containers in one group stop, back up and start together.</p>
  </div>
  <label class="flex items-start gap-2.5 py-1 {group ? 'cursor-pointer' : 'cursor-not-allowed'}">
    <input
      type="checkbox"
      checked={skipBackup}
      disabled={!group}
      onchange={(e) => onchange({ skip_backup: e.currentTarget.checked })}
      aria-label="Coordinate stop/start only for {name}"
      aria-describedby="{uid}-skip-help"
      class="mt-0.5 w-4 h-4 rounded border-border bg-surface-3 text-vault-text focus:ring-2 focus:ring-vault/50 disabled:opacity-60"
    />
    <span class="text-xs">
      <span class="font-medium text-text">Coordinate stop/start only</span>
      <span id="{uid}-skip-help" class="block text-text-dim mt-0.5">
        {#if group}
          Stopped and started with its group, but not backed up.
        {:else}
          Put this container in a Container Group first.
        {/if}
      </span>
    </span>
  </label>
  <div class="sm:col-span-2">
    <label for="{uid}-snapshot" class="block text-xs font-medium text-text-muted mb-1">
      Snapshot-and-Resume<span class="sr-only">{` for ${name}`}</span>
    </label>
    <select
      id="{uid}-snapshot"
      value={snapshot}
      onchange={(e) => onchange({ snapshot_resume: e.currentTarget.value === 'inherit' ? null : e.currentTarget.value })}
      disabled={noStop}
      aria-describedby={noStop ? `${uid}-snapshot-help` : undefined}
      class="w-48 px-3 py-1.5 bg-surface-3 border border-border rounded-lg text-sm text-text disabled:opacity-60 max-lg:min-h-11"
    >
      <option value="inherit">Use the Job setting</option>
      <option value="on">On</option>
      <option value="off">Off</option>
    </select>
    {#if noStop}
      <p id="{uid}-snapshot-help" class="text-xs text-text-dim mt-1">A container kept running is never stopped or snapshotted.</p>
    {/if}
  </div>
  <div class="sm:col-span-2">
    <label for="{uid}-update" class="block text-xs font-medium text-text-muted mb-1">
      Auto-update<span class="sr-only">{` for ${name}`}</span>
    </label>
    <select
      id="{uid}-update"
      value={autoUpdate}
      onchange={(e) => onchange({ auto_update: e.currentTarget.value === 'inherit' ? null : e.currentTarget.value })}
      disabled={autoUpdateBlocked}
      aria-describedby={autoUpdateBlocked ? `${uid}-update-help` : undefined}
      class="w-48 px-3 py-1.5 bg-surface-3 border border-border rounded-lg text-sm text-text disabled:opacity-60 max-lg:min-h-11"
    >
      <option value="inherit">Use the Job setting</option>
      <option value="on">On</option>
      <option value="off">Off</option>
    </select>
    {#if autoUpdateBlocked}
      <p id="{uid}-update-help" class="text-xs text-text-dim mt-1">
        {noStop
          ? 'A container kept running is never stopped, so it is never auto-updated.'
          : 'A Coordinate stop/start only container is not backed up, so it is never auto-updated.'}
      </p>
    {/if}
  </div>
</div>
