---
status: accepted
---

# Native AppData Backup Job conversion and DB-only Imported History retirement

Supersedes [ADR 0012](0012-simplified-appdata-migration-and-imported-history.md).

Vault keeps the single-Destination-per-Job invariant so imported AppData Backup `ab_*` archives remain strictly read-only and are never copied or exposed to Retention Policy, Garbage Collection, Replication, or ordinary deletion. However, converted Vault Jobs no longer use a separate `migration_production` job kind:

- **Standard Vault Jobs (`job_kind = "standard"`):** Converting an AppData Backup schedule (from `config.json` or inferred from `ab_*` container archives on folder-only scans) creates an ordinary `standard` Vault Job starting disabled and unlocked, with full Job CRUD (edit, schedule, enable, run, duplicate, delete). Existing `migration_production` rows are normalized to `standard` by an idempotent database migration while preserving Job Items, Destinations, schedules, and session linkage.
- **Explicit writable Destination and editable checklist:** Migration Step 3 (**Migrate & Convert**) defaults to converting into a new Vault Job with an unselected mandatory writable Destination selector (supporting inline creation of any supported Destination type via `StorageForm` with a legacy-path overlap guard) and an editable checklist covering containers (with native Vault **Container Groups** stored in `JobItem.Settings["group"]` and **Stale Item** badges), **Flash Drive Backup**, and validated non-overlapping extra folders. Migrated Container Groups are persisted using the canonical `item.settings["group"]` contract (ready for runner/editor execution in #800) and are preserved across Jobs-page edits. Migrating with zero selected backup sets skips creating an empty Imported History Job or read-only Destination.
- **Imported History Jobs hidden from Jobs page and safely retirable:** `legacy_history` **Imported History Jobs** are hidden from the **Jobs** page and live exclusively on the **Restore** page (alongside a **Convert to Vault Job** action whenever no Vault Job is linked yet, also surfaced in the Migration page's previous sessions list). Daily storage health checks skip read-only legacy Destinations so deleting or unmounting old `ab_*` folders never trips health alerts or circuit breakers. Operators can retire Vault's imported history records atomically via **Remove Imported History** (`DELETE /api/v1/migrations/appdata/imported-history/{jobId}`), which removes only Vault's database records (`legacy_history` Job, imported Restore Points, schedule/set links, and unreferenced read-only legacy Destination) without touching files on disk or any converted `standard` Vault Job.

Sources: [internal/db/migrations.go](../../internal/db/migrations.go), [internal/migration/mapping.go](../../internal/migration/mapping.go), [internal/runner/health.go](../../internal/runner/health.go), [issue #813](https://github.com/tinkerologie/vault/issues/813).
