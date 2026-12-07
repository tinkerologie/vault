---
status: superseded by ADR-0012
---

# Separate legacy migration history from production Jobs

Vault resolves each Restore Point through the single Storage Destination of its Job. AppData Backup migration needs read-only access to the original source and a separate Vault-owned Destination for new backups. Copying legacy archives could duplicate terabytes. Adding per-point destinations would complicate restore, replication, and cleanup behavior.

For each original AppData Backup schedule, Vault creates two linked Jobs. A Legacy History Job groups imported legacy Restore Points and never schedules new work. A Production Job defines future Vault backups and remains disabled until settings review and recovery validation finish. A Migration Session records their relationship, review decisions, warnings, and validation progress.

Legacy Restore Points remain tied to their read-only source. They are excluded from Retention Policy, Garbage Collection, Replication Source sync, ordinary deletion, and current protection status. Production Restore Points use native Vault formats and ordinary Job behavior. Existing Jobs and Destinations are not changed automatically.

This decision preserves the original recovery data and the single-destination Job invariant. It requires explicit links between the two Jobs and dedicated legacy artifact restoration. Legacy Restore Points must not pass through native container restoration or count as proof of current protection.

Sources: [internal/db/models.go](../../internal/db/models.go), [internal/runner/runner.go](../../internal/runner/runner.go), [issue #755](https://github.com/tinkerologie/vault/issues/755).
