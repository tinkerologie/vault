# Migrating from AppData Backup

Vault includes a guided migration workflow for moving from Unraid's **AppData Backup** plugin (`appdata.backup` and `appdata.backup.beta`) to Vault without modifying or deleting your existing backup archives.

Open the workflow from the Dashboard discovery banner (when AppData Backup is detected) or from **Storage → Migrate from AppData Backup** (`#/migration`).

> **Daemon-only workflow:** Guided migration is available only on a primary Vault daemon. Read-only replicas and Assistant Keys are denied access to migration endpoints.

---

## Architecture: Legacy History Jobs vs Production Jobs

Vault keeps your historical AppData Backup archives completely separate from future Vault backups (see [ADR 0011](../adr/0011-separate-legacy-history-from-production-jobs.md)):

- **Legacy History Job:** A permanently disabled Job backed by a **read-only** Storage Destination pointing at your legacy `ab_*` directory. It groups imported legacy Restore Points so you can inspect and restore historical archives, and is excluded from scheduling, retention pruning, orphan cleanup, deduplication GC, replication sync, ordinary deletion, and current protection status.
- **Production Job:** A Vault-owned Job writing native Vault backups to a separate Vault Storage Destination. Production Jobs start with their schedule **locked and disabled** until settings reviews, a fresh verified Vault backup, and an isolated restore drill pass.

Legacy Restore Points never count as proof of current protection, and Vault never copies legacy archives into native Vault backups.

---

## Step-by-Step Workflow

### 1. Discover & Inventory (Read-Only)

- **Automatic discovery** inspects standard local plugin configuration paths (`/boot/config/plugins/appdata.backup/config.json` and `appdata.backup.beta/config.json`) without modifying any file.
- **Manual discovery** lets you point Vault at a specific `config.json` or `ab_*` backup root directory.
- Vault inventories every `ab_YYYYMMDD_HHMMSS` (and `-failed`) backup set, classifies artifacts (container `.tar.gz`/`.tar.zst`/`.tar`, Unraid XML templates, `extra_files`, `vm_meta.tgz`, flash `.zip`), and surfaces warnings for failed, incomplete, or unavailable sets.
- **Verify archives** streams archive integrity checks (and SHA-256 verification when checksums exist) with live progress and cancellation support.
- **Browse contents** inspects archive entries safely without extracting them to disk.

### 2. Import Legacy History

Importing selected sets creates (or updates) a **Legacy History Job** and read-only Storage Destination per AppData Backup schedule.

- Legacy archives stay in place on disk and remain read-only.
- If the legacy source directory later becomes unavailable, Vault marks the affected Restore Points unavailable without deleting their records or integrity history.

### 3. Reconstruct Production Jobs & Complete Settings Reviews

Vault translates allowlisted schedule settings (containers, compression, schedule frequency, retention, exclusions) into proposed **Production Jobs** on a separate Vault destination.

- **Never persisted or executed:** Raw `config.json` blobs, hook script paths/contents, and credentials are never stored or run. Hook slots are flagged as mandatory manual review items.
- **Stale items:** Containers referenced in old AppData Backup configs that no longer exist in Docker are flagged for explicit review rather than silently failing backups.
- Resolve every pending review item (`accepted`, `replaced`, or `removed`) before validating.

### 4. Validate Recovery & Unlock Production Schedules

Vault intentionally separates three distinct states — **Archive Verification** is never treated as proof of application recovery:

1. **Archive Verification:** Proves a fresh Vault Backup Run completed after the latest Production Job configuration change, covered every selected current container, and passed integrity verification.
2. **Restore Drill (Automated Checks):** Records an isolated restore to an alternate directory (never live `/mnt/user/appdata`), verifying archive readability, path safety, file extraction, and container start (or an explicit skip reason).
3. **Application-Health Confirmation:** Requires explicit user confirmation of the application-health checklist before the Production Job's schedule can be unlocked and enabled.

Once all gates pass, click **Unlock Schedule** to unlock (and optionally enable) the Production Job's schedule.

### 5. Guided Cutover & Explicit Completion

The **5. Cutover & Complete** tab evaluates all five session-wide readiness gates:

1. Settings reviews completed for every schedule.
2. Fresh verified Vault backup evidence covering every selected current container on every Production Job.
3. Isolated restore drill with automated checks and explicit application-health confirmation for every Production Job.
4. Legacy history imported and restore capability ready (or zero legacy sets discovered).
5. All eligible previous-import repair records settled.

When every gate passes, follow the **Manual Cutover Checklist**:

1. **Disable legacy AppData Backup schedules** in Unraid (`Settings → Appdata Backup → Disable schedule`).
2. **Retain or remove the AppData Backup plugin** (`Plugins → Installed Plugins → Remove`, optional).
3. **Retain or archive legacy `ab_*` folders** manually once Vault native retention meets your recovery window.

> **Vault performs NONE of these cutover actions automatically.** Vault never disables AppData Backup schedules, never uninstalls the plugin, never edits `config.json`, and never deletes legacy `ab_*` folders.

Only ticking the explicit confirmation checkbox and clicking **Mark Migration Completed** marks the Migration Session `completed`. Refreshing or cancelling before confirmation preserves the existing session state unchanged.

---

## Restoring Legacy Artifacts

Legacy Restore Points use Vault's dedicated legacy artifact restoration path rather than the native container restore pipeline:

- **Alternate-location restore (default, safe):** Extracts container archives, templates, or extra files to a user-chosen alternate directory with tar-slip, symlink-escape, and collision protection.
- **In-place legacy restore (explicit two-step review):** Available only for eligible container archives and templates. Vault builds a deterministic plan hash showing exact target paths and container lifecycle steps, requires explicit time-bounded single-use approval, stops affected containers, extracts safely, and restarts containers.
- **Export-only artifacts:** `vm_meta.tgz` (VM metadata XML/NVRAM) and USB flash `.zip` backups are strictly **export-only to an alternate directory**. Vault does not create libvirt VM domains, recover VM disks, or overwrite `/boot` in place from legacy archives.

---

## Repairing Previous AppData Backup Imports

If you previously imported `ab_*` archives using Vault's older importer, those legacy records cannot be restored through the native container restore pipeline.

Open **Storage → Repair Previous Imports** to run a read-only scan that classifies existing records as:

- **Eligible:** Safe to upgrade idempotently into a guided Migration Session and read-only Legacy History Job.
- **Already repaired:** Already migrated to the guided model.
- **Ambiguous:** Conflicting or mixed records left untouched with warnings for manual review.

Repair never deletes or modifies your legacy `ab_*` files on disk.
