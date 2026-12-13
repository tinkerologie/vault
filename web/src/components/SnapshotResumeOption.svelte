<script>
  /**
   * SnapshotResumeOption – Job-level Snapshot-and-Resume toggle (#799).
   *
   * Props:
   * - enabled (bindable): the Job toggle, off by default
   * - snapshotFilesystem: 'zfs' | 'btrfs' | '' – what the appdata share sits on,
   *   from GET /settings/appdata; drives the subtle hint
   * - containerMode: 'one_by_one' | 'stop_all'
   */
  import Switch from './Switch.svelte'

  let { enabled = $bindable(false), snapshotFilesystem = '', containerMode = 'one_by_one' } = $props()

  const uid = $props.id()

  let fsName = $derived(snapshotFilesystem === 'zfs' ? 'ZFS' : snapshotFilesystem === 'btrfs' ? 'btrfs' : '')
</script>

<div class="flex items-start gap-3">
  <Switch native bind:checked={enabled} label="Snapshot-and-Resume" aria-describedby="{uid}-help" class="mt-0.5" />
  <div>
    <p class="text-sm text-text">Snapshot-and-Resume</p>
    <p id="{uid}-help" class="text-xs text-text-dim mt-0.5">
      Stop each container only long enough to take a read-only ZFS or btrfs snapshot of its appdata, start it again at
      once, then back up from the snapshot. A container whose data is not all on one ZFS or btrfs pool is stopped and
      backed up the usual way, and the run log says why.
    </p>
    {#if fsName && !enabled}
      <p class="text-xs text-vault-text mt-1" data-testid="snapshot-resume-hint">
        Your appdata is on a {fsName} pool, so this can cut container downtime from minutes to seconds.
      </p>
    {/if}
    {#if enabled && containerMode === 'stop_all'}
      <p class="text-xs text-text-muted mt-1" role="note">
        With Stop all containers, Vault stops the batch, takes one snapshot per dataset or subvolume for every container
        that qualifies, and starts those again at once in start order, up to the first container that cannot be
        snapshotted; the rest stay stopped until they are backed up. A Container Group starts early only as a whole.
      </p>
    {/if}
  </div>
</div>
