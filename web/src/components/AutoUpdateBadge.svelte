<script>
  /**
   * AutoUpdateBadge – a container item's post-backup auto-update outcome in a
   * Backup Run (#801). Renders nothing unless the container was updated,
   * rolled back or failed to update; the backup result itself is unaffected.
   *
   * Props:
   * - item: a Backup Run item result with auto_update { status, reason,
   *   error, old_digest, new_digest, container_down }
   */
  let { item } = $props()

  let update = $derived(item?.auto_update && typeof item.auto_update === 'object' ? item.auto_update : null)
  let status = $derived(update?.status || '')
  let label = $derived(
    status === 'updated'
      ? 'Updated'
      : status === 'rolled_back'
        ? 'Rolled back'
        : status === 'failed'
          ? update?.container_down
            ? 'Update failed: stopped'
            : 'Update failed'
          : '',
  )
  let detail = $derived.by(() => {
    if (status === 'updated') {
      const digests = update.old_digest && update.new_digest ? `: ${update.old_digest} → ${update.new_digest}` : ''
      return `Updated to a newer image after the backup${digests}.`
    }
    if (status === 'rolled_back') {
      return `The new image failed (${update.error || 'no reason recorded'}); the container runs its previous image again. The appdata is not rolled back: if the new version changed it, restore this run's Restore Point.`
    }
    const down = update?.container_down ? ' The container is not running: start it from the Docker tab.' : ''
    return `The update did not complete: ${update?.error || 'no reason recorded'}.${down}`
  })
</script>

{#if label}
  <span
    class="text-xs px-1.5 py-0.5 rounded shrink-0 {status === 'updated' ? 'bg-vault/15 text-vault-text' : 'bg-warning/15 text-warning'}"
    title={detail}
    data-auto-update={status}
  >
    {label}<span class="sr-only">. {detail}</span>
  </span>
{/if}
