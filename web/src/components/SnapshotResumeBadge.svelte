<script>
  /**
   * SnapshotResumeBadge – how a container item was quiesced in a Backup Run
   * (#799). Renders nothing unless the item used a snapshot or fell back.
   *
   * Props:
   * - item: a Backup Run item result with snapshot_mode,
   *   snapshot_fallback_reason and container_downtime_ms
   */
  import { formatDuration } from '../lib/utils.js'

  let { item } = $props()

  let mode = $derived(item?.snapshot_mode || '')
  let downtime = $derived(Number(item?.container_downtime_ms) > 0 ? formatDuration(Number(item.container_downtime_ms) / 1000) : '')
  let label = $derived(mode === 'zfs' ? 'ZFS Snapshot' : mode === 'btrfs' ? 'btrfs Snapshot' : mode === 'fallback' ? 'Fallback' : '')
  let detail = $derived(
    mode === 'fallback'
      ? `Snapshot-and-Resume not used: ${item?.snapshot_fallback_reason || 'no reason recorded'}. Backed up while stopped${downtime ? ` (down for ${downtime})` : ''}.`
      : `Snapshot-and-Resume: backed up from a read-only snapshot${downtime ? `; container down for ${downtime}` : ''}.`,
  )
</script>

{#if label}
  <span
    class="text-xs px-1.5 py-0.5 rounded shrink-0 {mode === 'fallback' ? 'bg-text-dim/15 text-text-muted' : 'bg-vault/15 text-vault-text'}"
    title={detail}
    data-snapshot-mode={mode}
  >
    {label}<span class="sr-only">. {detail}</span>
  </span>
{/if}
