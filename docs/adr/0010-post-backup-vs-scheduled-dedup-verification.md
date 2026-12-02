---
status: accepted
---

# Scope post-backup deduplicated verification to session writes

On a Deduplicated Destination, Incremental Backup and Differential Backup runs carry forward unchanged file entries from the parent manifest so every Restore Point has a complete single-point recovery manifest. Previously, immediate post-backup Verification (`verify_backup`) walked the full manifest closure and called `ReadAndVerify` chunk by chunk across the entire historical dataset, turning every daily incremental Backup Run into an `O(total dataset chunks)` serial read-back with individual SQLite point lookups and random range reads while leaving `PhaseVerifying` progress totals at zero.

## Decision

Separate the responsibilities and I/O patterns of immediate post-backup Verification and scheduled or manual Restore Point Verification:

1. **Immediate post-backup Verification (`O(delta)` + manifest readability).** After a Backup Item flushes to a Deduplicated Destination with `verify_backup` enabled, Vault:
   - Walks and decodes the item's new manifest closure (top-level manifest and any nested container-volume sub-manifests) to prove the newly produced Restore Point graph is readable and decodes cleanly from storage.
   - Verifies every chunk in that manifest closure plus every data and manifest chunk durably flushed to storage during the current `dedup.Repo` session, proving all bytes uploaded by the Backup Run landed intact without re-reading unchanged historical data chunks carried forward from earlier Restore Points.
   - Emits live `PhaseVerifying` byte and chunk totals (`BytesDone` / `BytesTotal`, `FilesDone` / `FilesTotal`) and throttled item progress updates throughout the read-back.
2. **Scheduled and manual Restore Point Verification (`O(closure)`).** Historical pack integrity across carried-forward Restore Points remains the responsibility of scheduled and manual Verification:
   - `VerifyModeQuick` batch-locates all chunks in the manifest closure once and `Stat`s each unique referenced pack.
   - `VerifyModeDeep` verifies the full manifest closure (every manifest chunk and leaf data chunk) in collect-all-failures mode so every missing or corrupt chunk is reported.
3. **Pack-sequential streaming for both paths.** Both post-backup `verifyChunkedItem` and `VerifyModeDeep` share `dedup.Repo.VerifyChunks`, which batch-locates target chunk IDs in SQLite, groups them by pack path sorted by byte offset, and streams each referenced pack sequentially once via `Adapter.Read` instead of issuing per-chunk `LocateDedupChunk` queries and `Adapter.ReadRange` calls.

## Consequences

- Daily Incremental Backup and Differential Backup runs with `verify_backup` enabled complete post-backup Verification in time proportional to newly written bytes plus manifest graph readability, matching classic archive upload verification semantics.
- Both post-backup verification and `VerifyModeDeep` achieve sequential storage throughput and eliminate SQLite single-connection contention from per-chunk `LocateDedupChunk` lookups.
- Silent bit rot on historical packs written by prior Backup Runs is caught by scheduled or manual Restore Point Verification rather than re-checked on every daily incremental run.

Sources: [dedup repository](../../internal/dedup/repo.go), [pack-sequential verifier](../../internal/dedup/verify.go), [backup runner](../../internal/runner/runner.go), [restore point verifier](../../internal/runner/verify.go).
