# Backup Jobs

A backup job defines _what_ to back up, _where_ to put it, _when_ to run, and how many copies to keep. This guide explains every option in the job wizard.

## Creating a Job

Go to **Jobs** → **Create Job**. The wizard has four steps.

![Create backup job wizard](../screenshots/14-job-wizard.png)

---

### Step 1 — What

Select the items to include in this job. Vault lists items from your server.

| Category             | What's included                                                                                      |
| -------------------- | ---------------------------------------------------------------------------------------------------- |
| **Containers**       | Docker containers (image, XML template, and all mapped appdata volumes); per-container path excludes |
| **Virtual Machines** | libvirt VMs (live snapshot or cold backup depending on running state); NVRAM preserved               |
| **ZFS datasets**     | Native `zfs send`/`receive` with snapshot management                                                 |
| **Folders**          | Any arbitrary path on your server (e.g. `/mnt/user/appdata`, `/boot/config`)                         |
| **Plugins**          | Installed Unraid plugins: the installer and the configuration folder                                 |

#### Notes on containers

- Vault backs up the container image, its XML template, and the included host paths.
- Vault skips Unix sockets, device nodes, and named pipes. These files do not cause the backup to fail.
- Vault supports containers that use Tailscale.
- Vault skips bind mounts that point to the host root (for example, `/` → `/rootfs`). It does not scan the host filesystem for these mounts.

#### Mount point detection and auto-skip overrides

The job editor lists the bind mounts and named volumes for each container.

- **Appdata paths.** Vault includes paths such as `/mnt/cache/appdata/...` and `/mnt/user/appdata/...`. It also includes named volumes by default.
- **Shared data paths.** Vault excludes paths such as `/mnt/user/media`, `/mnt/user/downloads`, `/mnt/user/isos`, `/mnt/user/domains`, `/mnt/user/backups`, and `/mnt/remotes` by default. This prevents large backups of shared data.
- **Include a shared data path.** Select its mount in the job editor if the path contains application data (for example, an SQLite database). The mount shows `included (override)`.
- **System and hardware paths.** Vault always excludes `/dev`, `/proc`, `/sys`, `/run`, root `/mnt`, and direct `/mnt/diskN` paths. You cannot include these paths.
- **Databases.** For PostgreSQL, MySQL, or MariaDB, you can include a logical dump (`database.sql`). For MongoDB the dump is a `mongodump` archive (`database.archive`); for Redis or Valkey it is an RDB snapshot (`database.rdb`). SQLite databases inside the backed-up mounts are covered by [SQLite Online Backup](#sqlite-online-backup).

#### SQLite Online Backup

Copying a SQLite database while an application writes to it can capture the main file from one moment and its `-wal` file from another. SQLite Online Backup avoids this. Vault copies each database on the host with SQLite's own online backup (pure Go, nothing runs inside the container), checks the copy, and stores the clean copy in the archive in place of the live file.

- **When it runs.** On by default for a container with **Keep running** set, because that container is backed up while it writes. Turn off **SQLite Online Backup** on the container to opt out. For a stopped container or a folder item it is an opt-in switch: for folders it sits under **Folder Settings & Exclusions**.
- **What it finds.** Files named `*.db`, `*.sqlite`, `*.sqlite3` or `*.db3`, or any file with a `-wal` file beside it, that start with the SQLite header. Excluded paths, excluded mounts and read-only mounts are skipped, links are never followed, and each item handles at most 128 databases and checks at most 1,024 candidate files. If an item has more, the rest are backed up as raw files, the run log says so and the Backup Run is a Partial Backup.
- **How it checks.** Each copy is opened read-only and checked with `PRAGMA integrity_check`, or the faster `PRAGMA quick_check` for databases over 1 GiB, with a 5-minute limit per database. The live database is opened read-only too, so Vault never checkpoints or changes it.
- **What the archive holds.** The verified copy replaces the database file, and its `-wal`, `-shm` and `-journal` files are left out, so a restored database is consistent on its own with no replay step. In a differential or incremental run, a database whose file and `-wal` did not change is carried by the parent Restore Point instead of being copied again.
- **When it fails.** A database that cannot be copied (for example, one locked by another process for longer than its wait budget) or that fails its check is backed up as its raw files. The run log names it and the Backup Run is a Partial Backup. The total size of the verified copies is tracked like any Database Dump, so a sudden shrink raises a `db_dump_size_drop` anomaly.
- **Unraid user shares.** Vault reads each database through the same path Docker mounts into the container, never through a `/mnt/user` or `/mnt/<pool>` twin. If that path is on a user share (`/mnt/user/...`), the backup still runs and the run log adds a warning. Make the share an Exclusive Share, or point the container at `/mnt/<pool>/appdata` directly, for reliable SQLite locking.
- **Staging.** The copies are written to Vault's staging directory and removed as soon as the archive is written. If that directory is RAM-backed (tmpfs, such as `/tmp` on Unraid), each volume may stage at most 256 MiB of copies at a time; a larger database is backed up as its raw files, the run is a Partial Backup, and the run log asks for a disk staging directory.
- **Impact on running apps.** A WAL database is copied in one read transaction that never blocks its writers. A rollback-journal database (for example Grafana's default) is copied a few hundred pages at a time so writers can commit between steps; if a busy writer keeps changing it, the rest is copied in one pass, during which its writers wait. Vault waits at most 5 seconds for a locked rollback-journal database, 30 seconds for a locked WAL database, 60 seconds in total per item, and spends at most 30 minutes per item; databases left over are backed up raw and named in the run log.
- **Snapshot-and-Resume.** With a container snapshot, the copy reads the database from the read-only snapshot, not from the restarted container. A database the application closed cleanly (no `-wal` or `-journal` beside it) is opened as immutable there, because SQLite cannot create its `-shm` file on a read-only snapshot.
- **Differentials and incrementals.** A database is re-copied unless it has not changed since the parent run started and the parent holds a clean copy of it. A parent that holds the raw files (an older backup, or a raw fallback) always gets a fresh copy. A database the application writes after that check but before Vault archives it is copied at that point.
- **Restores.** When Vault restores a database without its `-wal` or `-journal`, it removes any `-wal`, `-shm` or `-journal` left beside it in the destination, so SQLite cannot replay stale changes over the restored copy. This also applies to file-picker restores and to restores of a backup chain.

#### Container database dumps

For containers that run PostgreSQL, MySQL, or MariaDB, Vault can make a logical SQL dump. Vault stores `database.sql` with the backup, outside the volume archive. If the job uses compression, the file has a `.gz` or `.zst` suffix.

For MongoDB, Redis, and Valkey containers, Vault recognises the server by its image name (for example `mongo`, `bitnami/mongodb`, `redis`, `bitnami/redis`, `redis/redis-stack`, `valkey/valkey`). The containers need no credentials in their environment: Vault uses them when they are present and connects without them otherwise.

- **MongoDB.** Vault first asks the server whether it is part of a replica set. On a replica set the archive includes the oplog (`--oplog`), so it is a point-in-time copy; a standalone server is dumped without it. Vault reads the root account from `MONGO_INITDB_ROOT_USERNAME`/`MONGO_INITDB_ROOT_PASSWORD` or the Bitnami `MONGODB_ROOT_*` variables. With only the Bitnami application user (`MONGODB_USERNAME`, `MONGODB_PASSWORD`, `MONGODB_DATABASE`), Vault dumps that one database and records a warning. The password reaches `mongodump` through `--config` on a pipe (`/dev/fd/3`), so it is never on a command line and never written to a file. This needs MongoDB Database Tools 100.3.0 or later in the container, which current `mongo` and `bitnami/mongodb` images ship. With older tools an authenticated dump is skipped with a message saying so, because those tools only accept a password on the command line. Vault checks the exit status and the archive's structure, including that every collection reached its end marker.
- **Redis and Valkey.** Vault streams a fresh snapshot with `redis-cli --rdb -` (or `valkey-cli`). The password comes from `--requirepass` in the container's command, `REDIS_ARGS`, or `REDIS_PASSWORD`/`VALKEY_PASSWORD`, and is passed in the `REDISCLI_AUTH` environment variable, never on the command line. If the server refuses the replication command (`SYNC`), Vault runs `BGSAVE`, waits for it to finish, and reads the saved file instead, with a warning in the run log. If a save is already running, Vault waits for it and then asks again. Vault checks the exit status, the snapshot's `REDIS` (or Valkey 9 `VALKEY`) header, its end-of-file marker, and its CRC-64 checksum. A server configured with `rdbchecksum no` writes no checksum; Vault keeps that snapshot but records it as not validated, with a warning.

Vault writes a small `database.meta.json` file beside each dump. It records the database kind, the dump size before compression, and whether the dump passed Vault's checks. On a deduplicated destination the same record is stored with the dump. Restore Points made before this file existed still restore normally.

Vault takes the dump while the container is still running, before it stops the container. In the stop-all container mode, Vault takes every requested dump first and then stops the containers. If the dump fails, Vault still backs up the container's volume files. The run log names the failure and the Backup Run ends as a **Partial Backup**, never as a clean success. Common causes are a container that is stopped or restarting when the backup starts, missing database credentials in the container's environment, or a dump that produced no output.

Vault also tracks the size of each container's dump over time. A dump that shrinks suddenly raises a `db_dump_size_drop` anomaly. See [Anomaly Detection](anomaly-detection.md).

Vault reloads the dump automatically if the backup identifies the dump as the authoritative copy. The dump is the consistent copy if Vault backed up the volumes while the database ran. Vault waits until the restored database is ready. Then it reloads the dump.

For PostgreSQL, the dump replaces the restored databases that it holds. Vault sets them aside, loads the dump into empty databases, and then deletes the old ones, so the server needs free space for both copies for a while. Other databases on the server stay as they are. If the dump cannot be loaded, Vault puts the restored databases back, keeps the dump as a separate file and shows a warning on the restore. If that fails too, or Vault stops in the middle, the restore fails and the old databases are still in the server under names that start with `vault_before_reload_`. Run the restore again to start over. Vault ends open connections to these databases, so stop the apps that use the server before you restore it. Objects that you added to `template1` stay as they are in the restored files. Settings and permissions that you gave to the database named `postgres` itself are not in a dump, so set them again.

MongoDB dumps are reloaded with `mongorestore --archive --drop`, adding `--oplogReplay` when the archive holds the oplog. Redis and Valkey load their data when they start, so Vault puts the snapshot in the restored data directory as `dump.rdb` before it starts the container. Vault works out the data directory and file name from the image (Bitnami images use `/bitnami/redis/data` or `/bitnami/valkey/data`), a configuration file the container's command names (such as `redis-server /usr/local/etc/redis/redis.conf`) or Bitnami's mounted `redis.conf`/`overrides.conf`, when a restored mount provides it, and the command's flags. It places the snapshot only when AOF is off and the data directory has no AOF files (`appendonly.aof` or `appendonlydir`): a server with AOF enabled rebuilds its data from those files and ignores `dump.rdb`. Bitnami images enable AOF unless `REDIS_AOF_ENABLED` (or `VALKEY_AOF_ENABLED`) is `no`. When a mount holds the data directory, Vault writes only into a mount the restore itself wrote, in a location an in-place volume restore may use (under `/mnt`, a Docker named volume, or a temporary directory), and never follows a symlink out of that mount. When any of this does not hold, or the configuration file cannot be read, Vault leaves the data directory alone and keeps the snapshot as a separate file, with a warning in the log.

A Redis or Valkey container can have no mapped data folder, as in Immich's Compose file, or only an anonymous volume, which a backup leaves out. The Database Dump is then the only copy of its data. Vault copies the snapshot into the new container before it starts, also when the container was stopped for the backup. If AOF is on, or the data directory is kept in memory (`tmpfs`), the image makes the data directory a symlink, or the server reads a configuration file that is not in a restored folder, Vault cannot do this and the restore shows a warning.

Vault keeps the dump as a separate file in these conditions:

- The volume has a newer, consistent copy because Vault stopped the database before it archived the volumes.
- The restored container did not run.
- The restored database did not become ready.

Vault moves the dump from temporary storage to a permanent location. The restore progress and logs show the path (`database dump saved to …`).

- With a custom restore location, Vault uses `<location>/<container>-database.sql` (with the compression suffix if applicable).
- Without a custom restore location, Vault puts the file next to the first restored volume (for example, `/mnt/user/appdata/<container>-database.sql`).
- If neither exists, the dump stays in the backup and the restore shows a warning.

Vault starts the file name with the container name to prevent conflicts in a shared directory. You can import the dump manually (for example, `mysql < database.sql`, `psql -f database.sql`, or `mongorestore --archive=<container>-database.archive`; a Redis snapshot is copied in as `dump.rdb` while the server is stopped). This procedure applies to classic and deduplicated backups.

#### Excluding container sub-paths

In the job wizard, you can list subpaths to exclude for each container. Examples include `/config/Library/Application Support/Plex Media Server/Cache` and `/config/Sonarr/MediaCover`.

Use paths as the container sees them, not paths on the server. You can also use patterns:

- `/config/cache/*` leaves out everything in that folder, but keeps the empty folder. `*` stands for one folder or file name.
- `/config/*.log` leaves out the logs directly in `/config`.
- `[` and `]` in a full path are part of the name, such as `/config/Backup [1]`.
- `*.log`, without a path, leaves out files with that name everywhere in the container's volumes.

A backup fails when the patterns leave out everything in all volumes of a container, for example `/config/*` for a container with only `/config`.

The wizard uses `GET /api/v1/presets/exclusions` to show preset rules for applications such as Plex, Sonarr, and Radarr. It also shows `notes` and `warnings` from that response when available.

#### Container appdata path and volume exclusions

Vault includes application data by default and excludes most other bind mounts.

- **Appdata path.** Open **Settings** → **General** → **Docker Appdata Path**. Set **Appdata Directory**. The default is `/mnt/user/appdata`. Vault includes mounts under this path and `/mnt/cache/appdata`. It also includes Unraid configurations under `/boot`.
- **Other bind mounts.** Vault excludes paths such as `/mnt/user/media`, `/mnt/user/downloads`, and custom array paths by default. Vault includes Docker named volumes (for example, Compose volumes under `/var/lib/docker/volumes`).
- **Include a mount.** Open the container under **Container Settings, Mounts & Exclusions**. Select the shared data mount or other permitted mount.
- **System paths.** You cannot include device and virtual filesystem mounts (for example, `/dev`, `/proc`, `/sys`, `/mnt/disk*`, or root `/mnt`).

#### Container order, autostart delays and stop timeouts

Under **How**, **Container Order** sets the order Vault stops and restarts containers.

- **Unraid Docker tab** (default for new jobs). Vault reads the order you set by dragging containers on the Docker tab (`/boot/config/plugins/dockerMan/userprefs.cfg`). Containers start in that order and stop in reverse. Containers that are not on the tab come last, in alphabetical order. If the file is missing, for example on a server that is not running Unraid or after **Reset** on the Docker tab, the run uses the job item order and the run log says so.
- **Job item order** (kept by jobs created before this option existed). Containers start in the order they are listed in the job and stop in reverse.

**Respect Unraid autostart delays** (on by default with the Unraid order) applies the wait set for each container on the Docker tab (`/var/lib/docker/unraid-autostart`). After Vault restarts a container it stopped, it waits that many seconds before it starts the next one. Vault caps each wait at 300 seconds, skips the wait after the last container, and cuts the wait short if the run is cancelled; it still restarts every container it stopped. The waits apply when Vault restarts several containers together (**Batch** mode); in **Sequential** mode only one container is down at a time, so there is nothing to wait for. The run log lists the order used and each wait.

**Default stop timeout** sets how many seconds a container may take to shut down cleanly before Docker forces it (1–600). Leave it at 0 to use the container's own timeout or Docker's default of 10 seconds.

Each container also has these settings under **Container Settings, Mounts & Exclusions**:

- **Keep running** (`no_stop`). Vault backs up the container without stopping it, in both Sequential and Batch mode.
- **SQLite Online Backup** (`sqlite_online_backup`). On by default when **Keep running** is set; see [SQLite Online Backup](#sqlite-online-backup).
- **Stop timeout**. Overrides the job's default stop timeout for this container (1–600 seconds).

Vault never starts a container that was not running when the backup began, and always restarts a container it stopped, even when the run is cancelled, a stop times out after the container went down, or the backup fails unexpectedly. A container that fails to stop, or that Vault cannot restart, fails its item, so the run reports a partial backup rather than success.

#### Snapshot-and-Resume

**Snapshot-and-Resume** (off by default) shortens container downtime on ZFS and btrfs pools. In **Sequential** mode, Vault saves the container's configuration, takes any Database Dump, stops the container, takes a read-only snapshot of its appdata, starts it again straight away and then backs up from the snapshot. The container is down only for the stop, the snapshot and the start. The Job editor shows a hint when your appdata share is on a ZFS or btrfs pool. A differential run that finds nothing changed skips the stop and the snapshot.

A container uses a snapshot only when every folder Vault backs up for it is on a single ZFS dataset or btrfs subvolume on one pool or disk, with no other dataset, subvolume or mount inside it. On ZFS, shares set to a single pool (including Exclusive Shares) qualify, because Unraid makes each share a dataset. On btrfs, Unraid creates shares as plain folders, so the appdata share (or each container's folder) must first be made its own subvolume; Vault never snapshots a whole btrfs pool. Vault checks again right after the container stops and falls back if the data has moved meanwhile. A container with a Database Dump is always stopped for its backup, even on a differential run that finds nothing changed. A share that spans several disks, the array on XFS, Docker volumes inside `docker.img`, or a mix of ZFS and btrfs do not: Vault then stops the container for the whole backup as usual, and the run log and the **Fallback** badge in the Backup Run item details say why. A fallback is not a partial backup.

Each container can override the Job setting under **Container Settings, Mounts & Exclusions** with **Use the Job setting**, **On** or **Off**. A container set to **Keep running** is never stopped or snapshotted.

In **Batch** mode, Vault stops every container, takes one snapshot per dataset or subvolume for all the containers that qualify, starts those again straight away in start order and backs them up from the snapshot. The early start stops at the first container in the start order that could not be snapshotted: that container and every container after it stay stopped until they are backed up and then start in order, so no container starts while one it may depend on is still down. Vault deletes each snapshot as soon as the last container that reads it is backed up.

#### Container Groups

Containers that depend on each other, such as an app and its database or a VPN and the containers that use it, can share a **Container Group**. Type a group name under **Container Settings, Mounts & Exclusions**; the field suggests the groups already in the job. In **Sequential** mode, a group runs as one unit at the place of its first container in the Container Order:

1. Vault takes the Database Dumps of the group while the containers run.
2. It stops the group in reverse start order. A container set to **Keep running**, or that was not running, is not stopped.
3. If every stopped container qualifies for Snapshot-and-Resume, it takes one snapshot per dataset or subvolume, starts the group again straight away and backs up from the snapshot. Otherwise it backs the group up while it is stopped, and the item details say why.
4. It starts the containers it stopped in start order, with the autostart delays.

On a differential run, a group whose containers are all unchanged and have no Database Dump or SQLite Online Backup is not stopped. If one container fails to stop, Vault starts the containers of that group it already stopped, marks the group's items as failed and carries on with the rest of the job. The run is a partial backup if other items were backed up, and failed if the group held all of them.

**Coordinate stop/start only** keeps a grouped container out of the backup: Vault stops and starts it with its group but does not back it up. Use it for a container whose data you do not need but that must not run while the others are stopped. Each group needs at least one container that is backed up. If such a container fails to stop, the run log shows a warning. In **Batch** mode a group is started early from the snapshot only when all its containers qualify. The Backup Run item details show each container's group.

Vault names its snapshots `vault_appdata_<date>_<time>_<n>` on ZFS and `.vault_snap_<date>_<time>_<n>` on btrfs (inside the subvolume, briefly visible there). It deletes each one as soon as the container's backup ends, also when the run fails or is cancelled. It removes leftovers with these names when the daemon starts and before each run, and it never deletes any other snapshot or dataset. Backups skip `.vault_snap_*` folders. Restores are unchanged: the backup records the original host paths.

#### Auto-update containers after backup

**Auto-update containers after backup** (off by default) keeps containers on their latest image without a separate updater. Once every container in the Job is backed up, its Restore Point is recorded and before the post-script runs, Vault asks each container's registry for the digest its image tag names now. This is a manifest `HEAD` request: Docker Hub does not count it as a pull. Vault pulls (at most 2 minutes per container) only when that digest differs from the local image. When the new image arrives, Vault:

1. Records the update in its database (in hybrid mode it also saves the database to disk first, and does not update the container if it cannot), then stops the container and renames it aside (`<name>-vault-rollback-<container ID>`); nothing is deleted yet.
2. Creates a new container with the same name and settings on the new image, labelled `net.tinkerologie.vault.update-of=<old container ID>` so Vault can tell it is its own: mappings, networks and fixed IP addresses, MAC address, environment, labels, restart policy and anonymous volumes. Settings that came from the old image itself (such as its default environment) are taken from the new image instead.
3. Starts it and checks it. A container with a Docker HEALTHCHECK must become healthy within its start period plus its retries (at most 10 minutes). A container without one must keep running for **Keep running for** seconds (30 by default, up to 300) without restarting or exiting.
4. If that works, removes the old container. If create, start or the check fails, removes the new container, renames the original back and starts it on its previous image, with a warning in the run log.

**A rollback restores the previous image, not the appdata.** If the new version changed its data (a database migration, for example) before it failed, restore the container from that run's Restore Point. Vault keeps the previous image until the container's next successful update, so the Restore Point can be restored without the registry. Vault does not try a rolled-back image again; it waits until the tag names a different one.

Vault then updates Unraid's update status (`/var/lib/docker/unraid-update-status.json`), so the Docker tab shows the container as up to date, or as having an update available after a rollback.

Vault only updates a container that it stopped and started again in this run and whose backup fully succeeded: no skipped files and no failed Database Dump. That way there is always a complete backup to go back to. It skips, with the reason in the run log:

- containers pinned to a digest (`image@sha256:…`) or created from an image ID, and images that were never pulled from a registry or have lost their tag;
- containers managed by Docker Compose (`com.docker.compose.project` label), containers removed when they stop (`--rm`), and containers whose network other containers share (`--network container:…`);
- containers set to **Keep running**, **Coordinate stop/start only**, that were not running, or that a differential run left running because nothing had changed;
- any container when the registry cannot be reached. After a rate limit (`429`), Vault stops asking that registry for the rest of the run. Vault uses no registry credentials: an image that needs them is reported as a warning once a day, and as information in between.

When a member of a Container Group has a new image, the whole group stops in reverse start order and starts in start order with the autostart delays; only the members with a new image are recreated. If one member cannot be stopped, none is updated. If one member rolls back, the rest of the group keeps its current image in that run.

Cancelling the run before a container is stopped abandons its update. Once it is stopped, Vault finishes the update or rolls it back. When Vault shuts down mid-update, it cuts a long stop and the health check short, rolls back and starts the containers again within a few seconds each. If Vault stops before it can (a crash or power loss), it repairs the container when it starts again, before any scheduled backup, and again before each Backup Run until the repair is done: it puts the original back under its name and starts it, removes the new container it had created, and starts Container Group members it had stopped.

The repair only touches what the update made. If you have since re-created or edited the container from the Docker tab, removed the renamed-aside original, or renamed it, Vault changes nothing and tells you. An update interrupted more than 6 hours earlier has its names put back, but Vault starts nothing, in case you stopped the container on purpose since. If Docker refuses a repair 5 times (attempts while Docker is not answering at all do not count), Vault stops trying and tells you what to rename back.

An update, rollback or failed update never changes the backup result: it is a warning. If an update leaves a container not running, the run log and Activity Log show an error and Notification Channels subscribed to **Container auto-update needs attention** (`container.update_failed`) are notified; so they are when a repair stops short as described above. The Backup Run item details show **Updated** (with the old and new digests), **Rolled back**, **Update failed** or **Update failed: stopped**. Each container can override the Job setting under **Container Settings, Mounts & Exclusions** with **Use the Job setting**, **On** or **Off**.

#### Digest-only container images

On Classic (non-deduplicated) Destinations, Vault saves each container's full `image.tar` archive by default so restores work without internet or registry access. When you back up containers to a space-constrained Classic Destination (such as off-site WebDAV, SFTP, or S3), you can enable **Digest-only container images** (`container_image_digest_only`, off by default) under Container options in Step 3 (**How**). The toggle appears whenever a Job includes containers and targets at least one Classic Destination; when all Destinations on a Job are Deduplicated, the toggle is replaced with a note because Deduplicated Destinations always store image digests without `image.tar`. A Job on [Proxmox Backup Server](storage-destinations.md#proxmox-backup-server) has a note too: it always stores the digest, and adds `image.tar` only for an image without one. On multi-Destination Jobs with both Classic and Deduplicated Destinations, the setting governs all Classic Destinations on that Job.

- **How capture works & automatic fallback.** Vault inspects each container's running image ID and omits `image.tar` only when it can prove an immutable `sha256:` repository digest matching the container's configured image. Instead of `image.tar`, Vault uploads a small per-step `image_ref.json` sidecar (encrypted as `image_ref.json.age` when age encryption is enabled). If a container uses a locally built or digest-less image, Vault automatically falls back to saving `image.tar`, logs a clear warning, and completes the Backup Run as `completed` (not a Partial Backup).
- **Deduplicated Destinations.** Vault always stores the digest there. If an image has no digest, for example because you built it on the server, Vault stores the image too, and the restore needs no registry. An image that did not change is stored only once. If Docker cannot save the image, the backup continues and the run log has a warning.
- **Backup Chain boundaries.** Vault records each container's effective format (`digest` or `archive`) on every Restore Point. Switching a container between `archive` and `digest` (by toggling the Job setting, hitting a local-image fallback, or returning to a registry-backed image) automatically promotes that Backup Run to a **Full Backup** starting a new Backup Chain so no digest-only chain has an archive ancestor. Multi-container incremental or differential Jobs that mix a registry-backed container and an always-local container take one initial Full Backup and stay incremental on later runs while each container's format stays consistent. Updating a container to a new image digest counts as changed content even when its volumes did not change.
- **Minimum reader version & manifest compatibility.** Archive-only Backup Runs keep writing storage `manifest.json` `version: 2`, preserving downgrade compatibility with earlier Vault releases. Any Backup Run containing at least one Digest-Only Container Backup writes `manifest.json` `version: 3`, which requires a Vault version that supports Digest-Only Container Backups. Older Vault binaries skip `version: 3` on scan/import and refuse digest-only points before mutating Docker or workload files if reached via catalogue or replication. Newer compatibility-aware readers also skip future unrecognized image formats with an upgrade warning during scan, import, and replication sync while still importing or syncing valid points.
- **Restore trade-offs & explicit approval.** Digest-only Restore Points show a **Digest-only** badge and their recorded immutable digest in the Restore Point timeline, the Restore wizard review step, and Restore Request / Recovery Evidence views. Restore uses the local Docker image cache if the exact digest is already present, or pulls `repo@sha256:...` from the registry before stopping the existing container or writing volumes. If the digest is unavailable locally and cannot be pulled (for example, offline recovery or an upstream pruned tag), restore refuses before making any changes and requires explicit operator approval (**Use the image's current tag** / `allow_unpinned_image`) in the manual Restore wizard.
- **Offline Verification & Restore Drills.** Post-backup Verification, scheduled Verification, Recovery Evidence, and Isolated Restore Drills stay strictly offline, checking `image_ref.json` presence, SHA-256 checksum, JSON validity, and digest syntax without contacting registries or pulling images.

#### Auto-include new containers

You can enable **Auto-Include New Containers** for a container backup job.

- Vault adds new Docker containers to the job during scheduled or manual runs.
- For each new container, Vault includes appdata mounts and named volumes. It excludes bind mounts outside appdata by default.
- Vault does not add containers with the Docker label `vault.exclude`.
- Vault removes a container from the job after the container is absent for at least 24 hours. This prevents removal during short interruptions.

#### Backing up Immich

Immich detection works for both the official `ghcr.io/immich-app/immich-server` image (media root mounted at `/data`) and the imagegenius fork `ghcr.io/imagegenius/immich` (`/photos`). The recommended exclusions cover both layouts:

|                         | Always backed up (critical)               | Excluded (regeneratable)  |
| ----------------------- | ----------------------------------------- | ------------------------- |
| Official (`/data`)      | `upload`, `library`, `profile`, `backups` | `thumbs`, `encoded-video` |
| imagegenius (`/photos`) | `upload`, `library`, `profile`, `backups` | `thumbs`, `encoded-video` |

Thumbnails and re-encoded video are re-created by Immich on demand after a restore, so excluding them saves space without data loss. The `upload`/`library`/`profile` folders hold your original photos and videos and are never excluded.

Immich stores asset metadata in a PostgreSQL database in a separate container. A backup of the Immich container does not include this database. A file copy of a running database is not crash-consistent.

Use one of these methods:

1. **Use the Immich database backup.** Open **Administration** → **Settings** → **Backup Settings** in Immich. Enable the database dump. Immich writes `.sql.gz` files to `/data/backups` or `/photos/backups`. A Vault backup of the media root includes the photos and the dump.
2. **Use a separate Vault job.** Add the Immich PostgreSQL container to its own job. Vault stops the container before it archives the data directory.
3. **Use a pre-backup script.** Use `docker exec` to run `pg_dump` and write the dump to the media root. Vault runs the **Pre-backup script** before it stops containers. The script environment contains `VAULT_JOB_NAME`, `VAULT_STATUS`, `VAULT_JOB_ID`, and `VAULT_RUN_ID`.

#### Notes on ZFS datasets

Vault uses `zfs send` for full backups and `zfs send -i` for incremental backups. Vault also manages the snapshots.

Vault restores with `zfs receive -F`. This command keeps properties and child datasets. It overwrites the dataset in the job item. For a local job without a configured dataset, Vault uses the dataset name of the item.

For an imported or replicated job, set a dataset on the item or select a dataset as the restore location. Vault refuses the restore without an explicit target for these jobs. Vault does not select a pool root as the restore location automatically.

After an upgrade, examine the target of jobs that an older version imported. The target can be a dataset name from the backup. Vault marks older imported items during upgrade if it can find their run history. If you purged that history, Vault treats the job as local.

The restore uses the local values for `mountpoint`, `canmount`, and `overlay`, or inherits them. Vault mounts the dataset after the receive. The host must have the `zfs` binary on `PATH`.

#### Notes on folders

- You can back up `/mnt/user/appdata` to get all container appdata in one shot without selecting individual containers.
- Folder backups only wake the destination disk when writing — the source array is read sequentially.

---

### Step 2 — Where & when

Select the **Primary** storage destination this job will write to. If you have not added one yet, use **Add storage** right inside the wizard or go to **Storage** first — see [Storage Destinations](storage-destinations.md). This step also sets the schedule.

#### Stop Unit capture and staging space

Every Backup Run, whether the Job has one Destination or several, works through the Job one **Stop Unit** at a time. A Stop Unit is one container in per-item mode, a Container Group, every container of a **Stop all** Job, or any other single item.

1. Vault stops the unit once and captures each of its items to a local staging copy, beside your local Primary Destination or in the Staging Area.
2. It restarts the unit's containers.
3. It delivers the unit to every Destination.
4. It frees the unit's staging space before it moves on to the next unit.

Staging therefore needs room for the largest Stop Unit, not the whole run. Containers stay stopped only while they are captured, not while uploads run. In **Stop all** mode, items that are not containers are captured before or after the containers, never while they are down.

- **Short staging space.** Before stopping a Stop Unit, Vault estimates its size from the last Restore Points, plus the last size of each Database Dump it takes before stopping a Container Group or **Stop all** containers, and compares it with the free staging space. If it will not fit, Vault captures and delivers that unit item by item while it stays stopped. Its containers are down for longer, and the run log and the notification get a warning that names the estimate, the free space and the shortfall. A Stop Unit of one item is already captured and delivered on its own, so its warning says only that it may not fit. Items backed up for the first time have no estimate.
- **One Deduplicated Destination.** When a Job's only Destination is Deduplicated, Vault streams each item's chunks straight into it while the unit is stopped, so the item needs no staging space. Database Dumps, VMs and ZFS datasets are still staged first.
- **Deferred Upload is gone.** The Job setting that kept every capture local until the end of the run was removed: Stop Unit capture already restarts containers before uploading.

#### Multiple Storage Destinations (Primary + Secondary)

Any standard Backup Job can attach zero or more **Additional Destinations** alongside its required **Primary Destination** so you can write local and offsite copies in one run without stopping containers twice.

- **Single-capture fan-out.** Each Stop Unit is stopped and captured once, then delivered concurrently (bounded by the Job's upload concurrency) to the Primary and every Secondary Destination. See [Stop Unit capture and staging space](#stop-unit-capture-and-staging-space).
- **Any mix of Classic and Deduplicated Destinations.** You can combine Classic and Deduplicated Destinations freely (Classic + Classic, Dedup + Dedup, or Classic + Dedup). Each Deduplicated Destination streams into its own chunk repository with its own keys and chunk index.
- **Proxmox Backup Server.** It can stand next to Classic and Deduplicated Destinations. Runs with it stage every item in full, and Classic Destinations still store only the changes. See [Proxmox Backup Server](storage-destinations.md#proxmox-backup-server).
- **Independent Backup Chains.** Every Destination that succeeds creates its own Restore Point and maintains an independent Backup Chain (`parent_restore_point_id` scoped per `(Job, Destination)`). When a newly attached or lagging Destination has no baseline for an incremental or differential Job, Vault takes one shared full capture on that run (so containers still stop only once) and records a self-contained Full Backup on each Destination — with Deduplicated Destinations automatically deduplicating unchanged chunks — before subsequent runs resume incremental or differential backups across all Destinations.
- **Optional per-Destination retention.** Each Secondary Destination inherits the Job's Retention Policy by default (**Inherit Job retention**). Uncheck it to set an independent simple retention (`Keep Last` / `Keep For`) or Long-Term Retention (LTR) policy for that Destination; pruning runs independently per `(Job, Destination)`.
- **Partial failures, retries, and Verification.** If the Primary Destination fails, Vault still delivers to healthy Secondary Destinations. When at least one Destination succeeds and one or more fail, the Backup Run finishes as a **Partial Backup** (keeping succeeded Restore Points usable), records per-Destination status and errors in **History**, and skips automatic full-Job retries so healthy containers are not stopped again. Automatic retries still fire when every Destination fails. Post-backup and scheduled Verification check all Destinations on the Job, except Proxmox Backup Server.
- **Cancelling a run.** Cancel stops the run at once; nothing is uploaded after it. A Destination keeps a Restore Point only for the items that had fully reached it before the cancel, and the run stays **cancelled**.
- **Restoring from a Secondary copy.** On the **Restore** page, Restore Points display their Destination badge. When a Backup Run produced copies on multiple Destinations, Vault recommends the Primary Destination copy by default and provides a Destination filter so you can explicitly choose and restore from any Secondary copy.
- **Lifecycle.** Removing a Secondary Destination from a Job keeps its existing Restore Points available for recovery; after each completed run they are pruned by the Job's retention policy (see [Retention](#retention)). Deleting a Storage Destination that is only used as a Secondary detaches it from those Jobs with a confirmation notice without disabling them, whereas deleting a Primary Destination keeps the existing Primary guard. Secondary Destinations are not available on Replicated Jobs or Imported History Jobs.

#### Schedule

| Option            | Description                                                                |
| ----------------- | -------------------------------------------------------------------------- |
| **Daily**         | Runs at a specific time each day                                           |
| **Weekly**        | Runs on selected days of the week at a specific time                       |
| **Monthly**       | Runs on a specific day of the month (or First/Last day) at a specific time |
| **Yearly**        | Runs on a specific month and day at a specific time                        |
| **Custom (cron)** | Any valid cron expression for advanced schedules                           |

**"First day" and "Last day" of month:**
You can select _First day of month_ or _Last day of month_ in place of a day number. Vault uses the last day for the specified month (28, 29, 30, or 31).

**Custom (cron):**
Select **Custom** to enter a cron expression. For example, `0 */3 */2 * *` runs every three hours on every second day. The five fields are `minute hour day-of-month month day-of-week`. Vault accepts `*`, `*/step`, `from-to`, and `a,b,c`. Use `L` for the last day of the month. Vault also accepts descriptors such as `@daily` and `@hourly`. For an hourly job, enter `0 * * * *`.

The form validates the expression as you type. The server validates it again when you save. The server rejects expressions it cannot schedule, and ones that match no date, such as 31 February. You can use a custom expression for backups, verification, or replication sync.

**Time format:**
The schedule UI uses your Unraid time format setting (12-hour or 24-hour) automatically.

To create a manual job, select **Manual only**. To start the job, click **Run Now**.

---

### Step 3 — How

Select the backup type. Use _Advanced options_ to change compression, retention, verification, or scripts.

#### Cold VM shutdown

When a Job backs up VMs in **Cold Backup** mode, Vault asks each running VM to shut down and waits. _Advanced options → Cold VM Shutdown_ sets:

| Setting                        | What it does                                                                                                                                                                                                                                                                             |
| ------------------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Graceful shutdown timeout**  | How long Vault waits for the VM to shut down by itself: 30 to 3600 seconds, 300 (5 minutes) by default.                                                                                                                                                                                  |
| **If graceful shutdown fails** | **Force power-off and continue** (default) powers the VM off, backs it up and starts it again. **Abort backup and notify** leaves the VM as it is, backs nothing up for it and fails its item, so the Backup Run is a Partial Backup or a failure and the failure notification says why. |

A forced power-off is never silent: the run log gets a warning, the item's run record notes it, and Notification Channels subscribed to **VM forced off during backup** (`vm.forced_poweroff`) get a warning naming the VM, even when the backup succeeds and whatever the Job's Notify On says. Channels that receive backup failures are subscribed to it on upgrade. A VM that shuts down in time produces no warning.

With **Abort**, Vault sends nothing more to the VM: no second shutdown request and no power-off. The shutdown request it already sent cannot be withdrawn, so the guest may still finish shutting down. Vault keeps watching for as long as the graceful shutdown timeout again (at most 5 minutes) and starts the VM again if it shuts down in that time. A VM that is still running when Vault stops watching may still shut down later; the failure notification says so, and you then start it from the **VMs** tab. Vault never pauses a VM, so it leaves a VM it finds paused (by you, or by the hypervisor after a disk error) paused. If starting the VM again fails, the run log and the failure notification say so.

A Backup Run whose only failures are aborted VM shutdowns is not retried automatically: the abort is the outcome you chose, and a retry would send the guest another shutdown request. Runs with any other failed item are retried as usual.

Cancelling a run never forces a VM off, whichever you choose. Jobs created before this setting keep 300 seconds and **Force power-off**, which is how cold backups always behaved.

#### Backup Types

| Type             | What it backs up                          | Restore speed                                               | Storage use                   |
| ---------------- | ----------------------------------------- | ----------------------------------------------------------- | ----------------------------- |
| **Full**         | Everything, every run                     | Fastest — single archive                                    | Highest — full copy each time |
| **Incremental**  | Changes since the last backup of any type | Uses the full backup and the applicable incremental backups | Lowest                        |
| **Differential** | Changes since the last _full_ backup      | Uses the full backup and one differential backup            | Medium                        |

#### Scheduled full backups

An incremental or differential job can run its own periodic **full** backup, under _Advanced options → Scheduled full backup_. It takes a second schedule, independent of the job's: hourly incrementals with a full every Sunday at 04:00, for example.

An incremental or differential restore uses the applicable backup chain from the last full backup. A periodic full restarts the chain, which keeps restores fast and bounds how much a single damaged archive can cost you. Before this option the only way to get one was a duplicate job that differed solely in backup type.

The option is hidden for **Full** jobs — every run is already a full — and clearing it turns the extra cadence off.

!!! note "Owner and permission changes"

    Incremental and differential backups also record a changed owner or mode, although a `chown` or `chmod` does not change the modification time. On a Classic Destination, Vault stores such a file again in full. A container that sets the same owner at every start adds nothing to its backups. Vault can see an owner change only when the previous backup recorded the owners, which releases up to 2026.12.00 did not.

!!! note "First run of an Incremental or Differential job"

    On the very first run there is no parent backup to attach to, so an **Incremental** or **Differential** job automatically performs a **Full** backup and only later runs capture changes. Choosing Incremental or Differential from the start is the correct workflow — there is no need to run a manual Full first.

For most home server use cases, a weekly **Full** backup with daily **Incremental** runs gives a good balance between storage cost and restore speed.

#### Retention

Retention controls how many restore points are kept before the oldest is deleted. (A _restore point_ is one completed backup you can restore from.) Vault supports two modes. If any Long-Term Retention value is set, LTR is used and the simple settings are ignored.

**Mode 1 — Simple count**

| Field                          | Description                                                                                                                                                                |
| ------------------------------ | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Keep last N restore points** | Vault keeps this many restore points per job. When a new backup completes and the count exceeds the limit, the oldest is pruned — including its backup files from storage. |

Good for "always keep my last 7 backups" type policies.

**Mode 2 — Long-Term Retention (LTR)**

| Field            | Description                                                                          |
| ---------------- | ------------------------------------------------------------------------------------ |
| **Keep latest**  | Number of _most-recent_ restore points kept unconditionally (independent of cadence) |
| **Keep daily**   | Number of distinct _days_ to retain (one restore point per day)                      |
| **Keep weekly**  | Number of distinct _weeks_ (one restore point per week)                              |
| **Keep monthly** | Number of distinct _months_ (one restore point per month)                            |
| **Keep yearly**  | Number of distinct _years_ (one restore point per year)                              |

Long-Term Retention (LTR) can keep restore points for different time intervals. For example, keep points for 7 days, 4 weeks, 6 months, and 3 years. Before you save, the retention preview shows which restore points Vault will remove after the next run that makes a restore point.

If you leave all LTR counters at 0, classic simple retention applies. If any LTR counter is greater than 0, Vault uses LTR for that job and ignores the simple settings (_Keep last N_ and _keep-for-N-days_).

Retention also covers Restore Points a job left on a Destination it no longer backs up to: a former Primary, or a Secondary you removed from the job. After each **completed** run (never a failed, cancelled or partial one), Vault applies the job's retention policy to each such Destination, counting only the points on that Destination. It always keeps the job's newest restore point, any point the policy keeps across all of the job's Destinations, the parents those points need, and points a Restore Drill or another operation is using (they are pruned after a later run). A Destination that has been deleted, is read-only, is unhealthy or cannot be reached is skipped, with a line in the run log; it never fails the run. A Destination set to **Check health only when a backup starts** that is asleep gets an information line instead of a warning, and retention prunes it after a later run. Vault checks again, under the Destination's maintenance lock and before each point it deletes, that the Destination still exists, is unchanged and has not been added back to the job, and stops if it has.

On a [Proxmox Backup Server destination](storage-destinations.md#retention-on-proxmox-backup-server), this policy applies only when you select **Managed by Vault** there. By default, the prune jobs of the server delete old backups, and the retention preview says which kept restore points that concerns.

Set retention based on storage budget and how far back you want to be able to restore:

- 7 daily backups → simple count = 7
- A weekly full + 6 daily incrementals → simple count = 7, two jobs (one weekly full, one daily incremental)
- Year of history without storage bloat → LTR with `keep_daily=7`, `keep_weekly=4`, `keep_monthly=12`, `keep_yearly=3`

---

### Step 4 — Name & review

| Field    | Description                                                                     |
| -------- | ------------------------------------------------------------------------------- |
| **Name** | A unique name for this job. Shown on the Dashboard, History, and Restore pages. |

Examine the job summary. Click **Create Job**.

---

## Running a Job Manually

To start a backup immediately:

1. Go to **Jobs**
2. Click the **Run Now** button on the job card (play icon)

Vault sends progress updates through WebSocket. The run appears in **History** when complete.

---

## Monitoring Progress

While a job is running:

- The Dashboard shows a live progress indicator
- The **History** page lists the run with status "Running"
- The **Logs** page shows per-item progress entries including container name, backup type, storage destination, and elapsed time

### Dead Man's Switch

Notifications cannot tell you that Vault itself has stopped. A **Dead Man's Switch** can: Vault checks in with an external monitor, and the monitor alerts you when check-ins stop or report a problem.

1. Create a check in [Healthchecks.io](https://healthchecks.io) (hosted or self-hosted), or a **Push** monitor in Uptime Kuma, and copy its URL. Any other monitor that accepts a plain GET works in **Generic URL** mode.
2. Open **Settings → Notifications → Global Dead Man's Switch**, paste the URL and turn the switch on. Vault suggests the mode from the URL; change it if it guessed wrong.
3. Pick the **Check-in interval** (15 minutes by default) and set the monitor's period to match, with some grace.
4. Select **Send Test Ping**. Vault shows the HTTP status and how long the monitor took to answer.

The Global switch checks in about 30 seconds after Vault starts, then on every interval. It reports unhealthy when a scheduled Job is overdue, an unacknowledged failed run has no retry left, a Destination a Job uses is failing, or a critical Anomaly is unacknowledged. Disabled and manual-only Jobs, Imported History, warning Anomalies and failed Restore Drills (`restore_drill_failed` Anomalies) never count; Restore Drill alerts report those. Two options change the policy:

- **Treat Partial Backups as unhealthy**: count a Job whose newest run was a Partial Backup.
- **Withhold ping instead of sending explicit fail**: when backups are unhealthy, Vault skips the check-in instead of reporting a failure, so the monitor alerts when its grace period runs out rather than at once. Generic URL mode always works this way.

To watch one Job on its own, open the Job Editor, expand **Dead Man's Switch**, enter the Job's own monitor URL and select **Save Dead Man's Switch**. Vault sends `/start` when a Backup Run begins (Healthchecks.io only), healthy when it succeeds, and fail on a Partial Backup or once every retry has failed. A run the stall watchdog stops counts as a failure, and so does a retry that is skipped because the Destination is unavailable and has no retry left after it. Turn on **Treat Partial Backup as healthy** to report Partial Backups as success.

Vault sends nothing when a first scheduled run is skipped or when you cancel a run. **If you cancel a run after it has started, Healthchecks.io has already received `/start`, so it alerts when the check's grace time runs out** (any monitor that tracks a start signal does the same). The next successful run clears the alert.

Push URLs contain the monitor's token, so Vault stores them encrypted and never shows them again. Check-ins carry only Job names and counts: never paths, settings or credentials. When a check-in can't be delivered, Settings shows **Delivery Error** and the Activity Log records a warning at most once an hour.

---

## Cancelling a Running Job

To stop an in-progress backup:

1. Go to **Jobs** (or the Dashboard's **Backup in progress** tile)
2. Click the **Cancel** button on the running job

Vault signals cancellation through the entire pipeline — file I/O, directory traversal, and engine handlers all check for cancellation and stop gracefully. The job is marked as "cancelled" in History.

Cancel also works on a job that is **queued** behind another run (for example after clicking Run Now while a scheduled backup is active) — the queued run is removed before it starts. Deleting a job that is currently running cancels the run first.

Jobs also have an automatic safeguard:

- **2-hour stall detection** — a job with no progress for 2 hours is cancelled (with a warning at 30 minutes). There is no overall time limit: a backup that is still transferring data has no total time limit.

---

## Acknowledging Reviewed Runs

1. On the Dashboard, click the **Review** link for the warning to open filtered History.
2. Review the original run outcome and details.
3. If necessary, enter a reason.
4. For one run, click **Acknowledge**. For multiple runs, select the runs. Then click **Acknowledge selected**.

**Select all needing review** includes all matching runs in the loaded history, including runs on later pages.

History keeps the original result, logs, and acknowledgement details. Clear **Needs review** to see runs you already acknowledged. Acknowledged runs stop contributing to outstanding Dashboard warnings. Historical success rates still include their original outcomes. Acknowledgement is available on the primary Vault instance.

---

## Deleting a Job

To delete a job:

1. Go to **Jobs**
2. Click the **...** menu → **Delete**
3. Select **Keep backup files** or **Delete backup files**.

Deleting backup files removes the archives from the storage destination. Keeping them leaves the files in place — useful if you plan to import them into a new job later.

---

## Deleting Individual Restore Points

To delete a specific backup without touching the job or other restore points:

1. Go to **Restore** in the left sidebar
2. Select the job
3. Find the restore point and click the **trash icon**
4. Confirm the deletion

This removes both the backup files from storage and the restore point record from the database.

---

## Review a Restore Request

A Restore Request covers one whole folder, Docker container, or VM from one Restore Point. When an assistant gives you a review link, open it while signed in to Unraid. You can also find the request under **Restore** → **Pending Restore Requests**.

Check the selected Backup Item, Restore Point, Backup Chain, destination and write effects. Enter the Backup Passphrase in Vault if the review asks for it. Select **Approve and run** to start the reviewed operation. If the Runner is busy, retry approval when it becomes available. Follow the linked Restore Run in the request or in **History**.

Use the manual Restore wizard for a container that needs **Container approvals**, for a plugin or ZFS dataset, or to restore selected files. See the [MCP migration guide](../mcp.md#migrate-restore_item-clients) for updates to existing assistant clients.

### VM Restore Requests

A VM Restore Request shows the disks and NVRAM Vault will write and the domain definition Vault will create. The required chain starts at the VM's recorded full backup. Each required disk layer must be available before Vault stops or removes an existing domain. An alternate directory changes the disk and NVRAM paths for the same VM identity.

Vault checks the reviewed source and destination effects before execution. Libvirt actions and disk writes occur separately and can leave a partially restored VM if they fail or are interrupted. History shows whether Vault started the VM and which configured readiness checks ran. Application health stays unchecked.

## Stop an approved Restore Run

Open the Restore Request on the signed-in Unraid Vault page. While the run is active, select **Stop Restore Run** and confirm the run ID and restore location. Stopping can leave the restore location partly restored. Check the recorded outcome in the request. If the restore finishes before it can stop, Vault shows the outcome of that restore.

## Restoring Across Backup Jobs

The Restore wizard supports selecting items that belong to different backup jobs (for example, restoring containers from an appdata job together with a VM from a virtualisation job):

1. **Step 1 (Select Items):** Select any combination of backed-up items across different jobs.
2. **Step 2 (Choose Versions):** The timeline aggregates restore points from each backup job covering your selected items:
   - Each restore point indicates its source job name and a coverage label (such as _"Contains 2 of 3 selected items"_ or _"Contains all 3 selected items"_).
   - If an item is missing, Vault shows the reason. The item can be absent from the job or from that backup.
   - Some older restore points have no item manifest. Vault shows _"Item list not recorded for this backup"_ and lets you select items from that job.
   - Select one restore point for each source job. The summary shows the version of each selected item and identifies items without a restore point.
   - If an item has no restore point, remove it from the selection or return to the item selector.
3. **Step 3 (Restore Options & Pre-Flight):**
   - Examine each source job separately. Each job has its own destination overrides, passphrase, clean destination option, and file selection.
   - Vault runs preflight checks for each restore unit before it starts. For staged restores, it estimates space on the configured staging override, an eligible cache pool, or system temp and names the path it probed.
   - The preflight checks only read from the Destination, so you can restore from read-only storage.
   - The **Docker networks** check warns you if a selected container needs a network that this server does not have. Vault does not back up or create Docker networks, so create the network before the restore. Without it, Vault restores the container and its data, but the container cannot start. If the container was running at backup time, the restore ends with an error.
   - The estimate uses the recorded sizes of the selected Backup Items when available. If any size is missing, Vault labels the estimate as the whole backup size. Incremental and differential estimates exclude earlier Backup Chain steps.
   - Vault checks an explicit filesystem destination separately and names the existing parent it probed if the path is missing. When staging and the destination share one filesystem, the estimate includes all restored data plus any copies that use staging. Original-location targets, including VM disk and NVRAM paths resolved from the saved domain XML at restore time, remain unchecked.
   - Low-space warnings are advisory. Vault identifies when archived data may expand beyond the recorded sizes and leaves capacity unconfirmed in that case.
   - Vault restores the jobs in sequence. Vault shows progress and logs for each job.
   - Two container approvals are off by default. Vault stops and lists the requested host permissions if an imported or replicated backup requests privileged mode, host networking, devices, or host paths. Select _Allow host-level access_ to give those permissions.
   - If Vault cannot get the image by digest for a deduplicated or digest-only backup, you can select _Use the image's current tag_. Otherwise Vault uses the image from the backup. If Vault changes the tag and the restore fails, it puts the previous image tag back. After a restore, Unraid reports updates for the image in the restored container.

<!-- prettier-ignore -->
!!! note
    This wizard flow restores regular backup items. To recover the Vault configuration, database, or plugin state after a system failure, see [Disaster Recovery](disaster-recovery.md#recovering-with-the-wizard).

---

## Managing Stale Items

Vault shows **"Not found"** in the job if it cannot find a container, VM, ZFS dataset, or folder. To remove the item from the job, click **remove** next to it. The folder picker checks each custom path with `GET /api/v1/path-exists`.

---

## Verification

Vault calculates a SHA-256 digest for each item during upload. Vault stores the digest with the restore point.

- **Per-run verification.** If **Verify backups after writing** is on (the default), Vault reads each item from storage after the backup. It calculates the digest again. For classic Digest-Only Container Backups, verification also validates `image_ref.json` (JSON structure and canonical `sha256:` digest syntax) strictly offline without contacting registries. A mismatch or invalid descriptor causes the run to fail.
- **On-demand verification.** To verify a restore point, click _Verify_ on the Restore page. Vault records the result in `verify_runs` and in the restore point's verification history. The result includes byte counts and errors for each item.

The two procedures use the same code.

### Scheduled verification and backup contention

Use _Verify schedule_ to set a cron schedule for verification. **Quick** verification checks that each item exists and has the correct size. **Deep** verification reads each item and calculates its digest again.

Vault postpones scheduled deep verification if a backup runs on the same storage destination. The activity log records this decision (`Deep verify for "<job>" deferred: a backup is running on the same storage destination`). Vault tries again at the next scheduled time. Quick verification can run during a backup. Vault does not postpone on-demand verification.

---

## Encryption

Set a Backup Passphrase under **Settings** → **Security** → **Encryption**. In the job, select **Age Encryption** in **Encryption**. For a classic backup, Vault encrypts the archives before it uploads them. Use the Backup Passphrase to restore a classic backup with age encryption. This procedure applies to all storage types except Proxmox Backup Server, which [encrypts with a keyfile](storage-destinations.md#encryption-on-proxmox-backup-server).

The encryption status is shown on the Dashboard's 3-2-1 compliance widget, and on each restore point's chain-health badge (along with details on the referenced full backup for chained restores).

---

## Deduplication

Deduplication keeps one copy of each unique chunk. See [How Backup Works](../how-backup-works.md#deduplication).

If _Dedup_ is on for a destination, Vault uses Keyed-FastCDC to divide backups into chunks. The minimum, average, and maximum sizes are 256 KiB, 1 MiB, and 4 MiB. Vault stores the repository in `<dest>/_vault/packs/` and `<dest>/_vault/index/`.

Each destination uses a 32-byte secret to set the chunk boundaries. This prevents the fingerprinting attack in Truong et al. 2025. An observer without the secret cannot calculate the boundaries from public data.

Operational notes:

- Each backup writes a per-item manifest into the dedup repo. The `manifest_id` (or `item_manifests` map for multi-item jobs) is stored on the restore point so restores can resolve chunks.
- Symbolic links are backed up as links and are not followed. The restore file picker marks them **Symbolic link**, and you can select them like files. A restore leaves out a link whose relative target leads outside the item; links with an absolute target are restored as they were. This also applies to classic backups. The restore still succeeds, with one warning per item in History and the Activity log that gives the number of links left out and the first few names. Restore Points from Vault 2026.12.00 and earlier have no links; run a new backup to capture them.
- The Storage card shows live dedup stats (chunks, packs, logical/physical bytes, dedup ratio).
- `vault dedup gc --dest <id>` and `POST /api/v1/storage/{id}/gc` start garbage collection. Vault reads the manifest of each live restore point and marks its chunks. Vault deletes packs with no marked chunks. If compaction is on, Vault can move the marked chunks to new packs. It deletes the old pack only after it moves all marked chunks. If Vault cannot read a manifest or its metadata, it stops before it deletes data. Repair or delete the affected restore point before you retry. If the Vault service runs, use the API or the Storage page.
- `vault dedup repair --dest <id>` rebuilds the SQLite index for chunks and packs from the `*.idx` files on storage. Use this command if the local database is lost or damaged and the destination is available. Stop Vault before you run the command.
- Vault can use destinations with and without deduplication. Set the option when you add a destination. You cannot change the option later.

On **Storage**, click **Import** on the destination. Click **Scan** in **Import Backups**. The `manifest.json` files contain deduplication manifest IDs for each item. Vault uses AES-256-GCM for manifests on deduplicated destinations. Vault uses age for manifests from jobs with age encryption. If Vault finds a manifest it cannot open, enter the Backup Passphrase to import the metadata.

The scan also lists each backup that it found but cannot import, with the reason. For example, a newer Vault made the backup, or Vault cannot read its `manifest.json`. A folder without a `manifest.json` is not a backup, so the scan does not list it.

If Vault cannot import some backups, the dialog stays open and lists each one with the reason. Only those backups stay selected. Correct the passphrase or the storage, then import again. You do not need to scan again.

Incremental and differential backups from Vault 2026.12.00 and earlier do not name the backup they depend on. Vault finds it from the dates of the other backups in the Job folder. If that backup is not imported, or if Vault cannot read a backup that could be the one, Vault does not guess: you cannot restore the dependent backup until you import the missing one. The Vault log names the backup. To repair a Backup Chain that an earlier import left incomplete, import its backups again. Vault cannot detect a backup that was deleted from the middle of such a chain.

---

## Job Queue & Queue Management

The runner uses a mutex to do one backup or restore at a time. If Vault receives another backup or restore request during an active operation, it puts the request in the queue in memory.

- **History** shows the **Active & Queued Operations** card. It lists the job name, the queue time, and the status (`Queued` or `Running`). It also lists the operation type (`Backup`, `Restore`, or `Cleanup`). Vault sends updates over WebSocket.
- To cancel a backup or restore before it starts, click **Cancel** on **History**. Confirm the cancellation.
- You cannot cancel background storage deletion or remote orphan cleanup from the queue. These operations continue until they finish.

---

## Next steps

- Point your job at the right target: [Storage Destinations](storage-destinations.md)
- Let Vault warn you when backups drift from normal: [Anomaly Detection](anomaly-detection.md)
- Make sure you can recover if the server dies: [Disaster Recovery](disaster-recovery.md)

## Restore locations

Vault runs as root and treats paths read from a backup as untrusted, so restores
only write to these locations:

| Restore                   | Allowed locations                                                                                                                                |
| ------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------ |
| Custom location           | Under `/mnt`, a temp directory, or `/boot/config/plugins/<name>`                                                                                 |
| Container volume in place | Under `/mnt`, `/var/lib/docker/volumes/<name>/_data`, `/boot/config/plugins/<name>`, or a bind the same-named container on this host already has |
| VM disk in place          | Under `/mnt` or `/var/lib/libvirt/images`                                                                                                        |
| VM NVRAM in place         | `/etc/libvirt/qemu/nvram`, `/var/lib/libvirt/qemu/nvram`, or under `/mnt`                                                                        |
| Folder in place           | The job's own path, which can be anywhere except protected system trees such as `/etc`, `/usr` and `/var/lib`                                    |

If a restore is refused, pick a custom location under `/mnt` and move the data
afterwards. A custom location for a VM must be under `/mnt` or a temp directory. A
symlink that leads outside these locations is refused too.
