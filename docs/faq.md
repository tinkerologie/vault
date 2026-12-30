# FAQ

## Is Vault free?

Yes. Vault is free and open source. The license is AGPL-3.0. All functions are available at no cost.

## Where should my backups go?

Keep at least one copy on a different server or in S3-compatible storage.
The 3-2-1 rule uses three copies on two types of media, with one copy at a different site.
The Dashboard shows whether the storage destinations are likely to meet this rule.
See [Storage Destinations](guides/storage-destinations.md).

## Do I need the Backup Passphrase to restore?

For a classic backup with age encryption, use the Backup Passphrase that was set when the backup ran. To use age encryption, set a Backup Passphrase and select age encryption on the job.
A deduplicated backup opens with the original `vault.key`, or with the Backup Passphrase if a backup saved a recovery copy of the key on the destination.
Keep the Backup Passphrase outside the server. You cannot decrypt a classic backup with age encryption without it.

## What happens if my server fails?

Install Unraid on a replacement server. Install the Vault plugin. Use **Recover Vault** to connect to the backup storage and recover the Vault settings.
See [Disaster Recovery](guides/disaster-recovery.md) for the procedure to recover your settings and data.

## Does Vault back up Docker volumes?

Yes. A container backup includes the container image, its XML template when available, and its mapped volumes. This includes named volumes and appdata paths.
You can exclude subpaths for each container. See [Backup Jobs](guides/backup-jobs.md).

## Can I skip saving Docker image archives (`image.tar`) to save space?

Yes. On Classic Destinations, enable **Digest-only container images** (`container_image_digest_only`) in the Job Editor under Container options (Deduplicated Destinations and Proxmox Backup Server already store image digests, and the image itself only when it has none). Vault verifies an immutable `sha256:` repository digest for each running container and writes a small `image_ref.json` descriptor instead of `image.tar`.

Keep these trade-offs in mind:

- **Registry access on restore:** Restoring requires registry access whenever the recorded digest is not already in the local Docker cache, unless you explicitly approve **Use the image's current tag** (`allow_unpinned_image`) in the manual Restore wizard.
- **Automatic local-image fallback:** Locally built or digest-less images automatically fall back to saving `image.tar` with a warning, and the Backup Run still finishes as `completed`.
- **Full Backup Chain boundaries:** Switching a container between `archive` and `digest` automatically promotes that run to a Full Backup so digest-only chains never depend on archive ancestors.
- **Minimum Vault version:** Digest-only Backup Runs write storage manifest `version: 3` (archive-only runs stay on `version: 2`), so recovery requires a Vault version that supports Digest-Only Container Backups.

See [Backup Jobs](guides/backup-jobs.md#digest-only-container-images).

## What about a container that has no volumes?

Vault backs up the container image and configuration even when the container has no mounts.
Vault also includes the Unraid XML template when it is available.

## Can I run a job manually?

Yes. Click **Run Now** on the job to start it manually.
If you want a job to run only on command, leave its schedule empty.
See [Backup Jobs](guides/backup-jobs.md).

<!-- prettier-ignore -->
!!! note
    You can ask other questions about Vault on the Unraid forum.
