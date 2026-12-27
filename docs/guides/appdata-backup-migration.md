# Migrating from AppData Backup

Vault includes a 4-step wizard for migrating from Unraid's **AppData Backup** plugin (`appdata.backup` and `appdata.backup.beta`). Your existing backup archives are never modified or deleted.

Open the wizard from the Dashboard discovery banner or from **Storage → Migrate from AppData Backup** (`#/migration`).

> **Daemon-only workflow:** Guided migration works only on a primary Vault daemon. Read-only replicas and Assistant Keys cannot access migration endpoints.

---

## Architecture: Imported History Jobs vs Future Vault Jobs

Vault separates your historical AppData Backup archives from future Vault backups (see [ADR 0013](../adr/0013-native-appdata-job-conversion-and-imported-history-retirement.md)):

- **Imported History Job:** A permanently disabled Job backed by a **read-only** Storage Destination pointing at your `ab_*` folder. It is hidden from the **Jobs** page and lives exclusively on Vault's **Restore** page, where you can browse and restore its Restore Points, convert it into a standard Vault Job, or retire its database records via **Remove Imported History**. It is excluded from scheduling, Retention Policy, orphan cleanup, Garbage Collection, Replication, daily storage health checks, ordinary deletion, and protection status.
- **Future Vault Job:** An ordinary `standard` Vault Job writing native backups to an explicit writable Storage Destination (local, SFTP, SMB, NFS, WebDAV, S3, or Google Drive) that does not overlap the original AppData Backup folder. Newly created Jobs start **disabled (unlocked)** so they do not overlap your old plugin schedule and support full standard Job editing, scheduling, duplication, and deletion.

Imported Restore Points never count as current protection. Vault never copies `ab_*` archives into native Vault backups.

---

## Step-by-Step Workflow

The wizard walks through four steps: **1. Detect → 2. Scan & Verify → 3. Migrate & Convert → 4. Finish**.

### 1. Detect

- **Automatic detection** checks standard plugin config paths (`/boot/config/plugins/appdata.backup/config.json` and `appdata.backup.beta/config.json`) in read-only mode. Click **Scan** to start.
- **Custom location (collapsible)** offers preset dropdowns, path inputs, and native **file and folder browsers**. Pick a `config.json` file or `ab_*` folder under `/boot`, `/mnt`, or ZFS pools.
- **Resume banner:** Unfinished Migration Sessions appear in a compact banner so you can resume them directly.

### 2. Scan & Verify

- Vault inventories every `ab_YYYYMMDD_HHMMSS` (and `-failed`) backup set and classifies each archive artifact. It flags failed, incomplete, or unavailable sets with warnings.
- Review discovered schedules, backup set counts, sizes, and warnings.
- **Verify All / Verify Set (optional):** Run streaming archive checks and SHA-256 verification with live progress and cancellation.
- Click **Continue to Import** when ready.

### 3. Migrate & Convert

Convert your AppData Backup setup into a native Vault Job and optionally import existing backup sets in one unified flow:

1. **Convert to Vault Job (default):** Works both when a `config.json` was scanned and on **folder-only scans** (where Vault infers container candidates from discovered `ab_*` archive artifacts and matches them against live Docker containers, marking missing containers as **Stale Items**):
   - **Convert to a new Vault Job (default):** Name the new `standard` Vault Job and select an explicit writable Destination (starts unselected) or click **Create new destination** to configure any supported Destination type inline (local paths overlapping the AppData Backup folder are blocked).
   - **Editable item checklist:** Review and toggle containers (with native **Container Group** and **Stale Item** badges), **Flash Drive Backup**, and validated non-overlapping extra folders before creating or appending.
   - **Append to an existing Vault Job:** Append only your checked items without changing the target Job's Destination, schedule, or retention.
   - **Import history only:** Skip Job creation and import only read-only history (you can still convert it later from the Restore page or Migration page).
2. **Import existing backup history:** Select `ab_*` backup sets to adopt into a read-only **Imported History Job**. Uncheck all sets to create only the `standard` Vault Job without creating an empty Imported History Job or read-only Destination. Archives stay in place on disk. If the source folder goes offline, Vault marks Restore Points unavailable without deleting records or integrity history.

Settings that do not map 1:1 (such as hook script slots, VM XML-only metadata, or skipped invalid include paths) appear as **non-blocking notes**. Vault never executes migrated hook scripts.

### 4. Finish

- Vault marks the Migration Session **completed** automatically and summarizes your imported sets and Vault Jobs.
- **One-click actions:** Click **Enable schedule** or **Run first backup now** for any newly created Vault Job.
- **View & Restore Imported Backups:** Open Vault's **Restore** page (`#/restore?job=<id>`) to browse or restore imported backups.
- **Operator reminder:** After verifying your Vault backups, disable the old schedule in Unraid (`Settings → Appdata Backup`). Keep your `ab_*` folder read-only until you no longer need imported history.

> **Vault stays strictly read-only toward the third-party plugin.** Vault never disables AppData Backup schedules, uninstalls the plugin, edits `config.json`, or deletes `ab_*` folders.

---

## Restoring Imported AppData Backups

Browse and restore imported Restore Points from Vault's **Restore** page (`#/restore`):

- Select the **Imported History Job** and choose a Restore Point (`ab_*` backup set).
- **Browse Contents:** Inspect archive entries safely without extracting them to disk.
- **Restore to Alternate Location (default, safe):** Extract archives, templates, or extra files to an alternate folder. Vault enforces tar-slip, symlink-escape, and collision protection.
- **In-Place Restore (explicit two-step review):** Available only for eligible container archives and templates. Vault builds a deterministic plan showing target paths and container steps. After your single-use approval, Vault stops affected containers, extracts safely, and restarts them.
- **Export-only artifacts:** `vm_meta.tgz` and USB flash `.zip` backups are **export-only to an alternate directory**. Vault does not create libvirt VMs, recover VM disks, or overwrite `/boot` in place.
- **Convert to Vault Job:** If an Imported History Job does not yet have a linked Vault Job, click **Convert to Vault Job** on the Restore page's Imported Backups card (or on the Migration page's previous sessions list) to open the conversion modal with Destination picker and editable item checklist without modifying existing imported Restore Points.
- **Remove Imported History:** Once you no longer need imported history in Vault, click **Remove Imported History** on the Restore page to atomically remove Vault's database records (the Imported History Job, its imported Restore Points, and its unreferenced read-only Destination) without ever touching files on disk or any converted `standard` Vault Job. Because daily storage health checks skip read-only legacy Destinations, removing the old AppData Backup folder from disk never triggers health alerts.

---

## Repairing Previous AppData Backup Imports

Older Vault imports of `ab_*` archives cannot be restored through the native container restore pipeline.

Open **Storage → Repair Previous Imports** to run a read-only scan. Vault classifies existing records as:

- **Eligible:** Safe to upgrade idempotently into a Migration Session and read-only Imported History Job.
- **Already repaired:** Already migrated to the guided model.
- **Ambiguous:** Conflicting or mixed records left untouched with warnings for manual review.

Repair never deletes or modifies `ab_*` files on disk.
