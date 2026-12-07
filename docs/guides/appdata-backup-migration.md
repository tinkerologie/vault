# Migrating from AppData Backup

Vault includes a guided 4-step migration wizard for moving from Unraid's **AppData Backup** plugin (`appdata.backup` and `appdata.backup.beta`) to Vault without modifying or deleting your existing backup archives.

Open the workflow from the Dashboard discovery banner (when AppData Backup is detected) or from **Storage → Migrate from AppData Backup** (`#/migration`).

> **Daemon-only workflow:** Guided migration is available only on a primary Vault daemon. Read-only replicas and Assistant Keys are denied access to migration endpoints.

---

## Architecture: Imported History Jobs vs Future Vault Jobs

Vault keeps your historical AppData Backup archives completely separate from future Vault backups (see [ADR 0012](../adr/0012-simplified-appdata-migration-and-imported-history.md)):

- **Imported History Job:** A permanently disabled Job backed by a **read-only** Storage Destination pointing at your existing `ab_*` directory. It groups imported AppData Backup Restore Points so you can browse and restore historical archives from Vault's standard **Restore** page, while remaining excluded from scheduling, Retention Policy, orphan cleanup, deduplication Garbage Collection, Replication, ordinary deletion, and current protection status.
- **Future Vault Job:** A standard Vault Job writing native Vault backups to a writable Storage Destination. You can create a new Vault Job (choosing an existing or new Destination), append discovered items into an existing Vault Job without altering its Destination, schedule, or retention, or skip setting up future backups. Newly created Vault Jobs start **disabled (unlocked)** so they do not overlap your old plugin schedule until you enable them.

Imported AppData Backup Restore Points never count as proof of current protection, and Vault never copies `ab_*` archives into native Vault backups.

---

## Step-by-Step Workflow

The migration wizard guides you linearly through four steps: **1. Detect → 2. Scan & Verify → 3. Import → 4. Finish**.

### 1. Detect

- **Automatic detection** inspects standard local plugin configuration paths (`/boot/config/plugins/appdata.backup/config.json` and `appdata.backup.beta/config.json`) in read-only mode and offers a single primary **Scan** action.
- **Custom location (collapsible)** lets you pick a preset config or backup root from dropdowns, type a path, or use Vault's native **file and folder browser modals** to select a `config.json` file or `ab_*` backup folder on your Unraid host (`/boot`, `/mnt`, and ZFS pools).
- **Resume banner:** If you have unfinished Migration Sessions, a compact banner lets you resume them directly without cluttering the screen.

### 2. Scan & Verify

- Vault inventories every `ab_YYYYMMDD_HHMMSS` (and `-failed`) backup set, classifies artifacts (container `.tar.gz`/`.tar.zst`/`.tar`, Unraid XML templates, `extra_files`, `vm_meta.tgz`, flash `.zip`), and surfaces warnings for failed, incomplete, or unavailable sets.
- Review discovered schedules, backup set counts, sizes, and warnings.
- **Verify All / Verify Set (optional):** Streams archive readability checks (and SHA-256 verification when checksums exist) with live progress and cancellation support.
- Click **Continue to Import** when you are ready to proceed.

### 3. Import

Configure two independent choices on one screen:

1. **Import existing backups:** Select which `ab_*` backup sets to adopt into a read-only **Imported History Job** (uncheck all sets to skip importing history). Archives stay in place on disk and remain read-only. If the source folder later goes offline, Vault marks affected Restore Points unavailable without deleting their records or integrity history.
2. **Future Vault backups** (when a `config.json` was scanned): For each discovered schedule, choose whether to:
   - **Create a new Vault Job** — pick an existing writable Destination or create a new local Destination folder using the folder browser.
   - **Add to an existing Vault Job** — append only missing discovered items to an existing Vault Job without changing its Destination, schedule, or retention.
   - **Skip** — configure future backups yourself later on the Jobs page.

Any AppData Backup settings that do not map 1:1 to Vault (such as custom hook script slots, which Vault never executes, or containers that no longer exist in Docker) are shown as **non-blocking notes**.

### 4. Finish

- Vault marks the Migration Session **completed** automatically and summarizes your imported backup sets and created/updated Vault Jobs.
- **One-click actions:** Optionally **Enable schedule** or **Run first backup now** directly for any newly created Vault Job.
- **View & Restore Imported Backups:** Jump straight to Vault's main **Restore** page (`#/restore?job=<id>`) to browse or restore your imported backups.
- **Operator reminder:** Once you are happy with your Vault backups, disable your old AppData Backup schedule in Unraid (`Settings → Appdata Backup`) and keep your `ab_*` folder read-only until you no longer need imported history.

> **Vault remains strictly read-only toward the third-party plugin.** Vault never disables AppData Backup schedules, never uninstalls the plugin, never edits `config.json`, and never deletes `ab_*` folders.

---

## Restoring Imported AppData Backups

Browse and restore imported AppData Backup Restore Points directly from Vault's main **Restore** page (`#/restore`):

- Select the **Imported History Job** and choose a Restore Point (`ab_*` backup set).
- **Browse Contents:** Inspect archive entries safely without extracting them to disk.
- **Restore to Alternate Location (default, safe):** Extracts container archives, templates, or extra files to a user-chosen alternate directory with tar-slip, symlink-escape, and collision protection.
- **In-Place Restore (explicit two-step review):** Available only for eligible container archives and templates. Vault builds a deterministic plan showing exact target paths and container lifecycle steps, requires explicit time-bounded single-use approval, stops affected containers, extracts safely, and restarts containers.
- **Export-only artifacts:** `vm_meta.tgz` (VM metadata XML/NVRAM) and USB flash `.zip` backups are strictly **export-only to an alternate directory**. Vault does not create libvirt VM domains, recover VM disks, or overwrite `/boot` in place from imported archives.

---

## Repairing Previous AppData Backup Imports

If you previously imported `ab_*` archives using Vault's older importer, those records cannot be restored through the native container restore pipeline.

Open **Storage → Repair Previous Imports** to run a read-only scan that classifies existing records as:

- **Eligible:** Safe to upgrade idempotently into a guided Migration Session and read-only Imported History Job.
- **Already repaired:** Already migrated to the guided model.
- **Ambiguous:** Conflicting or mixed records left untouched with warnings for manual review.

Repair never deletes or modifies your `ab_*` files on disk.
