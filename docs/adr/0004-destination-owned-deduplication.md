---
status: accepted
---

# Own deduplicated content at the Destination

Deduplicated jobs on the same destination share its backup repository and keys. The jobs can share chunks. Deletion and garbage collection must keep all chunks that a restore point still uses. To recover the repository, use its keys or the supported Backup Passphrase escrow.

The local chunk index (`dedup_packs` and `dedup_chunks`) is a rebuildable cache of `_vault/index/` on storage. Vault stores it in `dedup.db` alongside the active pool snapshot directory in Hybrid mode. When no pool is mounted or the snapshot path resolves under `/boot`, Vault uses `/var/local/vault/dedup.db`. Vault never places `dedup.db` on `/boot`, never writes it to USB shadows, and never uploads it in `_vault/vault.db.*` Database Backups. On startup, Vault migrates legacy `dedup_packs` and `dedup_chunks` rows from `vault.db` to `dedup.db`, drops them, and runs `VACUUM`. When `OpenRepo` or `OpenRepoFromEscrow` opens an initialized destination whose `dedup.db` has zero packs while `_vault/index/` has blobs, it runs `RebuildFromStorage`. Restore, Verification, and Incremental Backup then succeed without manual CLI repair.

Sources: [internal/dedup/repo.go](../../internal/dedup/repo.go), [internal/dedup/escrow.go](../../internal/dedup/escrow.go), [internal/dedup/index.go](../../internal/dedup/index.go), [internal/db/dedup_db.go](../../internal/db/dedup_db.go).
