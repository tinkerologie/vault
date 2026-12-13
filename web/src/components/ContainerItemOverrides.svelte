<script>
  /**
   * ContainerItemOverrides – per-container orchestration settings (#798).
   *
   * Props:
   * - name: container name, used in accessible labels
   * - settings: the item's parsed settings object
   * - onchange(patch): called with the changed keys; a null value removes the key
   */
  let { name, settings = {}, onchange } = $props()

  const uid = $props.id()

  let noStop = $derived(settings?.no_stop === true)
  let timeout = $derived(Number(settings?.stop_timeout_seconds) > 0 ? Number(settings.stop_timeout_seconds) : '')

  /** @param {Event & { currentTarget: HTMLInputElement }} e */
  function setTimeoutValue(e) {
    const n = Number.parseInt(e.currentTarget.value, 10)
    const value = Number.isFinite(n) && n > 0 ? Math.min(n, 600) : null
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
      max="600"
      step="1"
      placeholder="Job default"
      value={timeout}
      onchange={setTimeoutValue}
      disabled={noStop}
      class="w-32 px-3 py-1.5 bg-surface-3 border border-border rounded-lg text-sm text-text disabled:opacity-60"
    />
  </div>
</div>
