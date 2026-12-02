---
status: accepted
---

# Own deduplicated content at the Destination

Deduplicated jobs on the same destination share its backup repository and keys. The jobs can share chunks. Deletion and garbage collection must keep all chunks that a restore point still uses. To recover the repository, use its keys or the supported backup-password escrow.

The local deduplication chunk index (`dedup_packs` and `dedup_chunks`) is a rebuildable cache of `_vault/index/` on storage, stored in a dedicated `dedup.db` file alongside the active pool snapshot directory in Hybrid mode (or in `/var/local/vault/dedup.db` when no pool is mounted or the snapshot path resolves under `/boot`). `dedup.db` is never placed on `/boot`, never included in `SnapshotManager` USB shadows, and never uploaded in remote `_vault/vault.db.*` Database Backups. On startup, any legacy `dedup_packs`/`dedup_chunks` rows in `vault.db` are migrated once into `dedup.db`, cleared from `vault.db`, and reclaimed via `VACUUM`. When `OpenRepo` or `OpenRepoFromEscrow` opens an already-initialized repository whose `dedup.db` has zero packs for that destination while `_vault/index/` contains index blobs, it automatically runs `RebuildFromStorage` so Restore, Verification, and Incremental Backup succeed without manual CLI repair.

Sources: [internal/dedup/repo.go](../../internal/dedup/repo.go), [internal/dedup/escrow.go](../../internal/dedup/escrow.go), [internal/dedup/index.go](../../internal/dedup/index.go), [internal/db/dedup_db.go](../../internal/db/dedup_db.go).
