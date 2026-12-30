# Vault

Vault protects Unraid workloads and manages their backup, replication and recovery. These terms distinguish saved policy, execution and recoverable data.

## Backup configuration

**Job**:
A saved backup policy that selects items, a Primary Destination, optional Secondary Destinations, a schedule and backup options.
_Avoid_: backup run, task

**Job Item**:
A source selection saved in a Job, which may resolve to one or more Backup Items when the Job runs.
_Avoid_: backup item when referring to saved selection

**Backup Item**:
An individual source selected for execution, such as a container, virtual machine, folder, dataset or plugin.
_Avoid_: job item when referring to resolved execution

**Container Group**:
A named set of container Job Items within a Job that stop, back up, and start together as a coordinated unit.
_Avoid_: stack, batch when referring to a subset of a Job's containers

**Container Order**:
The order a Job stops and restarts its containers: the Unraid Docker-tab order, or the Job's own item order. Containers stop in the reverse of their start order.
_Avoid_: priority, boot order when referring to a Job's container sequence

**Stop Unit**:
The containers a Backup Run stops and restarts together: one container in per-item mode, a Container Group, or every container of a Job that stops all containers. A Stop Unit restarts once its data is captured, before delivery to its Destinations, except when a Job's only Destination is Deduplicated: then its data streams into that Destination while it is stopped.
_Avoid_: batch, stop window

**Coordinate stop/start only**:
A grouped container that Vault stops and starts with its Container Group but does not back up (`skip_backup`).
_Avoid_: stop-only, skip when referring to a group member left out of the backup

**Auto-update (post-backup)**:
Opt-in replacement of a container with one on a newer image of the same tag, done after the container's complete backup in the same Backup Run and rolled back to the previous image if the new container fails its health check. A rollback restores the image, not the appdata; the run's Restore Point restores the data.
_Avoid_: upgrade, Watchtower when referring to Vault's own update

**Autostart Delay**:
The wait Unraid applies after starting a container before starting the next, set per container on the Docker tab; Vault applies it when it restarts containers it stopped.
_Avoid_: start delay, sleep

**Cold VM Shutdown Policy**:
A Job's **Graceful shutdown timeout** (30–3600 seconds, default 300) and **If graceful shutdown fails** choice for cold VM backups: **Force power-off** powers a VM that did not shut down in time off and continues, with a warning and a `vm.forced_poweroff` notification; **Abort** fails that VM's item without powering it off or backing anything up, and starts it again if it finishes shutting down while Vault keeps watching. Cancelling a run never forces a power-off.
_Avoid_: kill VM, hard stop timeout

**Destination**:
A configured storage location where Vault keeps backup data.
_Avoid_: target, repository when referring to the configured location

**Destination Intake**:
The one place that checks and saves a change to a Destination, whichever interface asks for it.
_Avoid_: storage handler, destination service

**Primary Destination**:
The required main Destination assigned to a Job that anchors its backup policy and default restore lookup.
_Avoid_: main target, default repo

**Secondary Destination**:
An optional additional Destination attached to a Job that receives a fan-out copy of each Backup Run, with optional independent Retention Policy.
_Avoid_: mirror, replica, replication target

## Execution and recovery data

**Job Run**:
The record of an operation for a Job. The type identifies a Backup Run or a Restore Run.
_Avoid_: job, backup when referring to either kind

**Backup Run**:
An execution that attempts to protect selected Backup Items and records its outcome.
_Avoid_: restore run

**Restore Run**:
A recorded execution that attempts to recover backed-up data to a selected location.
_Avoid_: backup run

**Destination Outcome**:
The result of a Backup Run for one of its Destinations: whether that Destination received a usable Restore Point. A Backup Run's outcome is derived from its Destination Outcomes.
_Avoid_: destination status, target result

**Partial Backup**:
A backup outcome in which some requested data was not protected, even though usable recovery data may exist.
_Avoid_: success, complete backup

**Database Dump**:
A consistent, engine-specific export or snapshot of a workload database captured during a Backup Run alongside or in place of raw files.
_Avoid_: database backup, raw file copy

**Database Dump Metadata**:
The companion record (`database.meta.json`, or `__dbdump_meta__` on a Deduplicated Destination) stored beside each Database Dump, naming its kind, uncompressed size, validation result and whether it holds an oplog.
_Avoid_: dump manifest, dump header

**SQLite Online Backup**:
The Database Dump of SQLite databases inside a container's volumes or a folder item: a host-side copy taken with SQLite's online backup, verified with `integrity_check` or `quick_check`, and archived in place of the live database file and its `-wal`, `-shm` and `-journal` files.
_Avoid_: SQLite dump, raw SQLite copy

**Pre-Stop Dump Hook**:
The container engine step that captures a running container's Database Dump before the container is stopped, callable on its own by pipelines that stop containers themselves.
_Avoid_: pre-script, dump step

**Flash Drive Backup**:
A Backup Run output capturing the Unraid boot device (also called Boot Device in newer Unraid releases) — either the full bootable filesystem or server configuration only — with volatile system and Vault shadow files excluded.
_Avoid_: USB Database Shadow, Configuration Snapshot, Database Backup

**Flash Drive Scope**:
The part of the boot device a Flash Drive Backup captures: the whole drive (`full`, `/boot`) or the server configuration only (`config`, `/boot/config`).
_Avoid_: flash mode, backup type

**Guided Flash Restore Checklist**:
The steps the Restore wizard shows before a restored or rebuilt flash drive starts the array: check stale `config/super.dat` disk assignments on the Main tab, keep the Array Start Safeguard on, and transfer the licence key with Tools → Registration → Replace key.
_Avoid_: flash restore wizard, recovery checklist

**Array Start Safeguard**:
Setting `startArray="no"` in `config/disk.cfg` in a downloaded or extracted Flash Drive Backup, so the array waits for the operator after the first boot; the Restore Point itself is never changed.
_Avoid_: autostart lock, disable autostart

**USB Database Shadow**:
A copy of Vault's own database kept on the boot device for recovery when the pool is lost; it holds Vault's state only, never the rest of the flash drive.
_Avoid_: USB flash backup, Flash Drive Backup

**Restore Point**:
A recorded recovery point for backed-up data, including points from partial backups, imports and replication.
_Avoid_: successful run, snapshot when referring to all backup types

**Backup Chain**:
A full backup and the later backups that depend on it for recovery.
_Avoid_: independent restore points

**Full Backup**:
A backup that establishes a complete recovery baseline for its selected data.
_Avoid_: incremental backup

**Incremental Backup**:
A backup of changes since the preceding backup in its chain.
_Avoid_: differential backup

**Differential Backup**:
A backup of changes since the full backup in its chain.
_Avoid_: incremental backup

**Digest-Only Container Backup**:
A classic Docker container backup that omits the saved image archive and records the running container's immutable repository digest so restore pins or pulls that exact image instead.
_Avoid_: skip image, imageless backup, pull-on-restore

**Stale Item**:
A Job Item whose source is confirmed missing and is skipped until it reappears or its selection is removed.
_Avoid_: unprotected item

## Storage and protection

**Deduplicated Destination**:
A Destination whose backups can share stored content across Jobs.
_Avoid_: one repository per job

**PBS Destination**:
A Destination backed by a Proxmox Backup Server datastore and optional namespace that stores each Backup Run as a self-contained snapshot with server-managed deduplication and garbage collection.
_Avoid_: PBS repository, PBS target, Proxmox storage

**Unavailable Restore Point**:
A Restore Point on a PBS Destination whose snapshot Proxmox Backup Server did not show the last time Vault looked, without proof that the snapshot was deleted. Vault keeps it, but does not count it as a backup.
_Avoid_: missing backup, orphaned point

**Retention mode**:
The setting of a PBS Destination that says who deletes old snapshots: **PBS-managed** (prune jobs on the server, the default) or **Vault-managed** (the Retention Policy of each Job).
_Avoid_: prune mode

**PBS Backup Group**:
The Proxmox Backup Server snapshot group that holds all snapshots of one Job from one Vault server on a PBS Destination.
_Avoid_: backup chain, job folder

**PBS Keyfile**:
The Proxmox Backup Server encryption key that the operator imports into a PBS Destination, and that encrypts everything Vault stores there.
_Avoid_: Backup Passphrase, Server Key, PBS password

**Staging Area**:
Temporary local space used while preparing, transferring or restoring backup data.
_Avoid_: destination

**Snapshot-and-Resume**:
A container backup strategy that briefly stops a running container, creates a read-only filesystem snapshot of its storage, resumes the container immediately, and archives from the snapshot before destroying it.
_Avoid_: snapshot when referring to a Restore Point or Configuration Snapshot

**Retention Policy**:
The rules determining which recovery history Vault keeps.
_Avoid_: garbage collection

**Garbage Collection**:
Reclamation of stored deduplicated data that retained backups no longer reference.
_Avoid_: retention policy

**Verification**:
A check of backup integrity or readability. A separate test is necessary to make sure that a restored application operates correctly.
_Avoid_: restore test, application health check

**Restore Drill**:
An automated, isolated recovery test that extracts backed-up data into a temporary environment and validates that it can be restored and loaded cleanly without touching production workloads.
_Avoid_: verification, restore run, production restore

**Drill Container**:
The throwaway, network-less container a Restore Drill starts from a backup's recorded image to replay a PostgreSQL, MySQL, MariaDB, MongoDB, Redis or Valkey Database Dump. It is labelled `vault.restore_drill=true` and always removed.
_Avoid_: test container, sandbox, restored container

**Drill Target**:
An existing container the operator designated, with an explicit confirmation, for Restore Drills to replay a Database Dump into instead of a Drill Container (`drill_target`). Every drill replaces its data, runs it with no network attached and then restores its networks and run state. A Drill Target is never a Job item.
_Avoid_: designated drill container, target container, sandbox

**Drill Image**:
The local image a Drill Container is created from: the image the backup recorded, or a custom image chosen for one container item (`drill_image`). A custom Drill Image must already be on the server and be an image of the dump's database; Vault never downloads one.
_Avoid_: drill template, test image

**Drill Schedule**:
A Job's optional cron schedule for Restore Drills of its latest Restore Point. Empty means manual drills only. A scheduled drill is jittered, waits while a Backup Run or Restore Run uses the same Destination, and never runs on a read-only replica.
_Avoid_: verify schedule, drill cron

**Proven Restorable**:
A Backup Item every database of which, as the backup recorded them, passed a Restore Drill. It is stated as of the Restore Point the drill tested, not the time of the drill.
_Avoid_: verified, healthy

**Protected Item**:
A discovered item with recorded backup data in a retained Restore Point.
_Avoid_: configured item

**Pending Item**:
An item selected by a Job without recorded protection in a retained Restore Point.
_Avoid_: protected item

**Unprotected Item**:
A discovered, non-ignored item with no record of protection. The recovery summary includes Pending Items. The Dashboard uses this label only for items outside the protected, pending, and ignored groups.
_Avoid_: assuming every view reports the same count

**Ignored Item**:
A container or VM explicitly excluded by the operator from backup protection tracking and automatic container inclusion. The Ignored Item persists after its container or VM is removed; Settings lists it as not found on this server, and protection counts on the Dashboard and Disaster Recovery leave it out and name the difference.
_Avoid_: excluded path, stale item, unprotected item

**Offsite Copy**:
A retained Restore Point on a Destination that counts as offsite, so it would survive losing this server. Local paths default to on site and network backends to offsite; the operator can override either per Destination.
_Avoid_: remote copy, replication

**No Offsite Copy warning**:
An installation-wide warning raised when retained Restore Points exist but none is an Offsite Copy, unless the operator has acknowledged an external offsite copy or the instance is a read-only replica.
_Avoid_: 3-2-1 rule, per-run alert

**Setup Readiness Checklist**:
A guided list of steps towards a trustworthy setup (first clean Backup Run, Offsite Copy, alerts, protected Server Key, exported Disaster Recovery Kit) that Vault ticks off from recorded state. It collapses for good once every step has been complete or the operator hides it; later regressions are reported by the dedicated warnings.
_Avoid_: onboarding wizard, Recovery Readiness (the Disaster Recovery protection score)

**Anomaly**:
A recorded condition requiring attention in backup operations or protection coverage.
_Avoid_: repair, failed run

**Notification Channel**:
A configured outbound alerting destination that receives Vault operational events such as backup, restore, anomaly, or drill notifications.
_Avoid_: webhook when referring to all channel types, alert rule

**Generic Webhook**:
A Notification Channel provider that POSTs a versioned JSON envelope (`schema_version: 1`) for each Notification Event to an operator-chosen URL, optionally with an Authorization header and an `X-Vault-Signature-256` HMAC signature.
_Avoid_: webhook when referring to Discord or Slack webhooks

**Notification Event**:
A registered kind of alert, such as `backup.failure`, `restore.success` or `anomaly`, that a Notification Channel subscribes to. Backup events also need the Job's Notify On to allow them.
_Avoid_: notification type, trigger

**Dead Man's Switch**:
An external push heartbeat monitor that Vault pings on a schedule or after a Backup Run so silence or an explicit failure signal alerts the operator when Vault itself stops running. The **Global** switch checks in on a fixed interval with the installation's backup health; a **per-Job** switch checks in after each Backup Run of one Job. Modes: Healthchecks.io, Uptime Kuma and Generic URL.
_Avoid_: pull health check, notification channel

**Check-in**:
One ping a Dead Man's Switch sends to its monitor: healthy, fail, or (Healthchecks.io, per-Job) start. An unhealthy check-in is withheld instead when the operator asks, or always in Generic URL mode, so the monitor alerts when its grace period runs out.
_Avoid_: heartbeat when referring to one ping, notification

**Test Ping**:
A healthy check-in sent on demand from Settings or the Job Editor to prove a Dead Man's Switch reaches its monitor. It reports the HTTP status and latency and does not change the switch's Last ping status.
_Avoid_: test notification

## Replication and recovery

**Import**:
Adoption of existing backup data into Vault recovery records.
_Avoid_: backup run

**Replication Source**:
A configured peer from which Vault pulls backup data.
_Avoid_: destination

**Replicated Job**:
A source-owned Job representing backups copied from a Replication Source.
_Avoid_: locally scheduled job

**Replica**:
A copy of backup data maintained from a Replication Source.

**Restore**:
Recovery of backed-up workload data from a Restore Point.
_Avoid_: disaster recovery when referring to a single recovery operation

**Restore Request**:
A proposed Restore that specifies the Restore Point, Backup Item, restore location, and what happens to existing data at that location.
_Avoid_: restore run, job

**Restore Approval**:
An operator's authorization for the exact Restore described by a Restore Request.
_Avoid_: assistant confirmation

**Disaster Recovery**:
The broader recovery of Vault configuration and protected workloads after loss of a server or its state.
_Avoid_: restore when referring to the complete recovery process

**Disaster Recovery Kit**:
An exportable offline recovery bundle containing Vault's recovery guide and inventory manifest, with zero destination credentials and optional local-only Server Key inclusion, used to rebuild access after host loss.
_Avoid_: Configuration Snapshot, Flash Drive Backup

**Configuration Snapshot**:
A persisted copy of Vault state used to recover its working configuration.
_Avoid_: workload backup

**Database Backup**:
A recoverable copy of the Vault database stored with backup data.
_Avoid_: restore point for workload data

**Migration Session**:
A persisted workflow that discovers AppData Backup configuration or archives, imports selected backup history, and maps discovered items into a new or existing Vault Job.
_Avoid_: import, job run

**Imported History Job**:
A disabled, read-only Job that groups imported AppData Backup Restore Points without defining future backup work.
_Avoid_: legacy history job, production job, protected item

## Secrets and access

**Server Key**:
The secret owned by a Vault installation that protects its stored secrets and unlocks locally sealed backup keys.
_Avoid_: API key, backup passphrase

**Backup Passphrase**:
A user-held secret used for backup encryption or recovery access where supported by the backup format.
_Avoid_: server key, API key

**API Key**:
A credential authorizing remote access to Vault.
_Avoid_: server key, backup passphrase

**AI Agent Key**:
A named credential that lets one AI agent connect to Vault and inspect backup and recovery information. An operator can revoke it independently. A separate permission lets the agent submit and follow its own Restore Requests and withdraw them while pending. The API and the database keep the earlier name, `assistant-keys`.
_Avoid_: Assistant Key, API Key, Server Key

**Credentials Locked**:
The condition in which saved credentials cannot be opened with the available Server Key.
_Avoid_: missing credentials, invalid remote password
