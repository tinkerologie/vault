---
status: accepted
---

# Opt-in Digest-Only Container Backups for classic Destinations

Issue [#665](https://github.com/tinkerologie/vault/issues/665) requests an option to omit container `image.tar` archives on classic **Destinations** (such as space-constrained off-site WebDAV targets) and record only the running container's immutable image digest, matching how **Deduplicated Destinations** already handle container images. We considered keeping a single continuous **Backup Chain** across archive and digest-only captures versus enforcing a **Full Backup** boundary on every image-format transition, and considered automatic tag fallback versus explicit operator approval when a digest cannot be pinned.

## Decision

- **Job-level opt-in, legacy archive default:** Add a Job-level boolean (`container_image_digest_only`, default `false`) that applies to all classic **Destinations** on that **Job** (and is a no-op on **Deduplicated Destinations**, which already store digests only, see the amendment). Zero values across existing database rows, older REST/MCP clients, and replicas preserve legacy `image.tar` behavior.
- **Proof-before-omit with safe archive fallback:** During a **Backup Run**, omit `image.tar` only when inspecting the running container image proves a valid immutable `sha256:` digest for the configured repository (`backupImageRef`). Write a versioned per-step `image_ref.json` sidecar on every digest-only capture (including runs where only the image changed) and encrypt it alongside other backup files when encryption is enabled. If no usable same-repository digest exists (for example, a locally built image), save `image.tar`, record a warning, and finish the Backup Run as completed (not a **Partial Backup**, since all workload data and the image are protected).
- **Full Backup Chain boundary on format transitions:** Record each container's effective image format (`archive` or `digest`) in **Restore Point** metadata and storage manifests. Before resolving an **Incremental Backup** or **Differential Backup**, pre-check each container's effective format for the run; if any container switches between `archive` and `digest` relative to the parent chain (via Job setting change, digest-unavailable fallback, or later return to digest-only), promote the Backup Run to a **Full Backup** (`ParentRestorePointID = 0`). A **Digest-Only Container Backup** chain therefore never has an archive ancestor. Multi-container Jobs with one always-digest and one always-local container remain incremental after the initial Full Backup because neither container's format transitions.
- **Conditional manifest v3 and cross-version downgrade refusal:** Write storage `manifest.json` `version: 3` only when a Backup Run contains at least one Digest-Only Container Backup, keeping archive-only runs at `version: 2` for downgrade compatibility. Older Vault binaries that do not understand `version: 3` or `image_ref.json` skip newer manifests on scan/import and hit their existing missing-`image.tar` refusal before mutating Docker or workload volumes if a digest-only point reaches restore via catalogue or replication. Compatibility-aware readers skip unsupported image formats with an upgrade warning during scan, import, and replication sync, and fail fast with an upgrade error on restore from the catalogue.
- **Unified restore trust model and offline verification:** Classic digest-only **Restore** reuses the deduplicated digest-pinning path (use local cached digest if present, otherwise pull `repo@sha256:...` before mutating the existing container or volumes, fail with `ErrRestoreNeedsApproval` when unavailable so current-tag substitution requires explicit `allow_unpinned_image` approval per [ADR 0009](0009-operator-approved-mcp-restores.md), and refresh Unraid `update-status.json`). **Verification**, recovery evidence, and **Restore Drills** stay strictly offline and non-destructive, validating `image_ref.json` presence, checksum, and digest syntax without contacting registries or touching Docker.

## Consequences

- Restoring a **Digest-Only Container Backup** requires registry access whenever the pinned digest is not cached locally, or explicit operator approval (`allow_unpinned_image`) to substitute the image's current tag.
- Toggling `container_image_digest_only` or experiencing a local-image fallback triggers a one-time **Full Backup** for that Job on the transition run so pre-feature Vault binaries can never pair a newer digest-only configuration with an older ancestor's `image.tar`.
- Compatible with [ADR 0014](0014-multi-destination-job-fan-out.md) single-capture fan-out: one Job-level setting governs all classic Destinations attached to the Job without requiring duplicate container captures.

## Amendment: images without a digest on Deduplicated Destinations

Issue [#1133](https://github.com/tinkerologie/vault/issues/1133). A **Deduplicated Destination** stored no image at all, so an image that was built on the server could not be restored after it was removed. The fallback above now applies there too: when `backupImageRef` finds no digest, the manifest of the container gets the synthetic file `__image`, the output of `docker save` in chunks.

- An image with the ID of the parent's image is not saved again. The entry of the parent is used.
- A capture that is shared with a classic **Destination** saves an unchanged image once more when the parent backup on the **Deduplicated Destination** does not have it.
- When a new build has the tag, the shared archive has both the new build and the image that the container runs.
- A digest that Docker lists for an image that was only built on the server does not count: no registry has it.
- When Docker cannot save the image, the **Backup Run** continues without it and the run log has a warning.
- **Restore** loads `__image` before it changes the container or its volumes, and needs no approval. If the restore fails, the image tag goes back to its previous image.
- A Restore Point without `__image` restores as before. An older Vault does not know `__image`: it pulls the image as before.

Sources: [GLOSSARY.md](../../GLOSSARY.md), [ADR 0004](0004-destination-owned-deduplication.md), [ADR 0009](0009-operator-approved-mcp-restores.md), [ADR 0014](0014-multi-destination-job-fan-out.md), [issue #665](https://github.com/tinkerologie/vault/issues/665).
