# Disaster Recovery

Use this guide to recover Vault after a server failure, an array rebuild, or an Unraid reinstallation.

## The short version

1. Reinstall Unraid.
2. Install the Vault plugin.
3. Open **Disaster Recovery** → **Recover Vault**. On first run, you can select **Recover from a backup**.
4. Connect to the storage destination that contains the backups.
5. If the database backup is encrypted, enter the Backup Passphrase.
6. Restore the Vault database.
7. Change any folder paths that are different on the new server.
8. Restore your data from **Restore**.

If your backups are only on a Proxmox Backup Server, there is no Vault database backup. Follow [Recovering from Proxmox Backup Server](#recovering-from-proxmox-backup-server) instead of steps 3 to 8.

Make sure that you can connect to the backup storage. For a classic backup with age encryption, the Backup Passphrase is necessary. For a deduplicated backup, use the original `vault.key`, or the Backup Passphrase if a backup saved a recovery copy of the key on the destination.

<!-- prettier-ignore -->
!!! note "Digest-Only Container Backups and offline recovery"
    If you opted classic container Jobs into **Digest-Only Container Backups** (`container_image_digest_only`), Vault omitted `image.tar` and stored each container's immutable `sha256:` digest in `image_ref.json` instead. Restoring those containers on a rebuilt server requires container registry access (or a local image cache containing the recorded digest), unless you explicitly enable **Use the image's current tag** (`allow_unpinned_image`) in the manual Restore wizard. Digest-only Backup Runs write storage manifest `version: 3`, so install a Vault release that supports Digest-Only Container Backups when recovering them (archive-only runs continue writing `version: 2` for downgrade compatibility). Container backups on Proxmox Backup Server always work this way, except for images without a digest. If you require completely air-gapped container restores, keep `container_image_digest_only` disabled so `image.tar` is saved.

---

## Database snapshots on the flash drive

Vault normally uses a working database in RAM. At startup, Vault uses a snapshot from the cache pool or a copy from the flash drive. Vault can overwrite a database that you copy to the flash drive.

Vault signs cache pool snapshots with `vault.key`. The signature is in a `.auth` file. Vault keeps signatures for rotated copies in `rotated-auth/`.

On the first signed save after an upgrade, Vault writes `snapshot-auth.enrolled` next to `vault.key`. After that, Vault skips cache snapshots with missing or incorrect signatures. If no candidate passes validation, Vault uses a new database. Vault accepts USB copies without a signature.

To restore an older unsigned snapshot after enrollment:

1. Add `ALLOW_UNSIGNED_SNAPSHOT="yes"` to `vault.cfg`.
2. Restart Vault.
3. After Vault starts, remove the line from `vault.cfg`.

Vault still refuses a snapshot with an incorrect signature. Use **Recover Vault** or the `restore-db` API to validate and replace the database in one operation.

---

## Flash Drive Backups

The copy of Vault's database on the flash drive is the **USB Database Shadow**
(Settings → Database Location). It holds Vault's own state only. To protect the
rest of the flash drive, such as array assignments, the licence key and plugin
settings, add the **Flash Drive** to a backup job. Disaster Recovery shows a
hint while the flash drive is in no backup job.

A Flash Drive item backs up the whole drive (`/boot`, the default) or the
configuration only (`/boot/config`). Every Flash Drive Backup leaves out
earlier Unraid OS images (`prev/`, `previous/`), desktop trash and index
folders, earlier flash backup ZIPs (`*-boot-backup-*.zip`,
`*-flash-backup-*.zip` and `*-flash-config-*.zip`), `*.tmp` files, and Vault's live and shadow
database files. It keeps `vault.cfg`, `vault.key` and `snapshot-auth.enrolled`.
The `logs/` folder is left out unless the item includes it. The Job Editor
shows this list as **Always excluded for safety**.

`/boot/config` holds server secrets. Vault warns, without blocking, when a
Flash Drive Backup goes to a Destination without encryption. Encrypt the Job,
or use a Destination that encrypts what it stores, such as a Deduplicated
Destination, unless the Destination is already encrypted or kept offline.

### Restoring a Flash Drive Backup

Vault never writes a Flash Drive Backup back onto the running boot drive.
Pick the Flash Drive in **Restore** and choose one of two safe paths:

- **Download Bootable ZIP** (or **Download Config ZIP** for a
  configuration-only backup). Write a whole-drive ZIP to a new flash drive with
  the Unraid USB Flash Creator's local ZIP option. Copy a config ZIP's
  `config/` folder onto a freshly prepared drive.
- **Extract to Staging / Custom Path**. Restore everything, or only the files
  you pick, to a folder under `/mnt` or `/tmp`, then copy what you need. Pick
  one file to download it on its own.

By default Vault sets `startArray="no"` in `config/disk.cfg` in the download
or extracted copy, so the array waits for you after the first boot. Your
Restore Point is not changed.

Work through the **Guided Flash Restore Checklist** before you start the
array:

1. `config/super.dat` records the parity and data slot of each drive when the
   backup ran. If a drive has been replaced, added or moved since, open the
   **Main** tab and check every slot before starting the array.
2. Leave the `startArray="no"` safeguard on unless every drive is unchanged.
3. The licence key is tied to the flash drive's GUID. On a replacement drive,
   transfer it with **Tools → Registration → Replace key**.

`vault recover extract` also refuses to write to the boot drive, checks each
item's folder under `--to`, and refuses `/proc`, `/sys` and `/dev`.

---

## Recovering with the wizard

Open **Disaster Recovery**. Click **Recover Vault**. On first run, you can select **Recover from a backup** instead.

The wizard has five steps. Recovery **replaces the current Vault database**, including jobs, storage destinations, restore points, and history. Before recovery, the wizard shows how many jobs and destinations it will replace.

<!-- screenshot: step-1 -->

### Step 1 — Connect storage

1. Enter the connection settings for the storage destination that contains your backups.
2. If necessary, click **Test connection**.
3. Click **Connect**.

Before Vault saves the connection, it checks the storage for deduplicated backups and says whether it found them. The check only reads the storage. The saved connection keeps this setting even if you leave the wizard. If the check fails, fix the connection and click **Try again**, or choose **Deduplicated backups** or **Classic backups (not deduplicated)** and click **Connect**.

The wizard searches the `_vault` directory. It shows the database backups from newest to oldest. If it finds none, Vault removes the connection but keeps your entries, so you can correct them and click **Connect** again.

<!-- screenshot: step-2 -->

### Step 2 — Backup Passphrase

If Vault encrypted the database backup, enter the Backup Passphrase from the old server. Vault tests the passphrase before it starts recovery. If the passphrase is incorrect, enter it again. Vault skips this step for an unencrypted database backup.

<!-- screenshot: step-3 -->

### Step 3 — Restore

**Caution.** Make sure that you have the correct database backup. Recovery replaces the current database and its restore-point records.

The wizard shows the backups by date. It selects the newest backup by default.

1. Select the database backup.
2. Click **Restore this backup**.
3. If the current database is empty, click **Yes, restore my settings**.
4. If the wizard shows the replacement dialog, enter `REPLACE`.
5. Click **Replace Database** in the replacement dialog.

If this server already has an API key, Vault keeps that key. Vault downloads the database file and does not change the container, VM, or folder archives.

<!-- screenshot: step-4 -->

### Step 4 — Check paths

The wizard shows any paths it cannot find on the new server. It also shows possible replacement paths. Enter a replacement path for each applicable item. You can also change the paths later on **Jobs** or **Storage**.

Vault uses the old server's `vault.key` to protect deduplicated destinations. The Backup Passphrase can also unlock a destination if a backup saved a recovery copy of the key with that passphrase.

The wizard uses the passphrase from step 2 or asks for it in this step. Vault encrypts the destination keys again with this server's key. If a destination stays locked, the wizard shows which passphrase or key to use. See [Restoring vault.key](#restoring-vaultkey).

<!-- screenshot: step-5 -->

### Step 5 — Done

The wizard shows the restored jobs and storage destinations. Open **Restore** to recover container appdata, VM disks, or folders from the restore points.

---

## Recovering from Proxmox Backup Server

A Proxmox Backup Server (PBS) destination holds no copy of the Vault database, so the wizard cannot use it. If another destination has a database backup, recover that with the wizard first: it brings back the PBS destination, the Jobs and the Restore Points. Otherwise, import the backups into the new Vault.

**You need:**

- The host, datastore, namespace and certificate fingerprint of the PBS destination. The Disaster Recovery Kit lists them.
- The API token with its secret, or the user name and password. The login of the old server is the easiest. If you do not have it, create a new token.
- For encrypted backups: the PBS keyfile, and its passphrase if it has one.

**Steps:**

1. Install the Vault plugin on the new server and open it.
2. If you made a new token, let it read the backups of the old one. PBS shows a token only its own backups, and does not say that it hides others. Under **Configuration** → **Access Control** in PBS, give the token **and** its user the role `DatastoreReader` on the datastore or the namespace. New backups need `DatastorePowerUser` as well.
3. In Vault, open **Storage**, click **Add Storage** and select **Proxmox Backup Server**. Enter the same datastore and namespace as before. For encrypted backups, click **Import keyfile**. Click **Test connection**, then save. See [Proxmox Backup Server](storage-destinations.md#proxmox-backup-server).
4. Click **Import** on the card of the destination. Vault lists the backups with the server and the Job that made them. It starts with the newest ones, and one scan ends after 1000 backups or 90 seconds. Click **Look for older backups** to see the rest.
5. Select the backups and click **Import**. For each old Job, Vault adds a Job with the same name. It is disabled.
6. Open **Restore**. Select the items, then a Restore Point, then where to restore them. To restore only some files, browse the contents in the last step. Click **Run checks**, then **Start Restore**. Restore a Flash Drive Backup as in [Restoring a Flash Drive Backup](#restoring-a-flash-drive-backup).
7. Open each Job in **Jobs**. Check its items and paths, set a schedule, then enable it. An imported Job has no schedule, no scripts and one destination, and a Job without a schedule never runs on its own. A Job that was encrypted needs the keyfile in the destination before it can run.

A container with access to the host, such as privileged mode, a device or the Docker socket, needs your approval in the Restore wizard, because the backup comes from another server.

The Jobs of the new server write to backup groups of their own. The first run reads everything, but PBS still stores data that it already has only once. Vault's retention never deletes the imported backups. See [Importing backups from Proxmox Backup Server](storage-destinations.md#importing-backups-from-proxmox-backup-server) for this, and for a scan that finds nothing.

---

## Prepare before disaster strikes

Export a **Disaster Recovery Kit** from **Disaster Recovery** → **Export Disaster Recovery Kit** and keep it off the server. The ZIP holds a printable `recovery-guide.html`, a `recovery-manifest.json`, a `README.txt` and `vault recover` templates for each Destination: server facts, non-secret Destination details, your Jobs and Backup Items with their latest Restore Points, non-secret Notification Channel settings, Global and per-Job Dead Man's Switch configurations, and step-by-step recovery instructions. Secret and secret-equivalent fields — storage passwords, S3 keys, API keys, webhook URLs, tokens, notification passwords, ntfy topics, Dead Man's Switch push URLs, and your Backup Passphrase — never appear in the kit; the kit marks fields to re-enter as `<ENTER_SECRET>`, so keep the real values in a password manager. From the Unraid web UI (not over an API key) you can tick **Include vault.key** to add the Server Key and a `SECURITY-WARNING.txt`; that kit then counts as your saved copy of `vault.key`, so keep it encrypted or offline. Export a new kit after you add or change Destinations, Jobs, Notification Channels, or Dead Man's Switch settings.

- Keep the Backup Passphrase outside the server. The passphrase is necessary to decrypt classic backups with age encryption and encrypted database backups.
- Keep a copy of each PBS keyfile and its passphrase outside the server. Encrypted backups on [Proxmox Backup Server](storage-destinations.md#encryption-on-proxmox-backup-server) cannot be restored without it. The kit shows the fingerprint of the key that you need.
- Keep a copy of `vault.key` outside the server. To download the key, open **Settings** → **Security** → **Server key**. For a deduplicated destination, use the original key if the destination has no recovery copy. Vault also encrypts storage passwords and replication API keys with this key. See [Stored credentials and vault.key](#stored-credentials-and-vaultkey).
- On at least one storage destination, enable **Include in DB backup**. Vault then writes your settings to that destination after a successful backup.
- Keep at least one storage destination outside the server. The backups stay available if the server fails.
- Keep the storage connection settings in a safe place. Use these settings to connect to storage during recovery.

### Setup Readiness Checklist

While you set Vault up, the Dashboard shows a **Setup Readiness Checklist**. Each step ticks itself off when Vault sees it done:

1. **First clean Backup Run**: a Job finished a successful Backup Run and kept its Restore Point.
2. **Offsite copy configured**: a Restore Point is on a Destination that counts as offsite, or you confirmed your backups are copied offsite another way.
3. **Alerts configured**: a Notification Channel you added, or a Dead Man's Switch, is enabled. The built-in Unraid channel does not count, because every install has it.
4. **Recovery key protected**: a copy of `vault.key` is recorded, or a Backup Passphrase protects your deduplicated backups.
5. **Disaster Recovery Kit exported**: exporting the kit with **Include vault.key** ticked completes steps 4 and 5 together.

Once every step is complete, or you choose **Hide checklist**, the Dashboard stops showing it. It stays hidden if a step later stops being true: the **No offsite copy** warning, the `vault.key` caution and Anomalies report those problems instead. You can view the checklist at any time from **Disaster Recovery** → **Setup Readiness Checklist** → **View checklist**. If you hid it before finishing, **Show on the Dashboard again** brings it back.

### Restoring vault.key

`vault.key` lives beside the Vault database: on Unraid,
`/boot/config/plugins/vault/vault.key`. To put a saved copy back:

1. Stop Vault (Settings → Vault → Stop, or `/etc/rc.d/rc.vault stop`).
2. Copy the file to `/boot/config/plugins/vault/vault.key`.
3. Start Vault.

The CLI tools take a key from anywhere with `--key`, for example
`vault dedup repair --key /path/to/vault.key` or
`vault recover … --key /path/to/vault.key`.

### Stored credentials and vault.key

Storage passwords, S3 keys, replication API keys and Notification Channel
secrets (such as a Discord webhook URL) are encrypted in the database with
`vault.key`. Hosts, paths and usernames stay readable. The same
server keeps working as before, including after restoring an older database,
which is sealed as soon as it is restored.

If you restore the database on a server with a different `vault.key`, **Storage** and **Settings → Notifications** show **Credentials locked**. Backups and replication syncs fail if the applicable credentials are locked, and Vault skips a locked Notification Channel until its secret is entered again.

Use one of these procedures to unlock the credentials:

- Restore the original `vault.key` with the [key restore procedure](#restoring-vaultkey).
- Enter the credentials again for each storage destination, replication target or Notification Channel.

You can still change other settings on a locked destination, such as its name
or path, and the sealed credentials are kept.

A locked deduplicated destination needs one of these before its dedup key can
be unlocked.

Upgrading seals existing credentials on the first start, and also rewrites the
local snapshot, rotated snapshots and flash copies. Database backups already on
your storage are not rewritten. Without a Backup Passphrase, older ones still hold
plaintext credentials until pruning removes them, after 14 more backups. Delete
`_vault/vault.db.*` on the destination if you want them gone sooner.

When you set a Backup Passphrase, the next database backup replaces
`_vault/vault.db.latest.db` with the encrypted `_vault/vault.db.latest.age`.
Readable copies with a date in their name stay until 14 newer copies exist.

When you uninstall Vault, it keeps `vault.key`. A new installation can use the key to open the same destinations.

If you have a copy of the key or do not need the backups, you can delete `/boot/config/plugins/vault/` after uninstallation.

If the destination has a recovery copy of the key, anyone with its passphrase and access to the destination can read the backups. Use a strong Backup Passphrase.

---

## Prove your database backups restore

A backup you have never restored is a hope, not a plan. A **Restore Drill** restores the databases in a backup to temporary storage on this server and checks that they open cleanly, without touching your apps (unless you choose a [drill target](#drill-into-a-container-you-choose), whose data a drill replaces).

The **Restore Drills** card on the Disaster Recovery page lists every Backup Item with a Database Dump, such as a folder or container with SQLite Online Backup turned on, or a PostgreSQL, MySQL, MariaDB, MongoDB, Redis or Valkey container with a Database Dump. For each one it shows:

- the latest result in words (**Passed**, **Failed**, **Partly passed**, **Incomplete**, **Skipped**, **Skipped: image missing**, **Cancelled** or **Not drilled yet**);
- **Proven restorable as of** the time of the newest backup whose drill fully passed, and how long ago that drill ran. When the latest drill did not pass, this reads **Last proven restorable as of** and says the proof is from an older drill;
- **Show details**, with the databases checked and any problem found.

The card groups items by Job. Each Job shows its drill schedule, with **Edit schedule** to change it in place, and its own **Run Drill Now**. With no Database Dump yet, the card explains how to turn one on and links to **Jobs**.

Select **Run Drill Now** to drill the Job's newest backup. To drill an older backup, open **Restore**, choose the items, and use the shield button beside a Restore Point. Restore Points show **Drilled** only when the whole drill passed, **Drill Failed** when an item failed, and **Partly drilled** when some items passed and others could not be fully checked.

What a drill does, and what it never does:

- It reads the list of files your backup recorded and restores only the databases on it, into a private folder that Vault creates in your staging directory (**Settings → Temporary Work Area**) or on a cache pool, never in RAM and never over your appdata, shares, VMs or flash drive. Drills do not stage on the flash drive or under `/mnt/user` or `/mnt/user0`; if your staging directory is there, Settings warns you and drills use a cache pool instead. If there is nowhere suitable, the item is skipped and the drill says why.
- It checks each SQLite database read-only with `PRAGMA integrity_check` (`quick_check` for databases over 1 GiB, at most 5 minutes each). An item passes only when every database the backup recorded was restored and passed. An item with more than 128 databases is checked up to that limit and shown as **Incomplete**, never as passed.
- For PostgreSQL, MySQL, MariaDB, MongoDB, Redis and Valkey it restores only the Database Dump, then replays it into a throwaway container started from the same image your container used, and checks that the database answers and lists its databases (or keys). The container has no network, no published ports, no extra privileges, only the drill's own folder mounted and a password made up for that drill. It is removed with its volumes when the check ends, and Vault removes any left by a crash when it starts and once a day. Your own database container and its data are never touched, unless you choose a drill target (below).
- Drills never download images. If the image your backup recorded has been removed, the drill uses the local image with the same tag and says so in **Show details**, because it may be a newer version. If there is no such image, the item shows **Skipped: image missing** as a warning; pull the image again to drill it.
- Each throwaway container gets 1 GiB of memory and no swap, 1 CPU, 256 processes and 10 minutes per database. If a large database runs out of memory, the drill fails and says so; raise the limits under **Drill settings** on the Disaster Recovery page (256 to 8192 MiB, 2 to 60 minutes).
- It reads from your backup storage and never writes to it, never starts, stops or recreates your own containers or VMs, and never connects to the network.
- It removes its folder when it ends, including after a failure, a cancel or a daemon restart.
- Only one drill runs at a time. A drill stops after 2 hours, skips an item whose databases (and, for backups without deduplication, the archives it downloads) come to more than 100 GiB, and stops an item when the staging disk would fall below 2 GiB free or its free space cannot be read.

A drill that finds a problem means that backup would not restore cleanly. Run a new backup, then drill again. Drill history is kept for 90 days, and the latest passed and failed result for each item is always kept.

### Drill settings

**Drill settings**, below the Restore Drills card, holds:

- **Restore Drills**: a switch, on by default. Off, no drill runs, manual or scheduled; the Run Drill Now and schedule actions are hidden; the Setup Readiness Checklist drops its Restore Drill step and the health summary stops counting drills. Job drill schedules are kept and resume when you turn drills back on.
- The memory and time limits of the throwaway drill containers. They used to be under **Settings → General**, which now links here.

### Choose the image a drill uses

By default a drill uses the image your container ran when it was backed up. To prove a dump against another image, for example a newer PostgreSQL release, edit the Job, open the container, and enter **Restore Drill image** under its Database Dump, such as `postgres:17`. The image must already be on this server, because Vault never downloads one, and it must be an image of the same database. If it is missing or of another database, the drill shows **Skipped: image missing** and says why. The drill container has the same isolation as always, and **Show details** names the image you chose.

### Drill into a container you choose

Instead of a throwaway container, a drill can replay a database backup into a container of yours that you keep for this, such as a second PostgreSQL container. This proves the dump restores into the exact setup you would recover with. **Every drill deletes that container's data**, so use one that holds nothing you need.

1. Create the container yourself, from an image of the same database, with its data on its own folder (such as `/mnt/user/appdata/pg-drill`) or a named volume. Vault never creates or downloads one.
2. Under **Drill targets** on the Disaster Recovery page, choose the container (containers Vault would refuse are listed but greyed out, with the reason), tick the box confirming its data is replaced on every drill, and select **Add drill target**.
3. Edit the Job, open the database container, and under its Database Dump choose the target in **Restore Drill target**.

Vault refuses a container a Job backs up, one created with `--rm` (stopping it for the drill would delete it), one whose server does not listen on 127.0.0.1 (IPv6-only listeners included), one using the `host` network or another container's network, one of another database, a MySQL or MariaDB container without a root password it can read, one whose data folder is a share or appdata root or is shared with another container, and a Redis or Valkey server with AOF on.

Vault also refuses data that another container mounts, because an app of that container would see the drill replace it. For a container a Job backs up, the rule is:

- It blocks the target when it mounts the data, or a folder inside it, either read-only or writable.
- It also blocks the target when it mounts a folder holding the data **writable**, such as a file manager or code editor that mounts all of `/mnt` read-write. That covers every target under `/mnt`.
- A **read-only** mount of a folder holding the data does not block the target. For example, a monitor such as telegraf, glances or netdata that mounts `/` read-only owns nothing in the data.
- A read-only mount that the Jobs exclude from that container's backup is ignored. A writable one still blocks, because the container can still write through it.

The refusal names the mount and says whether it is writable. Give the target a **named volume** (`-v pg-drill-data:/var/lib/postgresql/data`), or its own appdata subfolder that no other container mounts.

On Unraid Vault compares paths as the same share: `/mnt/cache/appdata/pg-drill`, `/mnt/disk1/appdata/pg-drill` and `/mnt/user/appdata/pg-drill` are one folder. It also refuses a target whose server is pointed at a config file Vault does not read (such as `--defaults-file` or `-c config_file=`), or whose data folder has another mount inside it.

Jobs that add new containers automatically never add a drill target, and a Job cannot back one up. While a drill uses a target, it cannot be removed as a drill target.

During the drill Vault stops the container, disconnects it from all its networks, empties its data folder and replays the backup into it with no network attached. Afterwards, whether the drill passed, failed or was cancelled, it reconnects every network with the same static IP addresses, aliases and MAC address, and starts it again if it was running. **Show details** names the container. If Vault could not put a network or the run state back, the drill fails and says what to check, and the alert says the drill target could not be put back. Before it changes anything, Vault writes how to put the target back to a small file in its folder on the flash drive. If Vault or the server stops mid-drill, Vault puts the target back when it starts again: it reconnects any network the target is missing and starts it if it was running. A target that is already back is left alone. Until the target is back, you cannot remove it as a drill target. If the target will not stop after a drill, Vault leaves it disconnected and the drill says so.

The target needs free space for the replay: about twice the dump plus 1 GiB on the filesystem that holds its data, counting what it holds now. Vault skips the drill if there is less, and stops it if free space falls below 512 MiB. A MongoDB dump from a replica set (taken with its oplog) cannot be replayed into a drill target. Vault skips it, so drill that item in the default throwaway container. **Show details** says whether the drill replaced the target's data. After a drill the target holds the backed-up databases. A PostgreSQL or MongoDB target keeps its own admin login: the user and password in its own settings still work. Its PostgreSQL user keeps its password and attributes. A MongoDB target keeps all of its own users, and the backup's users are not restored into it. A MySQL or MariaDB target takes the backup's users and passwords, as a real restore would, so it then answers to the backup's root password. The next drill sets the target up again from its own settings.

Start a target that is on `br0` (or has another static IP address) before a drill if it is stopped: Docker does not report the MAC address of a stopped container, so Vault skips the drill rather than reconnect it with a new MAC. A running target keeps its MAC address.

### Scheduled drills and alerts

To drill a Job automatically, open the Job in the Job Editor, expand **Advanced options → Scheduled Restore Drills**, and turn on **Run Restore Drills on a schedule**. **Use weekly preset (Sunday 05:00)** sets the weekly schedule in one click, or pick any schedule. Leave it off for manual drills only.

- A scheduled drill tests the Job's newest Restore Point. It starts within 10 minutes of its time, so Jobs on the same schedule do not all start together, and it waits for any drill already running.
- While a Backup Run or Restore Run uses the same Destination, the drill waits and the Activity Log says so. Vault checks again every 10 minutes; after 6 hours it skips this time and tries again at the next scheduled time. **Run Drill Now** never waits.
- A schedule missed while Vault was stopped is not caught up when it starts again.
- A read-only replica never runs drills.

Each Notification Channel can send **Restore Drill failed** (`drill.failure`) and **Restore Drill passed** (`drill.success`). New channels get failure alerts and not success alerts; when you upgrade, every channel that sends **Backup failed or stalled** also sends **Restore Drill failed**. A Job's channel selection applies. Drills never check in with a Dead Man's Switch.

A Database Dump that fails a drill, including one that ran out of memory, also raises a critical **Anomaly** for that item. The next drill in which that item fully passes resolves it, and so does removing the item from the Job or deleting the Job. A channel that sends **Restore Drill failed** does not also send that Anomaly. A cancelled drill sends no alert and raises no Anomaly. Alerts say only why each item failed, such as "ran out of memory" or "could not read from the Destination"; the full error is on the Restore Drills card. A drill skipped because a container image is no longer on the server is a warning on the card and in the Activity Log, never an Anomaly.

The Dashboard shows how many Database Dumps passed or failed their latest drill. On a server with Database Dumps that a Restore Drill can test (SQLite, PostgreSQL, MySQL/MariaDB, MongoDB and Redis/Valkey), the Setup Readiness Checklist adds a sixth step, **First Restore Drill verified**, which completes on the first drill that passes. If you finished the checklist before this step existed, it opens on the Dashboard again until that first drill passes, unless you hid it.

## Recovering without the web UI (CLI fallback)

If you cannot reach the web UI, use the API from a device that can connect to Vault.

1. If necessary, add the backup destination with `POST /api/v1/storage`.
2. Find its destination ID with `GET /api/v1/storage`.
3. List its snapshots with `GET /api/v1/storage/ID/db-backups`.
4. Select the path of the database backup to restore.

The example uses an encrypted database backup. Replace `_vault/vault.db.latest.age` with the selected path. For an unencrypted `.db` file, send only the `storage_path` field. Replace `ID` with the destination ID. Replace `SERVER` with the address on which Vault listens. Use `127.0.0.1` on the server for the default configuration.

```bash
IFS= read -rs -p 'Backup Passphrase: ' VAULT_BACKUP_PASSPHRASE
printf '\n'
printf '%s' "$VAULT_BACKUP_PASSPHRASE" |
jq -Rs '{storage_path: "_vault/vault.db.latest.age", passphrase: .}' |
curl -X POST http://SERVER:24085/api/v1/storage/ID/restore-db \
  -H 'Content-Type: application/json' -d @-
unset VAULT_BACKUP_PASSPHRASE
```

The `read` command reads the passphrase without showing it on the screen. `jq` encodes the passphrase as JSON, including quotes or backslashes. You can also supply a JSON file with `-d @restore.json`.

On the Vault server, you can use `curl` without an API key. From another machine, include `-H "X-API-Key: $VAULT_API_KEY"`.

A new installation has no API key. To make one, run `vault api-key generate` on the server. You can also use **Settings** → **Security** → **API Access** in the Vault UI.

---

## Recovering files without a Vault server

Use `vault recover` to extract files from backup storage without a running Vault server. The command works on **Linux, macOS, and Windows**. It works without the Vault database. It does not write to or delete data from backup storage.

Download `vault-windows-amd64.exe` from the
[releases page](https://github.com/tinkerologie/vault/releases) on Windows. On
Linux the `vault` binary from the plugin package works the same way.

### What you need

- **Access to the backup storage.** A local disk, a mounted network share, or
  the connection details of an SFTP, SMB, WebDAV, S3 or Google Drive destination. NFS
  exports are not mounted for you: mount the export and point `--path` at it.
  `vault recover` does not support Proxmox Backup Server.
- **Deduplicated backups.** The original server key protects the deduplication master key. Copy `/boot/config/plugins/vault/vault.key` from the Unraid flash drive or its backup. Specify the file with `--key`. If the destination has a recovery copy of the key, you can use the Backup Passphrase instead. Use `--passphrase-file` or `VAULT_PASSPHRASE`.
- **The Backup Passphrase, for classic backups with age encryption.** Put it in a file
  and pass `--passphrase-file`, or set `VAULT_PASSPHRASE`. Passphrases and
  passwords are never accepted as command-line arguments.

### Steps

The examples use Windows paths. On Linux or macOS, use paths such as
`/mnt/backups` and `~/vault.key`. On Windows, run them in PowerShell or
Command Prompt as `.\vault-windows-amd64.exe recover …`.

1. **List the backups.** Use the `POINT` value in the other commands.
   Use `<job>/latest` for the newest backup for that job.

   ```sh
   vault recover list --path Z:\backups --key C:\keys\vault.key
   ```

   The command also names each backup that it cannot use, with the reason. If
   the newest backup of a job is one of these, `<job>/latest` stops with an
   error. Give the `POINT` value of an older backup instead.

2. **Look inside one item** (optional):

   ```sh
   vault recover contents --path Z:\backups --key C:\keys\vault.key --point "Daily Containers Backup/latest" --item sonarr
   ```

3. **Extract.** Each item gets its own folder under `--to`. Add `--include`
   (repeatable) to extract only some paths, using the paths `contents` prints.

   ```sh
   vault recover extract --path Z:\backups --key C:\keys\vault.key --point "Daily Containers Backup/latest" --item sonarr --to C:\recovered
   ```

For other storage types, use `--type` with `--config-file`, a JSON file with
the same fields as the destination's settings in Vault. For example
`--type s3 --config-file s3.json`:

```json
{
  "bucket": "my-backups",
  "region": "us-east-1",
  "endpoint": "https://s3.us-east-1.amazonaws.com",
  "access_key": "…",
  "secret_key": "…",
  "base_path": "vault"
}
```

| `--type` | Fields                                                                                                                                                                                                                          |
| -------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `s3`     | `bucket`, `region`, `endpoint`, `access_key`, `secret_key`, `base_path`, `force_path_style`                                                                                                                                     |
| `sftp`   | `host`, `port`, `user`, `password` or `key_file`, `base_path`, `host_key` or `known_hosts_file` (required. If you omit both, the error shows the server's fingerprint. Confirm the fingerprint before you use it as `host_key`) |
| `smb`    | `host`, `port`, `user`, `password`, `share`, `base_path`                                                                                                                                                                        |
| `webdav` | `url`, `username`, `password`, `base_path`                                                                                                                                                                                      |
| `gdrive` | `base_path` (default `Vault`), and `client_id` and `client_secret` if the destination used your own Google client                                                                                                               |

For Google Drive, leave out `refresh_token`. `vault recover` then shows a code to enter at Google and waits for you to sign in. It does not save the sign-in, so each command asks again. Use the Google account and the Google client that made the backups: Google hides them from any other client.

Keep that file private — it contains your storage credentials.

### What you get

- **Folders and plugins:** the backed-up files.
- **Containers.** Vault puts each volume under its container path (for example, `config/…`). The `_vault-metadata/` directory contains the Unraid template, configuration, image archive, and database dump if available.
- **VMs and other items.** Vault decrypts and decompresses the files (for example, disk images, `domain.xml`, and NVRAM). For an incremental or differential VM backup, each run has its own directory, in order from oldest to newest. Later disk images depend on earlier ones.
- **Incremental and differential backups** are rebuilt from their whole
  chain, and files deleted before the chosen backup are removed again.
- `--raw` copies a classic backup's archives out without unpacking them.

**Damaged backups.** `vault recover` extracts everything it can read. A damaged file, or a run of the chain that is lost, does not stop the rest. The summary marks the item `INCOMPLETE` and names what is missing, and the command fails so that a script notices. An archive that Vault cannot match to its volume goes into `_vault-metadata/<run>/` as it is stored. When the newest copy of a file is in a run that cannot be read, Vault recovers the older copy, lists the file under `may be an older version`, and records it as `outdated` in the report. Check those files before you use them. `contents` prints what it can list, and says when the list may lack files or when an archive is gone. It does not read the archives, so only `extract` finds a damaged one.

**Nested mounts.** When a container mounts one volume inside another, the files at that path come from the inner volume, as the container sees them. The report says how many files of the outer volume are hidden that way. For a classic backup, use `--raw` to get them.

Stored checksums are verified while extracting. A summary is printed and a
`vault-recover-report-<time>.json` file is written into the `--to` folder.

On Windows, Vault changes names that Windows cannot store.

- Vault replaces `:` `?` `*` `"` `<` `>` `|` and trailing dots or spaces with `_`. For example, `run:01.log` becomes `run_01.log`.
- Vault puts `_` before reserved device names. For example, `CON.txt` becomes `_CON.txt`.
- Vault adds a suffix such as `(2)` when names differ only by case.

The report lists all name changes. Vault does not recreate symbolic links on Windows. On Linux and macOS, Vault recreates relative links if their targets stay inside the item. Vault does not recreate absolute links, device files, or file ownership.

These rules are the same for classic and deduplicated backups. The report names each link that Vault does not recreate, with its target and the reason. Deduplicated backups made by 2026.12.00 or earlier contain no links, so the report cannot name them.

On Linux or macOS, use `--safe-names on` to apply the Windows naming rules. On Windows, Vault always applies these rules.

To recover on a replacement server, use the [wizard](#recovering-with-the-wizard) to recover the Vault database. Then use **Restore** to recover containers, VMs, and folders.

---

## After recovery

- Run the path check (wizard step 4, or review Jobs/Storage) if your array or
  share layout changed.
- Open **Restore** to restore your data.
- Re-check **Settings** → **Security** → **Encryption** and consider a fresh test backup to confirm
  the pipeline end to end.
