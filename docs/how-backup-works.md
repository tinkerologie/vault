# How Backup Works

This page explains the concepts behind a Vault backup. For the exact field names and options you set on a job, see the [Job Configuration reference](reference/job-config.md).

## Backup sources

A Vault job backs up one or more sources on your Unraid host:

- **Docker containers** — the container image (or, when opted in on classic Destinations, its immutable repository digest via **Digest-Only Container Backups**), its XML template, and every mapped appdata volume. You can exclude specific paths per container.
- **libvirt VMs** — captured in live-snapshot or cold mode, with NVRAM preserved.
- **ZFS datasets** — using native `zfs send`/`receive` with snapshot management.
- **Folders and plugins** — any path on the host, plus all installed Unraid plugins.

Vault marks a source when it cannot find the source on the host.

## Backup strategies

Vault supports three backup types.

- **Full.** Vault makes a complete copy of each source.
- **Incremental.** Vault copies changes since the previous backup in the chain. To restore an incremental backup, Vault applies each change in order after the full backup.
- **Differential.** Vault copies changes since the last full backup. To restore a differential backup, Vault uses the full backup and the selected differential backup.

A full backup starts a backup chain. Later runs add incremental or differential backups to the chain.

<!-- prettier-ignore -->
!!! note "The first run is always a full backup"
    The first run of a new job makes a **Full** backup. Later runs use the selected backup type.

## Retention

Retention decides how many backups to keep and which to prune. Vault offers two models:

- **Simple count** — keep the most recent N backups and prune the rest.
- **Long-Term Retention (LTR)** keeps backups for different intervals. Use `keep_latest` for the newest runs. Use the daily, weekly, monthly, and yearly settings to keep backups for those intervals.

Vault prunes a Destination only after a Backup Run that made a new Restore Point there. A failed, skipped or cancelled run that made none prunes nothing, so failing backups never delete the Restore Points that are still good.

For the exact retention fields on a job, see the [Job Configuration reference](reference/job-config.md).

## Encryption

If you enable age encryption for a classic backup job, Vault encrypts the backup data and its run manifest (`manifest.json`). To read the encrypted data or manifest, use the Backup Passphrase.

For deduplicated storage destinations, manifests are automatically encrypted using AES-256-GCM keyed off the destination's master key, keeping metadata protected without extra user intervention.

## Deduplication

Vault uses content-defined deduplication (Keyed-FastCDC with a per-destination dedup repository) so that repeated data across runs and sources is stored only once. This reduces the storage footprint of backup chains. Maintenance helpers `vault dedup gc` and `vault dedup repair` are available for garbage collection and repository repair.

## Digest-Only Container Backups

On classic (non-deduplicated) Destinations, container backups save `image.tar` by default so restores remain completely offline. When storage or upload bandwidth is constrained, you can opt a Job into **Digest-Only Container Backups** (`container_image_digest_only`, off by default; a no-op on Deduplicated Destinations, which already store image digests, and the image only when it has no digest, and on Proxmox Backup Server, which always works this way):

- **Proof before omit & automatic fallback.** Before omitting `image.tar`, Vault inspects the running container's image ID and verifies a canonical `sha256:` repository digest for its configured image. When verified, Vault writes a small per-step `image_ref.json` descriptor (encrypted as `image_ref.json.age` when age encryption is enabled) instead of `image.tar`. If the image was built locally or has no matching repository digest, Vault automatically falls back to saving `image.tar`, records a warning, and finishes the Backup Run as `completed` (not a **Partial Backup**).
- **Full Backup Chain boundaries.** Vault tracks each container's effective format (`digest` or `archive`) per Restore Point. Whenever any container transitions between `archive` and `digest` (by toggling the Job setting, triggering a local-image fallback, or later returning to a registry digest), Vault promotes that run to a **Full Backup** with no parent in the prior format so a digest-only chain never depends on an archive ancestor. Multi-container Jobs with one always-digest container and one always-local container remain incremental after the initial Full Backup. If only a container's image digest changes between runs while volumes stay unchanged, Vault records the new digest rather than marking the container unchanged.
- **Offline/registry trade-off & approval.** Restoring a Digest-Only Container Backup pins the recorded backup-time digest from the local Docker image cache or pulls `repo@sha256:...` from the registry before modifying the existing container or volumes. If the digest is unavailable locally and cannot be pulled, restore stops before making any changes and requires explicit operator approval (`allow_unpinned_image` / **Use the image's current tag**) to run the tag's current image instead.
- **Minimum reader version & conditional manifest v3.** Archive-only Backup Runs continue writing storage `manifest.json` `version: 2` for full downgrade compatibility. Backup Runs containing at least one Digest-Only Container Backup write `version: 3`, requiring a Vault release that supports Digest-Only Container Backups. Older Vault binaries skip `version: 3` manifests on scan/import and refuse digest-only points before touching Docker or workload files if encountered via catalogue or replication.
- **Offline Verification & Restore Drills.** Post-backup Verification, scheduled Verification, Recovery Evidence, and Isolated Restore Drills remain strictly offline — validating `image_ref.json` presence, checksum, JSON structure, and digest syntax without contacting registries or pulling images.

## Staging work area

When creating classic compressed archives (such as folder items), Vault temporarily assembles the archive in a local staging directory before finalizing it.

Staging path selection follows a prioritized cascade:

1. **Custom staging override** — if configured under **Settings > Temporary Work Area**.
2. **Storage destination.** For a local destination with **Stage temporary backups beside this destination** on, Vault uses the hidden `.vault-stage` directory on that disk.
3. **Cache pools** — Unraid SSD/NVMe cache pools (`/mnt/cache`, `/mnt/fast_nvme`, etc.), ranked by available free space.
4. **Local storage destination** — local backup storage disks.
5. **System temporary directory** — `/tmp` or OS default temp dir.

A Backup Run stages one **Stop Unit** at a time and frees its space once that unit reaches every Destination, so the staging area needs room for the largest Stop Unit, not the whole run. If a Stop Unit will not fit, Vault backs it up item by item while it stays stopped and warns about the shortfall. A Job whose only Destination is Deduplicated streams most items straight into it without staging. See [Stop Unit capture and staging space](guides/backup-jobs.md#stop-unit-capture-and-staging-space).

Staged data is cleaned up when the run finishes, or when the daemon starts if a previous run was interrupted.

## Verification

Vault calculates a SHA-256 digest when it uploads data. If verification is on, Vault reads the stored data and calculates the digest again. You can also start verification for a restore point. A difference between the digests shows a problem with the stored backup data.

## Progress

The Dashboard shows the phase and progress of the current item. Phases include scanning, preparing, processing, transferring, verifying, and finalizing.

Vault shows a percentage if it knows the total. For example, it can show `Uploading 84.2 GB / 225 GB — 37%`. When enough data is available, Vault shows the rate and estimates the remaining time.

Vault scans folders before it archives or divides their data into chunks. For container volumes, Vault shows the number of bytes and files as it reads them. If progress does not change for two minutes, Vault shows the time since the last change.

You can also read this data from `GET /api/v1/runner/status` or the MCP `get_runner_status` tool. See [Progress](api.md#progress).
