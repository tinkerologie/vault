<script>
  /**
   * ContainerImageDigestOption – Job-level Digest-Only Container Backups toggle (#665 / #878).
   *
   * Props:
   * - enabled (bindable): Job toggle (`container_image_digest_only`), off by default
   * - hasClassicDestination: true when at least one selected Destination is Classic
   * - allDedupDestinations: true when at least one Destination is selected and all are Deduplicated
   * - hasPBSDestination: true when a selected Destination is a Proxmox Backup Server
   */
  import Switch from './Switch.svelte'

  let {
    enabled = $bindable(false),
    hasClassicDestination = false,
    allDedupDestinations = false,
    hasPBSDestination = false,
  } = $props()

  const uid = $props.id()
</script>

{#if hasClassicDestination}
  <div class="flex items-start gap-3" data-testid="container-image-digest-option">
    <Switch
      native
      bind:checked={enabled}
      label="Digest-only container images"
      aria-describedby="{uid}-help"
      class="mt-0.5"
    />
    <div>
      <p class="text-sm text-text">Digest-only container images</p>
      <p id="{uid}-help" class="text-xs text-text-dim mt-0.5">
        Omit container <code class="font-mono text-2xs">image.tar</code> archives on Classic Destinations to save
        storage space and bandwidth, recording each running container's immutable repository digest instead. Restore
        requires registry access unless the digest is cached locally (or explicit approval to fall back to the
        image's current tag). Locally built or digest-less images automatically fall back to saving
        <code class="font-mono text-2xs">image.tar</code> with a warning.
      </p>
    </div>
  </div>
{:else if allDedupDestinations}
  <div class="flex items-start gap-3" data-testid="container-image-digest-dedup-note">
    <p class="text-xs text-text-dim" role="note">
      Deduplicated Destinations always store container image digests without saving
      <code class="font-mono text-2xs">image.tar</code> archives.
    </p>
  </div>
{/if}
{#if hasPBSDestination}
  <div class="flex items-start gap-3" data-testid="container-image-digest-pbs-note">
    <p class="text-xs text-text-dim" role="note">
      Proxmox Backup Server gets the digest of each container image, not the image. A restore downloads the image from
      its registry. An image that was built locally has no digest, so Vault stores the image too.
    </p>
  </div>
{/if}
