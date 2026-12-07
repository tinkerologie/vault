# Migrating from AppData Backup

Vault includes a 4-step wizard for migrating from Unraid's **AppData Backup** plugin (`appdata.backup` and `appdata.backup.beta`). Your existing backup archives are never modified or deleted.

Open the wizard from the Dashboard discovery banner or from **Storage → Migrate from AppData Backup** (`#/migration`).

> **Daemon-only workflow:** Guided migration works only on a primary Vault daemon. Read-only replicas and Assistant Keys cannot access migration endpoints.

---

## Architecture: Imported History Jobs vs Future Vault Jobs

Vault separates your historical AppData Backup archives from future Vault backups (see [ADR 0012](../adr/0012-simplified-appdata-migration-and-imported-history.md)):

- **Imported History Job:** A permanently disabled Job backed by a **read-only** Storage Destination pointing at your `ab_*` folder. Browse and restore its Restore Points from Vault's **Restore** page. It is excluded from scheduling, Retention Policy, orphan cleanup, Garbage Collection, Replication, ordinary deletion, and protection status.
- **Future Vault Job:** A standard Vault Job writing native backups to a writable Storage Destination. You can create a new Job, append discovered items to an existing Job, or skip this step. Newly created Jobs start **disabled (unlocked)** so they do not overlap your old plugin schedule.

Imported Restore Points never count as current protection. Vault never copies `ab_*` archives into native Vault backups.

---

## Step-by-Step Workflow

The wizard walks through four steps: **1. Detect → 2. Scan & Verify → 3. Import → 4. Finish**.

### 1. Detect

- **Automatic detection** checks standard plugin config paths (`/boot/config/plugins/appdata.backup/config.json` and `appdata.backup.beta/config.json`) in read-only mode. Click **Scan** to start.
- **Custom location (collapsible)** offers preset dropdowns, path inputs, and native **file and folder browsers**. Pick a `config.json` file or `ab_*` folder under `/boot`, `/mnt`, or ZFS pools.
- **Resume banner:** Unfinished Migration Sessions appear in a compact banner so you can resume them directly.

### 2. Scan & Verify

- Vault inventories every `ab_YYYYMMDD_HHMMSS` (and `-failed`) backup set and classifies each archive artifact. It flags failed, incomplete, or unavailable sets with warnings.
- Review discovered schedules, backup set counts, sizes, and warnings.
- **Verify All / Verify Set (optional):** Run streaming archive checks and SHA-256 verification with live progress and cancellation.
- Click **Continue to Import** when ready.

### 3. Import

Configure two independent choices on one screen:

1. **Import existing backups:** Select `ab_*` backup sets to adopt into a read-only **Imported History Job**. Uncheck all sets to skip history import. Archives stay in place on disk. If the source folder goes offline, Vault marks Restore Points unavailable without deleting records or integrity history.
2. **Future Vault backups** (when a `config.json` was scanned): Choose an action for each discovered schedule:
   - **Create a new Vault Job:** Pick an existing writable Destination or browse for a new local folder.
   - **Add to an existing Vault Job:** Append missing discovered items only. Your existing Destination, schedule, and retention stay unchanged.
   - **Skip:** Configure future backups later on the Jobs page.

Settings that do not map 1:1 (such as hook script slots or missing containers) appear as **non-blocking notes**. Vault never executes migrated hook scripts.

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

---

## Repairing Previous AppData Backup Imports

Older Vault imports of `ab_*` archives cannot be restored through the native container restore pipeline.

Open **Storage → Repair Previous Imports** to run a read-only scan. Vault classifies existing records as:

- **Eligible:** Safe to upgrade idempotently into a Migration Session and read-only Imported History Job.
- **Already repaired:** Already migrated to the guided model.
- **Ambiguous:** Conflicting or mixed records left untouched with warnings for manual review.

Repair never deletes or modifies `ab_*` files on disk.
