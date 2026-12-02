---
status: accepted
---

# Keep working state separate from durable configuration snapshots

Unraid boots from USB flash (or an internal boot pool on Unraid 7.3+). Vault normally writes database changes to a working database in RAM (`/var/local/vault/vault.db`) and persists a primary **Configuration Snapshot** on the mounted cache pool (`<pool>/.vault/vault.db` or a configured override) plus an optional USB flash shadow copy (`/boot/config/plugins/vault/vault.db.backup`). At startup, Vault selects the newest valid source. If no pool is mounted, Vault falls back to the database directly on the boot device.

## Optional USB flash shadow (`usb_backup_enabled` / `USB_BACKUP_ENABLED`)

- **Default and precedence:** `usb_backup_enabled` defaults to `true` and is persisted in both SQLite (`settings`) and `vault.cfg` (`USB_BACKUP_ENABLED=true|false`). At startup, `vault.cfg` is authoritative and reconciles the SQLite setting after restoring the working database so restoring an older snapshot cannot undo an operator's opt-out.
- **Disabling in Hybrid mode:** Turning off **USB flash backup** under **Settings → Database Location** (`PUT /api/v1/settings/database` with `{"usb_backup_enabled": false}`) stops subsequent USB shadow writes, clears the active shadow target in `SnapshotManager`, and removes owned `vault.db.backup` and `.tmp` shadow artifacts from `/boot`. It does not affect the mounted pool **Configuration Snapshot**, any remote **Database Backups**, or USB-direct database operation when no pool is mounted.
- **Re-enabling:** Turning it back on persists `true` and immediately attempts a fresh USB shadow write bypassing the hourly throttle.
- **Recovery consequence:** With the USB shadow disabled, boot-time fallback cannot recover from `/boot/config/plugins/vault/vault.db.backup` if the mounted pool is unavailable or its **Configuration Snapshot** is lost; operators should keep remote **Database Backups** enabled.

## USB shadow preflight guard

Before writing `/boot/config/plugins/vault/vault.db.backup`, `SnapshotManager` measures the standalone database artifact (staging a standalone SQLite Online Backup on the working filesystem first when falling back from the live working database so WAL contents are included) and probes the target parent directory with `statfs`:

1. **FAT32 single-file ceiling:** If the target filesystem is `vfat`/`msdos` (`MSDOS_SUPER_MAGIC`) and the artifact size is `>= 4 GiB - 1` (`4,294,967,295` bytes), the USB shadow write is skipped.
2. **Free-space headroom:** If caller-available free space is less than `artifactSize + 64 MiB`, or if size/filesystem inspection fails, the USB shadow write is skipped.

On a preflight skip, Vault logs a warning, preserves any existing valid `vault.db.backup` untouched without modifying temp files or advancing the throttle timestamp, and leaves regular pool **Configuration Snapshot** flushes succeeding.

## Retired `.migrated` artifact cleanup

After a non-fresh, integrity-passing Hybrid restoration completes and the initial signed pool **Configuration Snapshot** (plus the USB shadow copy when `usb_backup_enabled` is `true`) is persisted, Vault retires the absorbed `/boot/config/plugins/vault/vault.db` and removes retired `vault.db.migrated` artifacts (the migrated database, `.auth` envelope, and SQLite `-wal`/`-shm`/`-journal`/`.tmp` sidecars) from `/boot`. On fresh, corrupt, or incomplete startups where the required persistence gate does not pass, existing `/boot` recovery copies are preserved.

Sources: [internal/db/snapshot.go](../../internal/db/snapshot.go), [internal/fsstat/fsstat.go](../../internal/fsstat/fsstat.go), [internal/cli/daemon.go](../../internal/cli/daemon.go), [internal/api/handlers/settings.go](../../internal/api/handlers/settings.go).
