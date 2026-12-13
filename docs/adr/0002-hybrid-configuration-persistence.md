---
status: accepted
---

# Keep working state separate from durable configuration snapshots

Unraid boots from USB flash (or an internal boot pool on Unraid 7.3+). Vault writes runtime changes to a working database in RAM (`/var/local/vault/vault.db`). It saves a primary **Configuration Snapshot** on the mounted pool (`<pool>/.vault/vault.db` or configured override). Vault also writes an optional USB shadow copy (`/boot/config/plugins/vault/vault.db.backup`). At startup, Vault selects the newest valid source. If no pool is mounted, Vault falls back to the database on the boot device.

## Optional USB flash shadow (`usb_backup_enabled` / `USB_BACKUP_ENABLED`)

- **Default and precedence:** Vault persists `usb_backup_enabled` in SQLite (`settings`) and `vault.cfg` (`USB_BACKUP_ENABLED=true|false`), defaulting to `true`. At startup, `vault.cfg` overrides the restored SQLite setting so an older snapshot cannot undo an opt-out.
- **Disabling in Hybrid mode:** Turning off **USB Database Shadow** under **Settings → Database Location** (`PUT /api/v1/settings/database` with `{"usb_backup_enabled": false}`) stops future USB shadow writes. It also clears the active shadow target in `SnapshotManager` and removes owned `vault.db.backup` and `.tmp` artifacts from `/boot`. Disabling it does not affect the pool **Configuration Snapshot**, remote **Database Backups**, or USB-direct mode.
- **Re-enabling:** Turning it back on persists `true` and immediately writes a fresh USB shadow, bypassing the hourly throttle.
- **Recovery consequence:** With the USB shadow disabled, startup fallback cannot recover from `/boot/config/plugins/vault/vault.db.backup` if the pool snapshot is lost. Keep remote **Database Backups** enabled.

## USB shadow preflight guard

Before writing `/boot/config/plugins/vault/vault.db.backup`, `SnapshotManager` measures the standalone database artifact and probes the target directory with `statfs`. When falling back from the live database, it stages a standalone SQLite Online Backup first so WAL contents are included.

1. **FAT32 single-file ceiling:** If the target filesystem is `vfat`/`msdos` (`MSDOS_SUPER_MAGIC`) and the artifact size is `>= 4 GiB - 1` (`4,294,967,295` bytes), `SnapshotManager` skips the write.
2. **Free-space headroom:** If caller-available free space is below `artifactSize + 64 MiB`, or if inspection fails, `SnapshotManager` skips the write.

On a preflight skip, Vault logs a warning and keeps any existing valid `vault.db.backup` untouched. It leaves temp files and the throttle timestamp unchanged, while regular pool **Configuration Snapshot** flushes still succeed.

## Retired `.migrated` artifact cleanup

After a non-fresh, integrity-passing Hybrid restoration persists the pool **Configuration Snapshot** (and enabled USB shadow), Vault retires `/boot/config/plugins/vault/vault.db`. It then removes retired `vault.db.migrated` artifacts (`.auth`, `-wal`, `-shm`, `-journal`, `.tmp`, `.auth.tmp`) from `/boot`. On fresh, corrupt, or incomplete startups where persistence fails, Vault preserves existing `/boot` recovery copies.

Sources: [internal/db/snapshot.go](../../internal/db/snapshot.go), [internal/fsstat/fsstat.go](../../internal/fsstat/fsstat.go), [internal/cli/daemon.go](../../internal/cli/daemon.go), [internal/api/handlers/settings.go](../../internal/api/handlers/settings.go).
