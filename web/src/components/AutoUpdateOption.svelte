<script>
  /**
   * AutoUpdateOption – Job-level post-backup container auto-update (#801).
   *
   * Props:
   * - enabled (bindable): the Job toggle, off by default
   * - observeSeconds (bindable): how long a container without a Docker
   *   HEALTHCHECK must keep running on its new image (30-300, default 30)
   */
  import Switch from './Switch.svelte'

  const MIN_OBSERVE = 30
  const MAX_OBSERVE = 300

  let { enabled = $bindable(false), observeSeconds = $bindable(30) } = $props()

  const uid = $props.id()

  /** @param {Event & { currentTarget: HTMLInputElement }} e */
  function setObserve(e) {
    const n = Number.parseInt(e.currentTarget.value, 10)
    const value = Number.isFinite(n) ? Math.min(Math.max(n, MIN_OBSERVE), MAX_OBSERVE) : MIN_OBSERVE
    e.currentTarget.value = String(value)
    observeSeconds = value
  }
</script>

<div class="flex items-start gap-3">
  <Switch
    native
    bind:checked={enabled}
    label="Auto-update containers after backup"
    aria-describedby="{uid}-help {uid}-data"
    class="mt-0.5"
  />
  <div>
    <p class="text-sm text-text">Auto-update containers after backup</p>
    <p id="{uid}-help" class="text-xs text-text-dim mt-0.5">
      Once a container has been backed up, Vault asks its registry whether the image tag has a newer image and pulls
      only then. It recreates the container on the new image with the same settings, keeping the old container until
      the new one passes its health check, and rolls back to the previous image if it does not. Containers pinned to a
      digest, managed by Docker Compose, kept running or not fully backed up in the run are skipped. In a Container
      Group the whole group stops while a member is updated.
    </p>
    <p id="{uid}-data" class="text-xs text-text-muted mt-1" role="note">
      A rollback restores the previous image, not the appdata. If the new version changed its data before it failed,
      restore the container from that run's Restore Point.
    </p>
    {#if enabled}
      <div class="mt-2">
        <label for="{uid}-observe" class="block text-xs font-medium text-text-muted mb-1">
          Keep running for (seconds)
        </label>
        <input
          id="{uid}-observe"
          type="number"
          inputmode="numeric"
          min={MIN_OBSERVE}
          max={MAX_OBSERVE}
          step="1"
          value={observeSeconds}
          onchange={setObserve}
          aria-describedby="{uid}-observe-help"
          class="w-32 px-3 py-1.5 bg-surface-3 border border-border rounded-lg text-sm text-text"
        />
        <p id="{uid}-observe-help" class="text-xs text-text-dim mt-1">
          A container without a Docker HEALTHCHECK must keep running this long, without restarting, before Vault keeps
          the new image ({MIN_OBSERVE}–{MAX_OBSERVE} seconds).
        </p>
      </div>
    {/if}
  </div>
</div>
