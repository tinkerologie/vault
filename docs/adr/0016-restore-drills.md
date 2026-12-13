---
status: accepted
---

# Restore Drills

A backup that has never been restored is unproven. A **Restore Drill** restores the Database Dumps in a Restore Point into throwaway storage Vault owns, checks them, records the result and removes everything again. The product decision is in [issue #781](https://github.com/tinkerologie/vault/issues/781). This record covers how drills are built ([#793](https://github.com/tinkerologie/vault/issues/793)), the safety rules every drill kind must keep, and the extension points that MongoDB/Redis drills (#794) and drill scheduling and notifications (#795) build on.

## Decision

**Safety rules (non-negotiable for every drill kind).**

- A drill restores only into a directory Vault creates for it: `drill-*` under `.vault-stage` in the staging override or a cache pool, created `0700` through the pinned-root code in `internal/tempdir` (`CreateDrillDir`). It never uses system temp or RAM-backed storage (`ErrNoDrillStaging`, `engine.IsRAMBackedFilesystem`), and never a live container, VM, appdata, share, flash or user path.
- It is removed on every path. The drill removes its directory with a deferred cleanup, which also runs after cancellation or a recovered panic. Daemon start-up runs `Service.Startup` before any drill can start: it records drills left `running` as `cancelled` and reaps every `drill-*` directory (`tempdir.ReapDrillDirs`, which never follows a link and removes only Vault-owned entries).
- It never starts a container or VM from drilled data. The Runner restores in `engine.WithIsolatedDrill` mode, which skips the image load, container stop, recreate and start. A drill kind that needs a container to test a dump (#794) must start a new, network-less, resource-limited container of its own and remove it, never one recreated from the backup.
- It never touches the network. SQLite is checked in-process on the host.
- It is read-only towards the Destination. `Runner.ExtractForDrill` marks the context with a read-only flag, and `openDedupRepoContext` then refuses to create a missing deduplicated repository. It holds the Destination's shared maintenance lock (`maintlock.HoldDestination`) for the extraction only, so garbage collection, orphan deletion and Job-deletion cleanup cannot remove what it reads. A drill kind must release nothing it did not take, and must start any container only after extraction has returned and the lock is released.
- It is bounded. One drill runs per host (a 1-slot semaphore: a manual start while one runs is refused with `409`; `Service.Run`, for the scheduler, waits). A drill stops after 2 hours. An item larger than 100 GiB is skipped. Before extraction the staging must have the item's recorded size plus 2 GiB free, and a 2-second poll cancels the extraction if free space falls below 2 GiB. Each SQLite check is bounded by #791's 5-minute limit. These are `drill.Limits` defaults, not settings.
- It takes part in daemon shutdown. `Runner.AdmitDrill` reserves Runner admission like verification does (ADR 0008), without the run slot, so a drill never blocks a Backup Run; draining cancels it and shutdown waits for its cleanup.

**What gets drilled.** Candidates come from the Backup Run's item results (`job_runs.log`): container and folder items whose `database_dump` names a kind. Membership is checked against the Restore Point's recorded items when it is known. A Restore Point without Database Dumps is refused (`422`), and so is imported AppData Backup history. The whole Backup Item is restored through the ordinary restore path (`restoreItemChain`), so chains, encrypted and deduplicated points are drilled exactly as a real restore would read them. All items of a Restore Point are drilled sequentially in one run.

**SQLite.** The SQLite kind finds databases in the restored files by name and header (as #791 does), at most 128 per item, and checks each read-only with #791's `engine.CheckSQLiteIntegrity`: `integrity_check`, `quick_check` above 1 GiB. A database passes only on `ok`. A raw `-wal` beside a database is replayed by the read-only open; a sidecar that is not a regular file is removed from staging first. If the backup recorded SQLite databases but none are found, the item fails.

**Records.** `restore_drill_runs` and `restore_drill_items` mirror `verify_runs`. A run keeps its Restore Point's creation time, and its `restore_point_id` becomes null when the point is deleted, so "Proven restorable as of" survives retention. Text is capped at 4 KiB, cut on a rune boundary, and the staging path is replaced with `<staging>`. History older than 90 days is pruned after each drill and at start-up, except the newest passed and the newest failed row per Job, Backup Item and drill kind.

**Status rollup.** Item statuses are `passed`, `failed`, `skipped`, `skipped_image_missing` (counted as skipped) and `cancelled`. A run is `cancelled` if it was stopped or any item was cancelled; `skipped` if nothing was tested; `passed` if every item passed; `failed` if none passed and one failed; otherwise `partial`.

**Extension points.**

- *Drill kinds.* `drill.Kind` has `Engine()` (the `db_engine` recorded), `Wants(Candidate)` (whether an item should be extracted for this kind, by `DumpKind`) and `Drill(ctx, Workspace) (Result, ok)`. An item is extracted once if any kind wants it, then every kind runs against the extracted files; `ok=false` records nothing. A wanted dump kind with no kind registered is recorded as skipped ("not available in this version"). `drill.DefaultKinds()` is the list the server wires into `drill.NewService`; #794 adds its MongoDB and Redis kinds there and uses `skipped_image_missing`, `image_ref`, `used_tag_fallback` and `oom_killed`, which the schema already has.
- *Scheduling and notifications.* `Service.Run` runs a drill and waits for the slot; `Request.Trigger` is `manual` or `scheduled`. `Service.AddObserver` receives every finished run with its items, for #795's notification events. Every drill also broadcasts `restore_drill_started` and `restore_drill_completed` and writes an Activity Log entry in the `restore` category.

## Consequences

- Restore Drills need a staging directory under `/mnt` or a cache pool. On a server with neither, drills skip and say why, rather than filling RAM or the flash drive.
- A drill extracts the whole Backup Item, so a large container drills slowly. Extracting only database files from a listing is a later optimisation.
- `quick_check` on databases over 1 GiB does not verify index contents or UNIQUE constraints; the probe detail names the check used.
- Read-only replicas and Assistant Keys cannot start drills; replicas can read drill history.
