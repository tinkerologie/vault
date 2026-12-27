# Vault implementation context

Use the [glossary](GLOSSARY.md) for technical terms. See the [architecture decisions](docs/adr/README.md) for the reasons for the design.

- [CLI wiring](internal/cli/daemon.go) starts the daemon and connects its components.
- [Job Intake](internal/jobs/intake.go) applies the same policy to REST and MCP Job changes. Create and update commit the Job and its items together. Scheduler reload, configuration flush scheduling, and broadcast follow commit. Replication, imports, Runner item edits, and item remediation use separate paths. See [ADR 0007](docs/adr/0007-atomic-job-aggregate-mutation.md) for effect and error handling.
- [Destination Intake](internal/destinations/intake.go) applies the same policy when REST or MCP creates, updates or deletes a Destination, and when recovery remaps its path. Configuration flush scheduling and broadcast follow the save, after a scheduler reload when a delete disabled Jobs. Delete holds the exclusive claim ([ADR 0006](docs/adr/0006-runtime-and-maintenance-exclusion.md)) until the backup files and the record are gone. Migration, recovery sessions and database restores use separate paths. See [ADR 0021](docs/adr/0021-shared-destination-intake.md).
- [Scheduler](internal/scheduler/) sets job start times. The [Runner](internal/runner/) starts jobs, reports progress, and prevents conflicting restore and maintenance operations.
- [Retention evaluation](internal/retention/retention.go) decides which Restore Points a Retention Policy keeps on each Destination. An ancestor that another Restore Point needs is kept wherever it is stored. It deletes nothing: the Runner locks and deletes, and the Job editor's preview and the Restore Point list use the same evaluation. See [ADR 0014](docs/adr/0014-multi-destination-job-fan-out.md).
- [Restore Point record](internal/db/restore_point_record.go) and the `restore_point_*.go` files beside it are the only code that writes or decodes Restore Point metadata. They also build `manifest.json` and turn one into a Restore Point on import. See [ADR 0018](docs/adr/0018-classic-digest-only-container-images.md) for its versions.
- [Backup contents](internal/contents/list.go) works out which files a Backup Item holds at a Restore Point: it reads classic file lists and deduplicated manifests, merges the Backup Chain, leaves out deleted files and finds the volumes that a run skipped as unchanged. The result says what could not be read. The restore file picker, Restore Drills and `vault recover` list through it, and incremental backups read stored lists with it. It needs a storage adapter and a passphrase, not the database, and leaves strictness to the caller. See [ADR 0016](docs/adr/0016-restore-drills.md).
- [Engine handlers](internal/engine/types.go) do backup and restore operations for each item type. The [storage adapters](internal/storage/adapter.go) connect to storage destinations.
- [Database](internal/db/) stores records and configuration snapshots. The [deduplication code](internal/dedup/) manages shared backup data and its keys.
- [HTTP routes](internal/api/routes.go), [middleware](internal/api/middleware.go), [MCP](internal/mcp/) and [WebSocket hub](internal/ws/) expose the daemon.
- [Web application](web/src/) contains the embedded UI. The [plugin](plugin/) and [Ansible](ansible/) contain the Unraid packaging and deployment code.

Retention evaluation, the Restore Point record and backup contents name modules, so they are here and not in the glossary: an operator meets only the Retention Policy, the Restore Point and its files.

See the [architecture overview](docs/architecture.md) for runtime flow, persistence and recovery. Before you change a caller, examine the applicable source code.
