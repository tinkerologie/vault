<script>
  /**
   * AutoUpdateOption – Job-level post-backup container auto-update (#801).
   *
   * Props:
   * - enabled (bindable): the Job toggle, off by default
   */
  import Switch from './Switch.svelte'

  let { enabled = $bindable(false) } = $props()

  const uid = $props.id()
</script>

<div class="flex items-start gap-3">
  <Switch
    native
    bind:checked={enabled}
    label="Auto-update containers after backup"
    aria-describedby="{uid}-help"
    class="mt-0.5"
  />
  <div>
    <p class="text-sm text-text">Auto-update containers after backup</p>
    <p id="{uid}-help" class="text-xs text-text-dim mt-0.5">
      Once a container has been backed up, Vault pulls its image tag and, if a newer image arrived, recreates the
      container on it with the same settings. If the new container does not start or fails its health check, Vault
      rolls back to the previous image. Containers pinned to a digest, managed by Docker Compose, kept running or
      not backed up in the run are skipped.
    </p>
  </div>
</div>
