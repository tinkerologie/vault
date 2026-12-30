# API Reference

Base URL: `http://<host>:24085/api/v1`

Use the Vault REST API to manage backups, storage destinations, and settings. Use WebSocket events to receive progress updates.

## Transport

To serve HTTPS, start the daemon with both `--tls-cert` and `--tls-key`. If you set only one option, the daemon does not start. If you set neither option, the daemon serves HTTP.

On a non-loopback address, anyone who can read HTTP traffic can read the API key and data. The daemon logs a warning at startup. Use HTTP only on a network you trust.

## Authentication

Open Vault from the Unraid web UI to use the plugin proxy. The proxy connects from the Vault server without a Vault API key.

For a remote connection, send `X-API-Key: <your-api-key>`. This applies to replication servers and [Home Assistant](https://github.com/tinkerologie/ha-vault).

The access rules apply to every API route, including `/health`.

| Caller                                                                    | Access                                                                                          |
| ------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------- |
| The Vault host: the Unraid plugin proxy, the CLI, `curl` or an SSH tunnel | No key needed                                                                                   |
| Anyone else, including an MCP bridge or script on another machine         | Send the API key. Vault returns `401` until a key exists                                        |
| A web page on another origin, on any method and from any address          | Vault returns `403` for origins outside the allowlist. Send the API key from a permitted origin |

Send an [AI Agent Key](mcp.md#ai-agent-keys) in the same header to read the recovery catalog and Backup Item evidence. The key limits access on remote connections, loopback connections and SSH tunnels. Vault checks an AI Agent Key before granting access based on the connection address. Vault returns `401` for an invalid or revoked key and `403` for operations outside its permissions. Connect directly to the daemon. The Unraid plugin proxy refuses AI Agent Key headers.

A local request must come from an address on the Vault host. Its `Host` header must contain an IP address, `localhost`, or the Vault host name. A domain that points to `127.0.0.1` does not get local access. This prevents DNS rebinding. A request that a [reverse proxy](mcp.md#custom-connector-public-https-endpoint) passed on is not local.

To make a key, open **Settings** → **Security** → **API Access** in Vault through the Unraid web UI. Generate the key. Copy the key to the client. On a headless server or Docker replica, use the CLI.

```bash
vault api-key generate                           # on the host; prints only the key
docker exec vault-replica vault api-key generate # a Docker replica
```

`vault api-key` also has `show`, `rotate`, `revoke`, and `status` commands. These commands connect to the daemon on this host. They use the address in `vault.cfg` unless you set `--addr ip:port`. If the daemon uses TLS, specify its certificate with `--tls-cert <file>`.

**Local-only routes:** these answer `403` to anything but the Vault host, even with a valid key: `/settings/api-key/key`, `/settings/api-key/generate`, `/settings/api-key/rotate`, `DELETE /settings/api-key`, `/settings/encryption/passphrase`, `/settings/server-key`, `POST /settings/server-key/acknowledge`, `POST /recovery/kit` when it asks for `vault.key`, creating, changing or revoking an AI Agent Key, reviewing or approving a Restore Request, `POST /restore-runs/{runID}/stop`, and approving an in-place AppData Backup restore.

**Failed attempts:** key checks are rate limited per address and in total, and answer `429` past the limit. A client using the correct key is not affected once it has authenticated.

**Browser origins.** The cross-origin allowlist is empty by default. To permit a page on another origin, add the exact origin. Repeat `--allowed-origin https://ha.example:8123` on `vault daemon` or `vault replica` for each origin. You can also set a comma-separated `ALLOWED_ORIGINS` in the `vault.cfg` next to the database. Restart the daemon after the change. Vault rejects wildcards. The list also controls CORS, Private Network Access preflights, and WebSocket origins.

**Remote browser.** When you open the daemon port from another machine, enter the API key. The browser keeps it for that tab. The UI uses polling for progress, anomalies, and mounts because the browser cannot send the key over WebSocket.

A same-origin page on the Vault host can connect without an API key. An SSH tunnel can give the page local access. Use the command for the address on which Vault listens.

- LAN address: `ssh -L 24085:<server-ip>:24085 root@<server-ip>`
- Loopback address: `ssh -L 24085:127.0.0.1:24085 root@<server-ip>`

Then open `http://127.0.0.1:24085`. Use the Unraid web UI, an SSH tunnel, or the local CLI to manage the API key.

## Core

| Method | Endpoint             | Description                                                                                                                                                                             |
| ------ | -------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| GET    | `/health`            | Get status, `version`, `commit`, `build_date`, mode, and `startup` diagnostics. Use local access or send the API key. For an anonymous health check, use `GET /ping` at the server root |
| GET    | `/health/summary`    | Dashboard health metrics across every job, including `recent_partial`, `recent_skipped`, `recent_cancelled`, `stale_jobs` and per-item protection                                       |
| GET    | `/ws`                | WebSocket event stream                                                                                                                                                                  |
| GET    | `/runner/status`     | Current backup or restore state, queued jobs, and [progress](#progress)                                                                                                                 |
| POST   | `/queue/{id}/cancel` | Remove a queued run by its queue `id`                                                                                                                                                   |
| GET    | `/release/changelog` | Embedded `CHANGELOG.md` parsed into version blocks (drives About modal)                                                                                                                 |
| GET    | `/release/latest`    | Latest GitHub release metadata (used by the About card update badge)                                                                                                                    |

The `recent_*` counts and `success_rate` include acknowledged backup runs. The `outstanding_failed`, `outstanding_skipped`, `outstanding_cancelled`, and `outstanding_partial` counts include only unacknowledged runs in the same per-job window. Up-to-date protection makes up 40% of the health score: the share of job items whose newest Restore Point is recent enough for the job's schedule. The remaining 60% comes from the share of successes among successful and outstanding failed, skipped, and cancelled backup runs. With no scored runs, the success component is zero.

Each job item is classified once, the same way the Dashboard, Disaster Recovery and MCP `get_health_summary` count it (#708):

- `up_to_date_items`: items with a Restore Point new enough for the job's schedule. `protected_items` and `protected_keys` still count every item with any Restore Point.
- `out_of_date_items` and `out_of_date_keys`: items whose newest Restore Point is older than the schedule allows. Replica jobs are never out of date.
- `pending_items`: items in a job that have no Restore Point yet.
- `ignored_keys`: sorted list of persisted `type:name` keys (for example `["container:gluetun", "vm:test-ubuntu"]`) explicitly excluded by the operator from backup protection tracking and `auto_include_containers` (#834). Always an array (`[]` when empty).
- `item_last_backup_at`: the newest Restore Point time per `type:name` key.
- `no_offsite_copy`: `true` when retained Restore Points exist, none is on a Destination that counts as offsite, the instance is not a read-only replica, and `offsite_copy_acknowledged` is not `true` (#785). A fresh install with no Restore Points never warns. Imported History and replicated Jobs are not counted.
- `offsite_copy`: the evaluation behind `no_offsite_copy`: `retained_restore_points`, `offsite_restore_points`, `acknowledged`, `read_only` and `no_offsite_copy`.
- `dead_mans_switch`: `global_enabled`, `global_status`, `enabled_jobs` and `delivery_errors` for the Global and per-Job Dead Man's Switches (#788).
- `dead_mans_switch_delivery_error`: `true` when an enabled Dead Man's Switch's last check-in could not be delivered. Quiet when no switch is configured or every switch is healthy.
- `server_key_at_risk`: `true` while deduplicated backups can only be opened with this server's `vault.key`. That is the case when a job uses a deduplicated destination, no Backup Passphrase is set, and no copy of the current key is recorded. Downloading the key, exporting a Disaster Recovery Kit with `vault.key`, or `POST /settings/server-key/acknowledge` records a copy for the current key.
- `setup_checklist`: the Setup Readiness Checklist (#789). `steps` is an ordered list of `{id, title, description, href, action, complete}`; `href` is the in-app route without the leading `#`. The list can grow (Milestone 2 added the Restore Drill step), so clients must handle any number of steps and ignore unknown `id`s. The steps are:

  - `first_clean_backup`: a Job other than an Imported History or replicated Job has a finished, successful Backup Run and keeps one of its own Restore Points.
  - `offsite_copy`: `offsite_copy` has an offsite Restore Point, or the external copy is acknowledged.
  - `alerts`: a Notification Channel the operator added is enabled, or any Dead Man's Switch is enabled. The built-in Unraid channel does not count: every install has it.
  - `recovery_key`: `server_key_at_risk` is `false`.
  - `dr_kit`: `dr_kit_exported_at` holds an export time. An export with `vault.key` included also meets `recovery_key`.
  - `first_restore_drill` (#795, href `/recovery/drills`): listed only when a Backup Item has a recorded Database Dump of a kind a Restore Drill can test, or drill history; met once any item has passed a Restore Drill in full.

  The object also holds `completed_steps`, `total_steps`, `all_complete`, `completed_at` (when every step was first met, or `null`), `dismissed` (the `setup_checklist_dismissed` setting) and `collapsed`. `collapsed` is `true` once every step is or was met, or when the checklist is dismissed; a later regression leaves it collapsed and is reported by `server_key_at_risk`, `no_offsite_copy` and Anomalies instead. The exception is a step added after completion was recorded: while `first_restore_drill` is listed and unmet, `collapsed` is `false` unless the checklist is dismissed. The summary records `completed_at` the first time every step is met; a read-only replica never records it.

- `drills_passing`: DB-backed Backup Items whose latest Restore Drill passed in full (#795).
- `drills_failing`: DB-backed Backup Items with a failed result in their latest Restore Drill. Items whose latest drill was skipped, incomplete or cancelled count in neither.
- `last_drill_at`: when the latest finished Restore Drill ended, or `null`.

## Jobs

Create and update responses contain the Job and items read from the committed mutation. For an update, omit `items` or send `null` to keep the current selection. Send `[]` to clear it. Request validation can reject an invalid update before Vault checks if the Job exists.

The job payload's `schedule`, `verify_schedule`, `full_backup_schedule` and `drill_schedule` fields accept standard 5-field cron expressions (`minute hour day-of-month month day-of-week`). An empty `schedule` means manual-only for backups — the scheduler skips regular runs entirely. Similarly, an empty `verify_schedule` or `full_backup_schedule` disables that secondary schedule, and an empty `drill_schedule` (the default) means manual Restore Drills only. A scheduled Restore Drill tests the Job's latest Restore Point; see [Restore Drills](#restore-drills). Arbitrary expressions are accepted, including steps, ranges and lists, along with the `@daily`-style descriptors and Vault's `L` day-of-month token (last day of the month). An expression the scheduler cannot parse is rejected at create/update time rather than stored and silently never run.

`full_backup_schedule` sets a separate schedule for full backups on an `incremental` or `differential` job. If `backup_type_chain` is `full`, Vault clears this field when you save. All runs for a full job are full backups.

`notification_channel_ids` lists the Notification Channels this Job's alerts go to. An empty list means every enabled channel. On update, omit it to keep the saved selection, or send a list (`[]` included) to replace it. An unknown channel ID returns `400`, as does a list of more than 32 IDs. Deleting a channel removes it from every Job.

Container orchestration fields on the job payload (#798):

- `container_order`: `unraid` (Unraid Docker-tab order, falling back to the item order at run time when `userprefs.cfg` is absent) or `custom` (item `sort_order`). `POST` defaults it to `unraid`; a `PUT` that omits it keeps the saved value. Jobs created before this field are `custom`.
- `respect_autostart_delays`: apply Unraid's post-start waits from `unraid-autostart` (capped at 300 s) when restarting stopped containers. `POST` defaults it to `true` for `unraid` and `false` for `custom`; a `PUT` that omits it keeps the saved value.
- `default_stop_timeout_seconds`: graceful stop timeout for container items, `1`–`600`, or `0` for the container's own stop timeout (Docker's 10 s default when it has none; an unlimited or longer own timeout is capped at 600 s). A `PUT` that omits it keeps the saved value.
- Per container item `settings`: `no_stop` (boolean, honoured in both `one_by_one` and `stop_all`) and `stop_timeout_seconds` (`1`–`600`; `0` or absent uses the job default). Out-of-range values are rejected with `400`.
- Per container and folder item `settings`: `sqlite_online_backup` (boolean, #791). Absent means the default: on for a container kept running (`no_stop`), off for stopped containers and folder items. A value that is not a boolean is rejected with `400`.

Snapshot-and-Resume (#799):

- `snapshot_resume` on the job payload: boolean, default `false`. A `PUT` that omits it keeps the saved value. It applies to `one_by_one` container backups, Container Groups and `stop_all` batches; in `stop_all` and in a group, one snapshot per dataset or subvolume is shared by every container that qualifies.
- Per container item `settings.snapshot_resume`: `"inherit"` (or absent), `"on"` or `"off"`. Any other value is rejected with `400`. `no_stop` wins over it.
- Each container entry in a Backup Run's per-item `log` can carry `snapshot_mode` (`zfs`, `btrfs`, `fallback` or `disabled`), `snapshot_fallback_reason` (only with `fallback`) and `container_downtime_ms`. A fallback is informational and does not make the run partial. See [Per-item run results](#per-item-run-results).

Container Groups (#800):

- Per container item `settings.group`: a string, trimmed, at most 64 characters, no control characters. Container items with the same group stop, back up and start together. A non-string value returns `400`.
- Per container item `settings.skip_backup`: boolean, **Coordinate stop/start only**. `true` needs a non-empty `group` (otherwise `400`), and each group needs at least one container without it (otherwise `400`): the container is stopped and started with its group but not backed up, and it does not count in the run's `items_total`. A run whose remaining containers are all Coordinate stop/start only fails (nothing was backed up).
- Each container entry in a Backup Run's per-item `log` can carry `container_group`. A Coordinate stop/start only container that Vault could not restart adds a `failed` entry; one that failed to stop is a run-log warning. See [Per-item run results](#per-item-run-results).

Post-backup container auto-update (#801):

- `auto_update_containers` on the job payload: boolean, default `false`. A `PUT` that omits it keeps the saved value.
- Per container item `settings.auto_update`: `"inherit"` (or absent), `"on"` or `"off"`. Any other value is rejected with `400`. Keep running (`no_stop`) and Coordinate stop/start only (`skip_backup`) containers are never updated.
- `auto_update_observe_seconds` on the job payload: integer, `30`–`300`, default `30`. How long a container without a Docker HEALTHCHECK must keep running on its new image, with no restart, before the update is kept. `0` or omitted on a `PUT` keeps the saved value; out-of-range values are rejected with `400`.
- Each container entry in a Backup Run's per-item `log` can carry `auto_update` (status, digests, rollback/failure reason and `container_down`). An update outcome never changes the item's `status` or the run's status. See [Per-item run results](#per-item-run-results).
- A container left not running by an update, a rollback or the repair of an interrupted update, or a repair Vault stops short of (another container holds the name, the original is gone, the update is more than 6 hours old, or Docker refused it 5 times), raises the failure event `container.update_failed` and an Activity Log error. The replacement container carries the label `net.tinkerologie.vault.update-of=<replaced container ID>`. Like `vm.forced_poweroff`, it is not gated by `notify_on` but follows the Job's channel selection; on upgrade, every channel subscribed to `backup.failure` is subscribed to it once.

Cold VM backup fields on the job payload (#836). They apply only when `vm_mode` is `cold`:

- `vm_shutdown_timeout_seconds`: how long Vault waits for each running VM to shut down gracefully, `30`–`3600`. `POST` defaults it to `300`; a `PUT` that omits it (or sends `0`) keeps the saved value. Jobs created before this field have `300`.
- `vm_shutdown_failure_policy`: `force` (default; power the VM off, continue, write a run-log warning, record `vm_forced_poweroff` in the item's run result and send the `vm.forced_poweroff` notification even when the backup succeeds) or `abort` (do not power the VM off or back it up; the item fails with the VM, timeout, policy and final domain state, its run result records `vm_shutdown_aborted`, and the Backup Run's failure or partial notification includes the reason). With `abort`, Vault sends no further shutdown and no power-off. It keeps watching for the same timeout again (at most 5 minutes) and starts the VM if it reaches shut off, since the shutdown request cannot be withdrawn; `vm_shutdown_aborted` holds `timeout_seconds`, `final_state`, `restarted` and any `restore_error` (see [Per-item run results](#per-item-run-results)). A VM found paused is left paused. A failed run whose only failed items are aborted shutdowns is not retried automatically. A `PUT` that omits it keeps the saved value. Out-of-range values are rejected with `400`. Cancelling a run never forces a power-off.

The job payload's `backup_type_chain` field accepts `full`, `incremental`, or `differential`. Incremental and differential jobs automatically run as a **full** backup on their first run (when the job has no previous restore point to attach to); later runs capture only changes.

Digest-Only Container Backups on classic Destinations (#665, ADR 0018):

- `container_image_digest_only`: optional Boolean (default `false`; omitted values on `POST /jobs` and `PUT /jobs/{id}` decode to `false` for backward compatibility). When `true`, classic Destinations on the Job omit `image.tar` whenever Vault proves a canonical `sha256:` repository digest on the running container image, uploading a per-step `image_ref.json` (`image_ref.json.age` when encrypted) instead. No-op on Deduplicated Destinations, and on Proxmox Backup Server Destinations, which always work this way.
- Locally built or digest-less images automatically fall back to saving `image.tar`, emit a per-item warning, record effective format `archive`, and finish the Backup Run as `completed` (not `partial`).
- Restore Point metadata records per-container effective formats (`item_image_formats`: `digest` or `archive`) and canonical digests (`item_image_digests`). Any container transitioning between `archive` and `digest` relative to its parent chain automatically promotes that Backup Run to a Full Backup (`parent_restore_point_id = 0`); mixed always-digest + always-local Jobs stay incremental after the initial Full Backup.
- Storage manifests stay at `version: 2` for archive-only Backup Runs and bump conditionally to `version: 3` only when a Backup Run contains at least one classic digest-only container item. Older Vault binaries skip `version: 3` on scan/import and refuse digest-only points before mutating Docker or workload volumes. Compatibility-aware readers skip unsupported future image formats with an upgrade warning during scan, import, and Replication sync, and fail fast with an upgrade error on catalogue restore.

`PUT /jobs/{id}` replaces every setting. Send `if_updated_at` with the `updated_at` you read to get `409`, with nothing saved, when the Job was saved again since (#1046). `POST /jobs` and `PUT /jobs/{id}` also answer `409` while the Primary or a Secondary Destination is being deleted together with its backup files (#1071). To enable, disable or rename a Job, use `PATCH /jobs/{id}`, which leaves the other settings alone and answers `400` for any other field.

`POST /jobs` and `PUT /jobs/{id}` answer `400` for a schedule that matches no date, such as `0 0 31 2 *`, and for a `retention_*` or `keep_*` number below 0 or above 100000 (#1048).

Two items of a Job that would be stored in one backup folder are refused with `400` on `POST /jobs` and `PUT /jobs/{id}`: items with one `item_name`, whatever their types (#1045). A Job saved before this check can still be edited; its runs back up the first of the two items and end as `partial`, with the other item failed.

Standard Jobs may also attach optional `secondary_destinations` alongside the Primary Destination (`storage_dest_id`) (#803, ADR 0014): each entry specifies `storage_dest_id`, `inherit_retention` (defaults to `true`), and optional per-Destination retention overrides (`retention_count`, `retention_days`, `keep_latest`, `keep_daily`, `keep_weekly`, `keep_monthly`, `keep_yearly`) when `inherit_retention` is `false`. On `PUT /jobs/{id}`, omitting `secondary_destinations` keeps the saved list while an empty array `[]` clears it. Secondary Destinations are rejected on Replicated Jobs and Imported History Jobs, and duplicate or read-only Destinations are rejected with `400`. Each Destination produces its own Restore Point (`storage_dest_id` and `storage_dest_name` on restore point responses, sorted Primary first when copies share a timestamp) and records a per-Destination outcome entry in `destinations` on Job Run responses. WebSocket broadcasts emit `destination_backup_start` and `destination_backup_done` per Destination during multi-Destination fan-out.

| Method | Endpoint                                           | Description                                                                                                                                                                                                                                                                                                                                                                                                                   |
| ------ | -------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| GET    | `/jobs`                                            | List jobs. With `details=true&history=true`, each job adds `historical_items`: items no longer in the job that its Restore Points still record, with their type, and each item adds `latest_restore_point` (`created_at`, `verified`, `out_of_date`) when a Restore Point holds it                                                                                                                                            |
| POST   | `/jobs`                                            | Create a Job and return the committed Job and items                                                                                                                                                                                                                                                                                                                                                                           |
| GET    | `/jobs/next-runs`                                  | Next scheduled run for every job                                                                                                                                                                                                                                                                                                                                                                                              |
| GET    | `/jobs/schedule-preview?schedule=…&count=…`        | Next runs of a cron expression on the server's clock, with its timezone (default 3, max 10)                                                                                                                                                                                                                                                                                                                                   |
| GET    | `/jobs/{id}`                                       | Get a job and its items                                                                                                                                                                                                                                                                                                                                                                                                       |
| PUT    | `/jobs/{id}`                                       | Update a Job and return the committed Job and items                                                                                                                                                                                                                                                                                                                                                                           |
| PATCH  | `/jobs/{id}`                                       | Change only `name`, `enabled` or both, and return the committed Job and items (#1046)                                                                                                                                                                                                                                                                                                                                         |
| DELETE | `/jobs/{id}`                                       | Delete a job                                                                                                                                                                                                                                                                                                                                                                                                                  |
| GET    | `/jobs/{id}/history`                               | Job run history (returns `[]` when empty)                                                                                                                                                                                                                                                                                                                                                                                     |
| GET    | `/jobs/{id}/restore-points`                        | Restore points with chain-health annotations (returns `[]` when empty). `unavailable_reason` says why a backup on Proxmox Backup Server was not found                                                                                                                                                                                                                                                                         |
| GET    | `/jobs/{id}/retention-preview`                     | Preview which restore points a draft Long-Term Retention policy would prune, across every Destination that holds the Job's points. A Secondary Destination with its own retention keeps it. An ancestor of a point that is kept, or still recorded on another Destination, is kept on any Destination. `server_managed` lists the points on a [Proxmox Backup Server](#proxmox-backup-server-pbs) that does its own retention |
| DELETE | `/jobs/{id}/restore-points/{rpid}`                 | Delete a specific restore point and its files. On [Proxmox Backup Server](#proxmox-backup-server-pbs), only its record, unless Vault manages the retention there                                                                                                                                                                                                                                                              |
| GET    | `/jobs/{id}/restore-points/{rpid}/contents?item=…` | List files inside a restore point (works for classic and dedup restore points). Symbolic links have `is_symlink: true`                                                                                                                                                                                                                                                                                                        |
| POST   | `/jobs/{id}/restore-points/{rpid}/preflight`       | Check a restore before starting                                                                                                                                                                                                                                                                                                                                                                                               |
| POST   | `/jobs/{id}/restore-points/{rpid}/write-targets`   | List the exact host paths the selected container and VM restores write                                                                                                                                                                                                                                                                                                                                                        |
| POST   | `/jobs/{id}/restore-points/{rpid}/verify`          | Start SHA-256 verification of a restore point                                                                                                                                                                                                                                                                                                                                                                                 |
| GET    | `/jobs/{id}/restore-points/{rpid}/verify-runs`     | List verification runs for a restore point                                                                                                                                                                                                                                                                                                                                                                                    |
| GET    | `/jobs/{id}/verify-runs/{vrid}`                    | Get a single verification run record                                                                                                                                                                                                                                                                                                                                                                                          |
| POST   | `/jobs/{id}/drills`                                | Start a Restore Drill of the Job's latest Restore Point. See [Restore Drills](#restore-drills)                                                                                                                                                                                                                                                                                                                                |
| POST   | `/jobs/{id}/restore-points/{rpid}/drills`          | Start a Restore Drill of one Restore Point                                                                                                                                                                                                                                                                                                                                                                                    |
| GET    | `/jobs/{id}/drills?limit=`                         | List the Job's Restore Drills, newest first (default 50, 1–200)                                                                                                                                                                                                                                                                                                                                                               |
| GET    | `/jobs/{id}/drills/{drid}`                         | Get one Restore Drill with its item results                                                                                                                                                                                                                                                                                                                                                                                   |
| POST   | `/jobs/{id}/drills/{drid}/cancel`                  | Cancel a running Restore Drill                                                                                                                                                                                                                                                                                                                                                                                                |
| PUT    | `/jobs/{id}/drill-schedule`                        | Set only the Job's Restore Drill schedule (`drill_schedule`) (#855)                                                                                                                                                                                                                                                                                                                                                           |
| POST   | `/jobs/{id}/run`                                   | Start a backup immediately                                                                                                                                                                                                                                                                                                                                                                                                    |
| POST   | `/jobs/{id}/cancel`                                | Cancel a running backup or manual restore, or remove a queued operation                                                                                                                                                                                                                                                                                                                                                       |
| GET    | `/jobs/{id}/stale-items`                           | Scan for Job Items whose source no longer exists                                                                                                                                                                                                                                                                                                                                                                              |
| POST   | `/jobs/{id}/stale-items/remove`                    | Check again, then remove every Job Item whose source is still missing                                                                                                                                                                                                                                                                                                                                                         |
| DELETE | `/jobs/{id}/items/{itemId}`                        | Remove one Job Item                                                                                                                                                                                                                                                                                                                                                                                                           |
| GET    | `/jobs/{id}/baseline`                              | Baseline that Anomaly detection compares the Job with; `sample_count` is `0` while Vault is still learning                                                                                                                                                                                                                                                                                                                    |
| POST   | `/jobs/{id}/restore-points/{rpid}/mount`           | Mount a Restore Point as a read-only folder                                                                                                                                                                                                                                                                                                                                                                                   |
| POST   | `/jobs/{id}/restore`                               | Start a restore. Set `destination` to an absolute path or, for a ZFS item, a dataset name                                                                                                                                                                                                                                                                                                                                     |
| POST   | `/restore-points/{id}/flash-zip`                   | Download a Flash Drive Backup as a USB Flash Creator compatible ZIP                                                                                                                                                                                                                                                                                                                                                           |
| POST   | `/restore-points/{id}/flash-file`                  | Download one file from a Flash Drive Backup                                                                                                                                                                                                                                                                                                                                                                                   |
| GET    | `/jobs/{id}/next-run`                              | Next scheduled run for one job                                                                                                                                                                                                                                                                                                                                                                                                |

A Flash Drive item stays a `folder` item whose `settings` carry
`"preset": "flash"`. Two more settings choose what it backs up:
`flash_scope` (`"full"` for `/boot`, the default, or `"config"` for
`/boot/config`) and `include_logs` (default `false`, which leaves `/boot/logs`
out). Create and update reject any other `flash_scope` value, or a
non-boolean `include_logs`, with HTTP 400. Every Flash Drive Backup also
excludes the list from `GET /presets/flash`, whatever the item's own
`exclude_paths` say. A custom folder item that points at `/boot` without the
preset gets none of these rules.

#### Restoring a Flash Drive Backup

Vault never restores a Flash Drive Backup onto the running boot drive. The
Restore API, pre-flight, the restore engine, Restore Requests and
`vault recover extract` refuse `/boot` and any destination that resolves to
it: a symlink (dangling ones too), a `..` alias such as `/mnt/../boot`, a
trailing slash or a bind mount of the boot device. Vault knows a Flash Drive
Backup from the Restore Point's `flash_items` metadata, from the Job's
`"preset": "flash"` item, from a plain folder item whose path is `/boot` or
`/boot/config`, from the source path a classic archive recorded in
`folder_meta.json`, or, for a deduplicated point, from its files (`bzroot`,
`config/super.dat`, `config/disk.cfg`, and so on). So an older point still
counts after its Job item was renamed, removed or replaced.
`POST /jobs/{id}/restore` answers such a request with HTTP 409 and
`{"code": "flash_boot_overwrite"}`, and pre-flight adds a failing
`boot_drive` check ("Live boot drive protected"), also for a whole-point
restore of a point that records no item list. Restore to a staging folder
under `/mnt` or `/tmp` instead. A configuration-only backup extracts under
`<destination>/config`, keeping the flash drive's layout.

No restore of any folder may write over `/boot`, `/boot/config` or a folder
that contains them, such as `/`. `POST /jobs/{id}/restore` answers with HTTP
409 and `{"code": "boot_drive_target"}`, pre-flight fails its `boot_drive`
check, and a Restore Request for the original location is ineligible with
reason `boot_drive_target`. Deeper folders such as
`/boot/config/plugins/<name>` stay allowed for other items.

The original location of a folder comes from the backup when this server did not
make it (an imported or replicated Restore Point). Such a folder is restored only
to a location under `/mnt` or a temporary folder, never to the boot drive, also
when `destination` names it. The answers are the same, with the code
`flash_boot_overwrite` for the boot drive. A Restore Request is ineligible with
reason `original_target_disallowed`. Restore to a staging folder and copy the
files from there.

`vault recover extract` also checks each item's folder under `--to`, and
refuses `/proc`, `/sys` and `/dev`.

`POST /jobs/{id}/restore` with a custom `destination` restores one item to that
folder. Several items each get their own folder inside it, named after the
item, so that they cannot replace each other's files. A name that is already
taken gets a number: `data`, `data (2)`.

`POST /jobs/{id}/restore-points/{rpid}/mount` answers `201` with the mount
session, `404` for an unknown Job or Restore Point, and `422` with the reason in
`error` when the backup or the server cannot be mounted: a backup that is not
deduplicated, a Restore Point without files, a repository that this server's key
and the Backup Passphrase cannot open, or a server without FUSE.

`POST /jobs/{id}/restore` accepts `clean_destination` (default `false`).
Set it to `true` to clear each item's restore location before Vault writes
the backup, which deletes files there that the backup does not hold. Omitted
or `false`, the restore merges into the location. A partial restore, one with
`file_paths` for the item, never clears it. Before #944 an omitted
`clean_destination` meant `true`, so a script that relied on the clear must
now send `"clean_destination": true`.

`POST /jobs/{id}/restore` accepts `disable_autostart` (default `true`). While
it is on, Vault sets `startArray="no"` in `config/disk.cfg` in the extracted
copy after a Flash Drive restore, so the array does not start on its own with
stale assignments. It rewrites `yes` in any case, quoted with `"` or `'` or
bare, keeps the quoting, and logs the change in the Restore Run log. A value
other than yes or no is left alone with a warning in the log. The destination
is opened before the restore and rewritten through that handle, so swapping
the folder for a link meanwhile cannot redirect the write. A missing
`disk.cfg` is left alone, a selective restore that does not write it changes
nothing, and the Restore Point is never changed.

The two download endpoints restore the item into a private staging folder,
then stream it. Both accept a JSON body:

| Field               | Description                                                                                            |
| ------------------- | ------------------------------------------------------------------------------------------------------ |
| `item`              | Flash Drive item name. Optional when the Restore Point holds exactly one                               |
| `disable_autostart` | Set `startArray="no"` in `config/disk.cfg` in the download (default `true`)                            |
| `passphrase`        | Backup Passphrase, when the backup is age encrypted                                                    |
| `paths`             | `flash-zip` only: relative paths to include instead of the whole item                                  |
| `path`              | `flash-file` only, required: one file's path relative to the boot drive, for example `config/disk.cfg` |

`flash-zip` returns `application/zip`. A whole-drive backup holds entries
relative to the boot drive and is named
`<hostname>-boot-backup-<YYYYMMDD-HHMM>.zip`. A configuration-only backup holds
`config/...` entries and is named `<hostname>-flash-config-<YYYYMMDD-HHMM>.zip`.
The time is the Restore Point's, in the server's time zone. `flash-file`
returns the file as `application/octet-stream`. Errors: `400` for a bad body,
a non-Flash item or several Flash Drive items without `item`; `404` for an
unknown Restore Point, no Flash Drive item or a missing file; `409` while
another backup or restore holds the Runner; `410` when the snapshot is gone
from Proxmox Backup Server, and `503` when that server cannot be read; `424` when the deduplicated
Destination's key does not match; `503` while the daemon is shutting down. A
read-only replica refuses both with `403`, and AI Agent Keys cannot call them.
The Unraid proxy streams these downloads with a 30-minute limit.

`POST /jobs`, `GET /jobs/{id}` and `PUT /jobs/{id}` add an `advisories`
array when there is something to point out. Advisories never block a save
or a run. `flash_unencrypted_destination` (severity `warning`) means the
Job backs up the Flash Drive without age encryption to a Destination that is
not deduplicated, so `/boot/config` secrets are stored unencrypted.
`script_unusable` (severity `warning`, one per script) means `pre_script` or
`post_script` is not an existing executable file, so a run cannot start it (#1048).
`restore_points_on_former_destination` (severity `warning`, one per
Destination) means Restore Points of the Job are still stored on a
Destination that is no longer its Primary or a Secondary Destination. Vault
can still restore from them, and the Job's retention policy still applies
there: after each completed run, Vault deletes the Restore Points there that
the policy does not keep. If the Job has no retention policy, they stay.

`GET /jobs/{id}` also adds `restore_point_destinations` when the Job has
Restore Points: one entry per Destination holding them, with
`storage_dest_id`, `storage_dest_name` (empty when the Destination was
deleted) and `restore_point_count`. The Job Editor uses it to warn before a
Destination change leaves Restore Points behind.

```json
{
  "advisories": [
    {
      "code": "flash_unencrypted_destination",
      "severity": "warning",
      "message": "…"
    }
  ]
}
```

Older Restore Points may record which items they hold but not their types.
For those items, `historical_items` takes the type that the job's other
Restore Points record, or that the job's backup runs logged, for the same
name. An item whose type can't be established, or whose evidence disagrees
anywhere in the job, is left out.
Preflight, write targets, contents and restore resolve such an item the same way.

Preflight accepts optional `items`, `passphrase` and `destination` fields.
Pass Backup Item names in `items`. Omitting it or passing an empty array
uses the whole Restore Point size. A malformed request body returns HTTP 400.
The `space` check reports the staging filesystem. For a custom destination, `destination_space`
reports that filesystem separately or is skipped for a ZFS dataset target.
A destination on the staging filesystem includes space for the restored data
and the copy of each item that uses staging. For selected classic archive items, recorded sizes may omit
expansion, so sufficient recorded space alone leaves the capacity check skipped.
A space warning is advisory and leaves `ok` true when the other checks pass.

The `metadata` check appears only when the Restore Point's record of its
deduplicated data cannot be read. It is `fail` when the restore would refuse a
selected item, and `warn` when Vault would restore the point as a classic one.

For classic Backup Items, the `decryptable` check looks at the Restore Point's
own files. It opens a small encrypted file of the Backup Chain with the supplied
`passphrase`, so a later change of the Job's encryption or of the Backup
Passphrase does not matter. It fails with the `code` `passphrase_required` or
`passphrase_wrong` below.

For deduplicated Backup Items, the `decryptable` check says whether the Server
Key, the supplied `passphrase` or the saved Backup Passphrase opens the
Destination, whatever the Job's encryption setting. It does not rebuild the
chunk index and does not change the repository. When none of them opens it, the
check has the status `fail` and a `code`. Use `code`, not the `detail` text:

| `code`                | Meaning                                                                  |
| --------------------- | ------------------------------------------------------------------------ |
| `passphrase_required` | Enter the Backup Passphrase. None was supplied or saved.                 |
| `passphrase_wrong`    | The supplied or saved Backup Passphrase is wrong. Enter a different one. |
| `no_recovery_copy`    | No Backup Passphrase can open it. Only the original `vault.key` can.     |

`code` is absent in every other case, for example when storage cannot be read.

The `locations` check is present when several items go to one custom
`destination`. Its `detail` names the folder of each item. It has the status
`fail` when no `destination` is given and the Job has several folder or ZFS
items with the same name: the backup does not tell which original location it
belongs to. The restore refuses that with HTTP 400.

The checks only read from the Destination. The `networks` check is present when
the restore includes a container. Its status is `warn` when a container needs a
Docker network, or the container whose network it shares, and this server does
not have it. The status is `skip` when Vault could not read the saved settings
or ask Docker. It never makes `ok` false.

A restore starts a container that was running at backup time, and fails when its
network is missing. It does not start a stopped one. For that item, the run's
`log` lists missing networks in a `warnings` array.

Write targets accept the same body as preflight and validate it the same way.
The response has an `items` array with one entry per selected container or
VM, and per folder or plugin when several items go to one custom
`destination`. Each entry lists the exact host paths that restore writes. Vault resolves
them from the Restore Point with the same review a Restore Request uses. A
custom `destination` remaps them the way the restore does. Other folder and
plugin items, and ZFS items, are left out. The Restore wizard sends this request beside the preflight, so a
slow review never delays the checks. For deduplicated items Vault also tries
the saved Backup Passphrase, as the restore does.

```json
{
  "items": [
    {
      "name": "plex",
      "type": "container",
      "status": "resolved",
      "write_targets": [
        {
          "kind": "volume",
          "path": "/mnt/user/appdata/plex",
          "mount": "/config",
          "clearable": true
        },
        {
          "kind": "file",
          "path": "/mnt/user/appdata/plex/hook.sh",
          "mount": "/hook.sh"
        },
        {
          "kind": "template",
          "path": "/boot/config/plugins/dockerMan/templates-user/my-plex.xml"
        }
      ]
    },
    {
      "name": "win11",
      "type": "vm",
      "status": "resolved",
      "write_targets": [
        {
          "kind": "disk",
          "path": "/mnt/user/domains/win11/vdisk1.img",
          "mount": "vda"
        },
        {
          "kind": "nvram",
          "path": "/etc/libvirt/qemu/nvram/win11_VARS-pure-efi.fd"
        },
        { "kind": "domain", "name": "win11" }
      ]
    }
  ]
}
```

- `kind` is `volume`, `file` or `template` for a container, `disk`,
  `nvram` or `domain` for a VM, and `folder` for a folder or plugin. A `domain` entry has a `name` and no `path`.
- `clearable` is true for a volume that `clean_destination` empties first.
  A volume too shallow to clear is merged instead. Files, disks and NVRAM are
  replaced with the backed-up copy.
- `status` is `unavailable` when the paths could not be resolved before the
  restore. `write_targets` is then empty and `reason` is one of
  `backup_metadata_locked` or `passphrase_required` (supply `passphrase`),
  `no_recovery_copy` (no passphrase helps, only the original `vault.key`),
  `vm_host_unavailable`, `storage_unavailable`, `destination_disallowed`,
  `not_in_restore_point`, `invalid_selection`, `unsupported_item_type`,
  `unresolved`, `busy`, `cancelled`, `too_many_items`, or a Restore Request
  ineligibility reason.
- Paths are resolved for at most 32 items, within 8 seconds per request, so
  the reply arrives inside the Unraid proxy's 10-second limit. Later items
  report `too_many_items` or `cancelled`.

AI Agent Keys cannot call preflight or write targets, so these paths never
reach an assistant response.

A Restore Request run uses the [exact-run stop action](#restore-requests).

## Storage

| Method | Endpoint                                 | Description                                                                                                                                                                                                                                                                                                                                                                            |
| ------ | ---------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| GET    | `/storage`                               | List storage destinations (credentials redacted in the response)                                                                                                                                                                                                                                                                                                                       |
| POST   | `/storage`                               | Add a storage destination. Vault validates the configuration and removes secrets from the response                                                                                                                                                                                                                                                                                     |
| POST   | `/storage/test`                          | Test an unsaved storage configuration                                                                                                                                                                                                                                                                                                                                                  |
| GET    | `/storage/{id}`                          | Get storage destination (redacted)                                                                                                                                                                                                                                                                                                                                                     |
| PUT    | `/storage/{id}`                          | Update specified fields. Vault rejects changes to `type` and `dedup_enabled`. `counts_as_offsite` takes `true`, `false` or `null` (null restores the backend default)                                                                                                                                                                                                                  |
| DELETE | `/storage/{id}`                          | Delete a destination. Returns `409` with `job_count` and `restore_point_count` while Primary jobs use it or it still holds Restore Points; set `?force=true` to delete anyway (the response reports `orphaned_restore_points`). Returns `409` while a backup, import or maintenance task holds the destination, even with `force`. Set `?deleteFiles=true` to also delete backup files |
| POST   | `/storage/detect-dedup`                  | Check an unsaved config for a deduplicated repository without writing to the storage (`{"dedup_repository": bool}`) — see below                                                                                                                                                                                                                                                        |
| POST   | `/storage/gdrive/connect`                | Start a Google Drive sign-in for an unsaved config — see [Google Drive sign-in](#google-drive-sign-in-storagegdriveconnect)                                                                                                                                                                                                                                                            |
| POST   | `/storage/gdrive/poll`                   | Ask once whether the user has completed the sign-in                                                                                                                                                                                                                                                                                                                                    |
| GET    | `/storage/gdrive`                        | `{"built_in_client": bool}`: whether this build can sign in to Google without a client of your own                                                                                                                                                                                                                                                                                     |
| POST   | `/storage/{id}/test`                     | Test storage connection (stateless connectivity probe; returns `{"success": bool, "error"?: string}`)                                                                                                                                                                                                                                                                                  |
| POST   | `/storage/{id}/health-check`             | Run and persist the storage health probe (`{"status": "ok"\|"failed", "error": string}`, 120s write deadline; broadcasts `storage_health` over WS). Also cleared automatically when a `completed` or `partial` Backup Run writes `items_done > 0`                                                                                                                                      |
| POST   | `/storage/{id}/capacity-check`           | Refresh used / total / free capacity (broadcasts `storage_capacity_updated` over WS)                                                                                                                                                                                                                                                                                                   |
| GET    | `/destinations/{id}/capacity-trajectory` | Capacity samples of the last 90 days                                                                                                                                                                                                                                                                                                                                                   |
| POST   | `/storage/{id}/breaker/close`            | Manually close the destination circuit breaker — clears sticky failure state and broadcasts `config_changed` (`entity: "storage"`)                                                                                                                                                                                                                                                     |
| POST   | `/storage/{id}/scan-orphans`             | Scan storage for orphaned files (no matching restore point)                                                                                                                                                                                                                                                                                                                            |
| POST   | `/storage/{id}/delete-orphans`           | Delete files that `scan-orphans` found. Vault reports an error for each path during a backup, import, or sync                                                                                                                                                                                                                                                                          |
| GET    | `/storage/{id}/dedup-stats`              | Dedup repo statistics (chunks, packs, logical/physical bytes, dedup ratio)                                                                                                                                                                                                                                                                                                             |
| POST   | `/storage/{id}/gc`                       | Run mark-and-sweep GC on the destination's dedup repo                                                                                                                                                                                                                                                                                                                                  |
| POST   | `/storage/{id}/scan`                     | Scan storage for importable backups. Send `passphrase` in the JSON body. Vault returns `400` if the query string contains it                                                                                                                                                                                                                                                           |
| POST   | `/storage/{id}/import`                   | Import backups discovered during scan (preserves dedup manifest IDs) — see [Import results](#import-results-storageidimport)                                                                                                                                                                                                                                                           |
| GET    | `/storage/{id}/db-backups`               | List Vault database backups found under `_vault/` on the destination (newest first)                                                                                                                                                                                                                                                                                                    |
| POST   | `/storage/{id}/restore-db`               | Restore the Vault database from a `_vault/` backup — see body fields below                                                                                                                                                                                                                                                                                                             |
| POST   | `/storage/dedup-keys/rewrap`             | After a recovery, re-seal dedup destinations with this server's key using the backup passphrase — see below                                                                                                                                                                                                                                                                            |
| GET    | `/storage/{id}/jobs`                     | Returns `{ jobs, job_count, primary_jobs, primary_job_count, secondary_jobs, secondary_job_count, restore_point_count }` — Primary and Secondary dependent-job lists (`jobs` mirrors `primary_jobs` for compatibility). Deleting a Secondary-only Destination detaches it without disabling Jobs and reports `detached_jobs`                                                           |
| GET    | `/storage/{id}/list`                     | List files under a storage path                                                                                                                                                                                                                                                                                                                                                        |
| GET    | `/storage/{id}/files`                    | Download a file from storage                                                                                                                                                                                                                                                                                                                                                           |

Storage responses include `counts_as_offsite` (`true`, `false`, or `null` for the backend default) and `offsite`, the effective classification: local paths are not offsite by default, and `s3`, `sftp`, `webdav`, `smb`, `nfs`, `gdrive` and `pbs` are. `POST /storage` accepts `counts_as_offsite` too. The [health summary](#core) counts only Restore Points on offsite Destinations towards an offsite copy (#785).

Storage responses also include `health_check_on_demand` (default `false`). `POST /storage` and `PUT /storage/{id}` accept it. When it is `true`, the daily background health check skips the Destination, so a NAS that is powered off between backup windows is not marked unhealthy. Turning it on clears the `last_health_check_*` failure and closes the circuit breaker that earlier background checks left. A failed health check on such a Destination does not make the Global Dead Man's Switch unhealthy; an open breaker still does. `POST /storage/{id}/health-check` still probes it (#961).

Storage responses also include `supports`, an object with one boolean per action, such as `backup_vm`, `secondary`, `verification`, `mount`, `orphan_cleanup` and `database_backup`. It says what the Destination can be used for, by its type and whether it is deduplicated. Vault refuses an action that is `false`. Most endpoints answer `422` with `"code": "destination_unsupported"` and the reason in `error`. Job changes and Destination deletion keep their usual `400`. [`internal/destsupport/destsupport.go`](https://github.com/tinkerologie/vault/blob/main/internal/destsupport/destsupport.go) lists every action.

Every Backup Run tests each of its Destinations when it starts, whatever the last health check or the breaker says. A Destination that fails is tried twice more, after 2 and 4 seconds; if it is still unreachable, the run fails that Destination with an `offline at run start` error. For a Destination with `health_check_on_demand`, each check's result is saved as its `last_health_check_*` and broadcast as `storage_health`. A failing check counts as a breaker failure. A passing check leaves the breaker alone, because only a delivered backup proves that the Destination accepts backups. An open breaker only stops Vault from scheduling automatic retries of the failed run. An automatic retry is a run start too, so it checks its Destinations afresh, and retries never exceed the Job's retry policy.

While the run checks its Destinations, `GET /runner/status` already reports it as `active`, with `phase` set to `checking_destinations` and no `run_id`. The WebSocket sends `job_run_started` with the same `phase`, also without `run_id`, then a second `job_run_started` with the `run_id` once the run is recorded. `POST /jobs/{id}/cancel` also stops a run that is still checking its Destinations. That run records no history entry, and Vault sends `job_run_completed` with `status` `cancelled` and no `run_id`.

## Settings

| Method | Endpoint                           | Description                                                                                                                                 |
| ------ | ---------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------- |
| GET    | `/settings`                        | List settings                                                                                                                               |
| PUT    | `/settings`                        | Update settings; `400` for an unknown setting or a value that it does not accept, and then nothing is saved                                 |
| GET    | `/settings/encryption`             | Encryption status                                                                                                                           |
| POST   | `/settings/encryption`             | Set, replace or remove (`""`) the Backup Passphrase; see below                                                                              |
| POST   | `/settings/encryption/verify`      | Verify encryption passphrase                                                                                                                |
| GET    | `/settings/encryption/passphrase`  | Read the configured passphrase (local only, `Cache-Control: no-store`)                                                                      |
| GET    | `/settings/server-key`             | Download `vault.key`, the raw 32-byte server key (local only, `Cache-Control: no-store`, rate limited)                                      |
| POST   | `/settings/server-key/acknowledge` | Record that a copy of the current `vault.key` is kept off this server (local only, rate limited)                                            |
| GET    | `/settings/staging`                | Staging directory info; `drill_staging_warning` says why Restore Drills will not stage in the override (`/boot`, `/mnt/user`, `/mnt/user0`) |
| GET    | `/settings/appdata`                | Appdata path (`path`, `default`) and `snapshot_filesystem`: `zfs`, `btrfs` or `""` for the appdata share                                    |
| PUT    | `/settings/appdata`                | Set the appdata path (`path`); an empty value restores the default                                                                          |
| GET    | `/settings/runtime`                | Memory use of the daemon, the memory limit in effect and S3 upload memory warnings                                                          |
| PUT    | `/settings/staging`                | Override the staging directory                                                                                                              |
| GET    | `/settings/database`               | Database snapshot settings (`mode`, `working_path`, `snapshot_path`, `usb_backup_enabled`)                                                  |
| PUT    | `/settings/database`               | Update `snapshot_path` and/or `usb_backup_enabled` (Hybrid mode)                                                                            |
| GET    | `/settings/api-key`                | API key status (configured / not configured)                                                                                                |
| GET    | `/settings/api-key/key`            | Read the current API key (local only)                                                                                                       |
| POST   | `/settings/api-key/generate`       | Generate the first API key; `409` if a key exists (local only, rate-limited)                                                                |
| POST   | `/settings/api-key/rotate`         | Rotate the existing API key (local only, rate-limited)                                                                                      |
| DELETE | `/settings/api-key`                | Revoke the API key, refusing remote clients until a new one exists (local only)                                                             |
| GET    | `/settings/assistant-keys`         | List key IDs, names and creation times (daemon mode)                                                                                        |
| POST   | `/settings/assistant-keys`         | Create a key with `{"name":"<agent-name>"}` (daemon mode, local only, rate limited)                                                         |
| DELETE | `/settings/assistant-keys/{id}`    | Revoke the specified key (daemon mode, local only)                                                                                          |
| PATCH  | `/settings/assistant-keys/{id}`    | Permit or refuse Restore Requests from the key (daemon mode, local only)                                                                    |
| GET    | `/settings/diagnostics`            | Download a diagnostics ZIP (system info, schema, runs, scheduler, daemon log — credentials redacted)                                        |

`POST /settings/encryption` takes `passphrase`; an empty one removes the Backup Passphrase. Once a passphrase is set, a request that does not come from the Vault host must also send `current_passphrase`. Without it, Vault answers `403` with the `code` `current_passphrase_required`; if it is wrong, the `code` is `current_passphrase_wrong`. Nothing changes in either case. The route is limited to 10 requests a minute per address.

Create returns `201` with `id`, `name`, `created_at` and the one-time `assistant_key` value. The response sets `Cache-Control: no-store`. A duplicate name returns `409`. A database restore in progress also returns `409` to a create or revoke request. Revoke returns `204` and closes that key's MCP sessions.

`GET /settings/database` returns `usb_backup_enabled`, which defaults to `true`. `PUT /settings/database` updates `snapshot_path`, `usb_backup_enabled` (Hybrid mode only), or both. Vault persists `usb_backup_enabled` in SQLite and `vault.cfg` (`USB_BACKUP_ENABLED`). At startup, `vault.cfg` takes precedence so restoring an older snapshot cannot re-enable a disabled shadow. Disabling `usb_backup_enabled` stops USB shadow writes and removes owned `vault.db.backup` artifacts from `/boot`. When disabled, startup fallback cannot recover from `/boot/config/plugins/vault/vault.db.backup` if the pool copy is unavailable. Before writing the USB shadow, Vault checks that `vfat`/`msdos` files stay below `4 GiB - 1`. Vault also requires `artifactSize + 64 MiB` free space on `/boot`, or skips the shadow write and keeps any prior copy. After non-fresh Hybrid restoration persists the pool snapshot and enabled USB shadow, Vault removes retired `vault.db.migrated` artifacts from `/boot`.

`PUT /settings` accepts `offsite_copy_acknowledged` (`true` or `false`, stored as `"true"` or `"false"`; other values return `400`). `true` records that backups are copied offsite outside Vault, or pulled by another Vault, and stops the `no_offsite_copy` warning. `false` turns the warning back on (#785).

`PUT /settings` also accepts `setup_checklist_dismissed` (`true` or `false`, stored canonically; other values return `400`). `true` is the Dashboard's "Hide checklist": the Setup Readiness Checklist stays collapsed there but is still shown on the Disaster Recovery page. `setup_checklist_completed_at` is written only by the health summary and cannot be set through `PUT /settings` (#789).

## Notifications

Notification Channels are where Vault sends backup, restore and Anomaly alerts ([ADR 0015](adr/0015-notification-channels-and-outbound-transport.md)). AI Agent Keys cannot reach these routes, and replicas serve them read-only.

| Method | Endpoint                            | Description                                                                              |
| ------ | ----------------------------------- | ---------------------------------------------------------------------------------------- |
| GET    | `/notifications/events`             | Registered events (`key`, `label`, `group`) and channel providers (`type`, `label`)      |
| GET    | `/notifications/channels`           | List channels, built-in Unraid first                                                     |
| POST   | `/notifications/channels`           | Create a channel; returns `201`                                                          |
| GET    | `/notifications/channels/{id}`      | Get a channel and the Jobs that select it (`jobs`)                                       |
| PUT    | `/notifications/channels/{id}`      | Update a channel                                                                         |
| DELETE | `/notifications/channels/{id}`      | Delete a channel; returns `jobs_reverted`, the Jobs left with no explicit channel        |
| POST   | `/notifications/channels/{id}/test` | Send a test through a saved channel and record the outcome (rate limited, 10 per minute) |
| POST   | `/notifications/channels/test`      | Send a test through an unsaved draft (rate limited, 10 per minute)                       |

A channel has `id`, `name` (1–64 characters, unique ignoring case), `type`, `enabled`, `builtin`, `events` (event keys), `min_anomaly_severity` (`""`, `info`, `warning` or `critical`; empty defers to the global and per-Job Anomaly settings), and `config`, the provider settings. Responses add `credentials_locked`, `warnings` (`plaintext_lan` when the channel sends over plain HTTP on the LAN), `job_count`, `last_sent_at`, `last_error` and `last_error_at`.

Secrets in `config` (`webhook_url`, `user_key`, `auth_header`, `secret` and the like) are sealed at rest and every read returns them as `"••••••••"`. Send the marker back to keep the stored value. Changing a destination while sending a marker is refused with `400`: re-enter the secrets so they cannot be sent somewhere new. A destination is a provider's server URL, or a masked URL such as `webhook_url`; either counts as changed when its scheme, host, port, path or query differs (host case, a default port and a trailing slash don't count). A sealed value or a marker with no stored value is refused. The draft test accepts an optional `id`, applying the same rules against that saved channel.

The built-in Unraid channel cannot be created, renamed or deleted (`409`). A channel's `type` cannot change. A duplicate name returns `409`. A test to a channel whose secrets this server's `vault.key` cannot open returns `409` (Credentials Locked); a failed delivery returns `502` with the provider's error, secrets removed. Create, update and the draft test validate every setting; a saved channel's own test and real alerts send with invalid optional settings left out.

Operator endpoints must not resolve to loopback, link-local, multicast, cloud metadata or Tailscale service addresses, or to an IPv6 form carrying one of those. Private LAN hosts are allowed, including this server's own LAN address and its Docker containers, so a receiver such as ntfy or Gotify can run on the same server. Plain HTTP is allowed only to private LAN addresses (RFC 1918, IPv6 ULA, `100.64.0.0/10`).

### Provider settings

`config` holds these settings. Secrets are marked _(secret)_. Numbers may be sent as JSON numbers or strings.

| `type`     | Settings                                                                                                                                                                                                                                                           |
| ---------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `discord`  | `webhook_url` _(secret)_, `bot_username`, `bot_avatar_url`, `mention_role_id`, `mention_on` (`never`, `failure`, `always`)                                                                                                                                         |
| `ntfy`     | `server_url` (default `https://ntfy.sh`), `topic` (1–64 of `A–Z a–z 0–9 - _`), either `token` _(secret)_ or `username` and `password` _(secret)_, `priority` (1–5; default: failures 4, warnings and info 3, successes 2)                                          |
| `pushover` | `token` _(secret, application token)_, `user_key` _(secret)_, `device` (comma-separated names), `sound`, `priority` (-2–2; default: failures 1, successes -1, otherwise 0), and for priority 2 `retry` (≥ 30 s, default 60) and `expire` (≤ 10800 s, default 3600) |
| `gotify`   | `server_url`, `token` _(secret, application token; sent only as `X-Gotify-Key`)_, `priority` (0–10; default: failures 8, warnings 5, info 4, successes 2)                                                                                                          |
| `slack`    | `webhook_url` _(secret, `https://hooks.slack.com/services/…`)_                                                                                                                                                                                                     |
| `telegram` | `token` _(secret, bot token)_, `chat_id` (numeric ID or `@channel`), `message_thread_id` (forum topic, optional)                                                                                                                                                   |
| `webhook`  | `webhook_url` _(secret)_, `auth_header` _(secret, sent as `Authorization`)_, `secret` _(secret, 16–512 characters)_                                                                                                                                                |

Discord, Slack, Pushover and Telegram reach only their fixed HTTPS hosts. ntfy, Gotify and the Generic Webhook use the operator endpoint rules above.

The Generic Webhook POSTs `application/json` with an `X-Vault-Event` header and this body:

```json
{
  "schema_version": 1,
  "event": "backup.failure",
  "severity": "critical",
  "title": "❌ Backup Failed",
  "summary": "Backup job 'Nightly' failed",
  "details": "all 3 items failed",
  "timestamp": "2026-12-13T01:02:03Z",
  "job": "Nightly",
  "fields": [{ "name": "Duration", "value": "5m 3s" }]
}
```

`event` is a registered event key, or `test` for a channel test. `severity` is `success`, `info`, `warning` or `critical`. `job` is set for Backup Run events and `null` otherwise. New fields may be added without changing `schema_version`. With a `secret`, the request carries `X-Vault-Signature-256: sha256=<hex>`, the HMAC-SHA256 of the raw body keyed with the secret; compare it in constant time before trusting the body. A receiver's response body is never shown, only its HTTP status.

Backup events are also gated by each Job's `notify_on`: a channel receives a backup alert only when both the Job and the channel want it. The warning event `vm.forced_poweroff` (a cold VM backup powered a guest off), the failure event `container.update_failed` (a post-backup auto-update left a container not running) and `backup.items_missing` are not gated by `notify_on` but follow the Job's channel selection. `drill.failure` (a Restore Drill failed, or was partial with a failed Database Dump) and `drill.success` (a Restore Drill passed) also follow the Job's channel selection and ignore `notify_on`. New channels subscribe to every event except opt-in ones, which `GET /notifications/events` marks `"opt_in": true` (today only `drill.success`); on upgrade, every channel subscribed to `backup.failure` is subscribed to `vm.forced_poweroff`, `container.update_failed` and `drill.failure` once. Retired settings (`notifications_enabled` and the `discord_*` keys) are migrated once on upgrade and refused by `PUT /settings`.

An `email` channel (Email (SMTP), #787) takes these `config` settings:

- `host`: a host name or IP address, without a scheme or port. Required.
- `port`: optional. It defaults to `587` for STARTTLS, `465` for SMTPS and `25` for `none`.
- `tls_mode`: `starttls` (the default; the server must offer STARTTLS), `smtps` (TLS from the first byte) or `none`.
- `username` and `password`: optional, but each needs the other. The `password` is sealed and masked. `none` refuses a password.
- `from`: one address, such as `Vault <vault@example.com>`. Required.
- `to`: up to 10 comma-separated addresses. Required.

Changing `host`, `port` or `tls_mode` while sending the password marker returns `400`: a blank port follows the mode, so a mode change can move the password to another port. `none` is allowed only to private LAN addresses and adds the `plaintext_lan` warning. Settings containing line breaks or other control characters are refused. Mail is sent as `text/plain` and `text/html`. A delivery stops after 15 seconds, when its request is cancelled, or once the server has sent 64 KiB, and its error text is capped at 512 bytes.

## Dead Man's Switch

A Dead Man's Switch checks in with an external push monitor (Healthchecks.io, Uptime Kuma or any GET URL), so the monitor alerts when Vault goes quiet or reports a problem (#788). AI Agent Keys cannot reach these routes, and replicas serve them read-only. The Global switch's loop never runs on a replica.

| Method | Endpoint                           | Description                                                                                  |
| ------ | ---------------------------------- | -------------------------------------------------------------------------------------------- |
| GET    | `/dead-mans-switch`                | Get the Global switch (defaults when never saved)                                            |
| PUT    | `/dead-mans-switch`                | Update the Global switch; the loop picks up the change at once                               |
| POST   | `/dead-mans-switch/test`           | Send a Test Ping through the saved switch or an optional draft (rate limited, 10 per minute) |
| GET    | `/jobs/{id}/dead-mans-switch`      | Get a Job's switch; `configured: false` with defaults when it has none                       |
| PUT    | `/jobs/{id}/dead-mans-switch`      | Create or update a Job's switch                                                              |
| DELETE | `/jobs/{id}/dead-mans-switch`      | Remove a Job's switch; `404` when it has none                                                |
| POST   | `/jobs/{id}/dead-mans-switch/test` | Send a Test Ping through the Job's switch or an optional draft (rate limited, 10 per minute) |

A switch has `job_id` (`0` for Global), `configured`, `enabled`, `mode` (`healthchecks`, `uptime_kuma` or `generic`) and `push_url` (at most 2048 characters, no fragment). The Global switch adds `interval` (`5m`, `15m` (default), `30m`, `1h`, `6h` or `24h`), `treat_partial_unhealthy` and `withhold_unhealthy`; a Job's switch adds `partial_healthy`. Sending a field that belongs to the other scope returns `400`. Responses add `credentials_locked`, `plaintext_http`, `last_ping_at`, `last_status` (`""`, `ok`, `unhealthy` or `delivery_error`), `last_error`, `last_error_at` and the allowed `modes` (and `intervals` for Global). Unknown fields and bodies over 8 KB are refused. Enabling a switch requires a push URL.

`push_url` is sealed at rest and every read returns `"••••••••"`. Send the marker back to keep the stored URL; a marker with no stored URL returns `400`. A push URL follows the same address rules as Notification Channels: no loopback, link-local, metadata or Tailscale service addresses, and plain HTTP only to a private LAN address. Errors and logs never include the URL or its token.

Each mode speaks its monitor's own protocol:

- `healthchecks`: `POST` with a plain-text summary of at most 10 KB; `/start` is appended when a Job's Backup Run starts and `/fail` when unhealthy. A `200` answer of `OK (not found)` or `OK (rate limited)` (any `OK (…)` answer) counts as a delivery error.
- `uptime_kuma`: `GET` with `status=up` or `status=down` and `msg` (at most 250 characters) set in the query; other query keys and the path are left as entered.
- `generic`: `GET` the URL exactly as entered, only when healthy. Unhealthy check-ins are always withheld.

Every request times out after 10 seconds and is retried once after 3 seconds on a timeout, a network error or a `5xx`, never on a `4xx`. Check-ins never delay a Backup Run. Error text that Vault stores or returns is cut to 256 printable bytes, and a monitor's own reply text is never echoed.

The Global switch checks in about 30 seconds after the daemon starts, then every `interval`. It reports unhealthy when an enabled, scheduled, local Job is overdue (a Job that has never succeeded is overdue a day after its first scheduled run), its newest decisive run failed without acknowledgement and with no retry pending, a Destination one of those Jobs uses has an open breaker or a failed health check (an open breaker only, for a Destination with `health_check_on_demand`), or an unacknowledged critical Anomaly is open. Disabled, manual-only, Imported History and replicated Jobs, warning Anomalies, `server_key_at_risk` and `restore_drill_failed` never count; Partial Backups count only with `treat_partial_unhealthy`. With `withhold_unhealthy`, Vault skips an unhealthy check-in instead of sending an explicit fail. If the switch's settings cannot be read, Vault records a `delivery_error` and tries again after 1 minute, doubling up to the interval.

A Job's switch reports healthy after a successful scheduled or manual Backup Run, and fail after a Partial Backup (healthy with `partial_healthy`), a failure once retries are used up, a stall-cancelled run with no retry pending, or a retry that is skipped with none left. A skipped first attempt and an operator's cancel send nothing; after `/start`, Healthchecks.io then alerts when its grace time runs out.

A Test Ping always sends the healthy signal and returns `200` with `ok`, `sent`, `status_code` and `latency_ms`, or `502` with the same fields and `error`. It does not change `last_status`. A switch whose URL this server's `vault.key` cannot open returns `409` (Credentials Locked). A failed check-in records `delivery_error` and writes one Activity Log warning per switch per hour.

## Discovery

| Method | Endpoint                    | Description                                                                                                                                                    |
| ------ | --------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| GET    | `/browse?path=…`            | Browse filesystem paths. Vault permits only paths that pass the safepath check, such as paths under `/mnt`                                                     |
| GET    | `/path-exists?path=…`       | Safepath-gated `os.Stat` (used by the Folder picker for staleness)                                                                                             |
| GET    | `/containers`               | Discover Docker containers                                                                                                                                     |
| GET    | `/containers/{name}/mounts` | Bind mounts of a container, each with Vault's decision to include or skip it                                                                                   |
| GET    | `/vms`                      | Find libvirt VMs. Each item has `disk_format` (`qcow2`, `raw`, `mixed`, or `unknown`) and `supports_incremental` (qcow2 only) in `settings`                    |
| GET    | `/folders`                  | Discover folder presets (engine-known paths)                                                                                                                   |
| GET    | `/plugins`                  | Discover installed Unraid plugins                                                                                                                              |
| GET    | `/zfs`                      | Discover ZFS datasets                                                                                                                                          |
| GET    | `/presets/exclusions`       | Per-container exclusion presets (`paths`), plus advisory `notes`/`warnings` for some apps (e.g. Immich DB)                                                     |
| GET    | `/presets/flash`            | Flash Drive Backup scopes (`scopes`, `default_scope`), the safety exclusions every Flash Drive Backup applies (`safety_exclusions`) and `logs_pattern`         |
| GET    | `/icons/{type}/{name}`      | Icon for a `container` or `vm` (PNG, JPEG, GIF or WebP up to 2 MiB; 404 when none). Read-only and confined to Unraid's icon directories and Vault's icon cache |

Container, VM and Job item listings carry `has_icon`, which is `true` only when this endpoint would serve an icon, so the UI requests no icon that is missing (#939). A container whose icon Unraid has not cached yet (its Docker page downloads icons lazily) starts with `has_icon: false`. The daemon then downloads the icon named by the container's `net.unraid.docker.icon` label, or its dockerMan template's `<Icon>`, in the background, and `has_icon` becomes `true` on a later listing (#949). Downloads use `https` only, refuse loopback, private, link-local, multicast and unspecified addresses (redirects included, at most 3), take at most 10 seconds and 2 MiB, keep only PNG, JPEG, GIF or WebP content, and are cached in RAM under `/var/local/vault/icons`. A failed download is retried after an hour. Replicas never download icons and report `has_icon: false`.

## Ignored Items

Operators can mark specific discovered containers or VMs as Ignored Items (#834) so they are excluded from backup protection tracking, unprotected warnings, and `auto_include_containers`. Adding an Ignored Item to a Job automatically removes it from `ignored_items` inside the Job mutation transaction.

| Method | Endpoint                       | Description                                                                                                                                                                  |
| ------ | ------------------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| GET    | `/ignored-items`               | List all persisted Ignored Items (`[{item_type, item_name, created_at}]`), ordered by `item_type`, `item_name`                                                               |
| POST   | `/ignored-items`               | Idempotently ignore a container or VM (`{item_type: "container" \| "vm", item_name: "..."}`). Returns `201` on insert, `200` if already ignored. Blocked on replicas (`403`) |
| DELETE | `/ignored-items/{type}/{name}` | Remove an Ignored Item (`type` is `container` or `vm`; `404` when not present). Blocked on replicas (`403`)                                                                  |

## Activity Logs

| Method | Endpoint                                 | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| ------ | ---------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| GET    | `/activity?limit=N`                      | Get activity log entries. The maximum `limit` is 1000. `run_gone` shows that the run log no longer exists                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| GET    | `/activity/count`                        | Count every activity log entry, across all categories, as `{"count": N}`. The Logs page shows it before a purge. Read-only replicas serve it too                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| DELETE | `/activity`                              | Purge all activity log entries (irreversible)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| GET    | `/runs/{runId}`                          | One backup/restore run with its status and item counters, however old. Replication reads it for a run outside the newest page of a job's history. Vault returns `404` for an unknown run and `400` for an invalid run ID                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| GET    | `/runs/{runId}/logs?after=<id>&limit=N`  | Get a run log, from oldest to newest. Use `?after=<id>` for newer lines. Vault limits `?limit=N` to 1 through 1000. Vault returns `404` for an unknown run. An invalid run ID, negative `after`, or nonpositive `limit` returns `400`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| GET    | `/runs/logs?ids=1,2,3&tail=true&limit=N` | Get the newest `limit` lines of several run logs in one request, each from oldest to newest, as `{"runs": {"<id>": {"entries": [...], "last_id": N}}, "remaining_ids": [...]}`. The Logs page uses it once per activity page. Vault leaves out unknown runs and returns empty `entries` for a run with no lines. One response holds at most 50,000 lines: Vault adds whole runs in ascending ID order while they fit and lists the runs it left out in `remaining_ids` (empty when none), which the client requests next. `ids` takes 1 to 200 positive run IDs; `limit` is 1 through 1000 (default 500). More than 200 IDs, a missing, non-numeric or nonpositive ID, a nonpositive `limit`, or `tail=false` returns `400` |

Run log durations keep sub-second precision: messages show `<1s`, `2.4s`, or `1m5s`, and the structured `data` carries `duration_ms` beside the existing `duration_seconds`. A transfer rate is only reported for operations that take at least one second. Vault shows a rate only if `size_bytes` is positive. A run of at least one second that moved data sets `data.throughput_bytes_per_sec`. A shorter run that moved data says `throughput not calculated: duration below 1.0s` and sets `data.throughput_not_calculated`. A zero-byte run omits both fields. The web UI and notification messages apply the same one-second rule.

Each backup and restore run log also records:

- **Run details**: one line with the job name and ID, run ID, destination name and storage type, item count, and (restores) the restore point ID.
- **Phase lines**: one line per stage per item, for example `Phase upload completed for appdata in 4m12s`, with `data.phase`, `data.item_name`, `data.duration_ms`, and byte fields where measured. Backup stages are `stage`, `upload`, `dedup store`, and `verify`. Classic restore stages are `download` and `extract`. Deduplicated restore stages are `open repository` and `restore`. A failed stage logs `Phase <name> failed for <item> after <duration>` at error level, which shows where the operation stopped.
- **Retries**: each recovered storage failure (a retried request, a resumed stream, or a restarted download part) is a warning line naming the operation, the object's file name, and the attempt, for example `Transient storage error on ReadRange data.tar.zst (attempt 2/5), retrying: connection reset`. Error text is redacted: credentials are masked and URLs are cut to scheme and host. After 20 warning lines, Vault logs "further storage retry events suppressed" once. It continues to count all retries.
- **Measured bytes**, each under its own field: `stored_bytes` (what landed on the destination), `bytes_uploaded` (including retried attempts), `logical_bytes` and `duplicate_chunks` (deduplicated backups), `bytes_read` (read back from storage), `files_restored`, `retries`, and `resumes`. Verification lines include the bytes read and the time taken.
- **Summary totals**: `read=`, `retries=`, and `transient_errors=` are appended to the final line when storage was read or retried. Restore summaries also name the job and destination.

A restore of selected files reports the size it actually wrote (`size_source: "restored"`). A whole-item restore keeps reporting the size recorded at backup time (`size_source: "recorded item size"`).

## History

| Method | Endpoint                   | Description                                                |
| ------ | -------------------------- | ---------------------------------------------------------- |
| GET    | `/history?limit_per_job=N` | Newest runs of every Job                                   |
| GET    | `/history/trend`           | Backup size, average duration or runs over time. See below |
| DELETE | `/history`                 | Purge all job run history records (irreversible)           |
| POST   | `/runs/ack`                | Acknowledge reviewed backup or restore runs on a primary   |

Three requests list runs, newest first:

- `GET /history?limit_per_job=N` returns the newest N runs of every job (1 to 1,000, default 200).
- `GET /history?limit=N` returns the newest N runs on the server, whichever jobs they belong to (1 to 1,000).
- `GET /jobs/{id}/history` returns the runs of one job.

`limit` and `limit_per_job` together return `400`, as does a value that is not a positive integer. Vault lowers a larger value to 1,000.

`GET /history/trend?period=P&metric=M` returns `{"period", "bucket", "metric", "points"}`. `period` is `7d`, `5w` (today and the 35 days before it), `30d` (default), `90d`, `6m`, or `1y`. The metrics are:

- `size` (default): the stored bytes per bucket, in total and per category.
- `duration`: the average run duration and the number of runs per bucket.
- `runs`: one point for each Backup Run that made a backup, with `start`, `job_id`, `status`, and `total_bytes`. Partial Backups and runs that stored nothing new are included. Restore Runs and failed, skipped, or cancelled runs are not.

Buckets of `size` and `duration` are UTC days or weeks. Use `runs` to group by a local day.

Run records include `acknowledged_at`, `acknowledged_by`, and `acknowledge_reason`. These fields are null until an acknowledgement is recorded. The run's original outcome remains in the same record.

To acknowledge runs, send `{"ids":[12,34],"reason":"Reviewed"}`. Supply 1 to 1,000 positive run IDs and an optional reason of up to 500 characters. Vault acknowledges failed, error, cancelled, skipped, and partial runs. The response is `{"acknowledged":2,"skipped":0}`. Counts are based on unique IDs. Missing, ineligible, and previously acknowledged runs count as skipped. Invalid JSON returns `400`, invalid field values return `422`, and replicas return `403`.

### Per-item run results

A Job Run's `log` field (returned by `GET /jobs/{id}/history`, `GET /history`, `GET /runs/{runId}`, and MCP `get_job_history`) stores the per-item outcomes as a JSON-encoded array of objects. Runs that terminate before processing items (such as a missing encryption passphrase, a failed pre-script, an adaptive skip, zero backup items processed, or an internal panic) store a plain-text message in `log` instead; a run cancelled before any item finishes stores `"null"`. Consumers should parse `log` as JSON and fall back to plain text when it is not a JSON array.

#### Backup Run item fields

| Field                      | Type             | When present                                                                                                                      | Description                                                                                                                                                                             |
| -------------------------- | ---------------- | --------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `name`                     | string           | Always                                                                                                                            | Backup Item name (container, VM, folder/flash path, plugin, or ZFS dataset).                                                                                                            |
| `type`                     | string           | Always                                                                                                                            | Item type (`container`, `vm`, `folder`, `plugin`, or `zfs`; Flash Drive Backups use `folder` with `"preset": "flash"` in `settings`).                                                   |
| `item_id`                  | string           | Normal Backup Items (omitted on synthetic restart-failure entries for Coordinate stop/start only containers)                      | Saved item identifier from the Job Item.                                                                                                                                                |
| `settings`                 | string           | Normal Backup Items (omitted on synthetic restart-failure entries)                                                                | JSON-encoded per-item settings string from the Job Item.                                                                                                                                |
| `status`                   | string           | Always                                                                                                                            | `"ok"` when the item's backup succeeded (even when `skipped_files` or `database_dump.error` is set), or `"failed"` when stopping, staging, backing up, uploading, or restarting failed. |
| `size_bytes`               | integer          | When the item was backed up (`status: "ok"`, retained if a later restart failure flips `status` to `"failed"`)                    | Total archived bytes across the item's files.                                                                                                                                           |
| `error`                    | string           | When `status` is `"failed"`                                                                                                       | Failure message. Joined with any post-backup container restart error when both occur.                                                                                                   |
| `verified`                 | boolean          | When `status` is `"ok"` and the Job has `verify_backup` enabled                                                                   | `true` when post-upload verification passed. Informational only.                                                                                                                        |
| `unchanged`                | boolean          | When `status` is `"ok"` and the engine captured no changed content since the chain parent                                         | `true` when nothing changed. Item `status` remains `"ok"`; informational only.                                                                                                          |
| `skipped_files`            | array of strings | When `status` is `"ok"` and the engine could not archive one or more unreadable files                                             | Paths skipped by the engine. Item `status` remains `"ok"`, but a non-empty list makes the Backup Run `partial`.                                                                         |
| `database_dump`            | object           | When the item requested a Database Dump or ran SQLite Online Backup                                                               | Database Dump outcome object (fields below). A non-empty `database_dump.error` makes the Backup Run `partial` while item `status` remains `"ok"`.                                       |
| `snapshot_mode`            | string           | Container items evaluated by Snapshot-and-Resume or managed by a Container Group / `stop_all` batch                               | `"zfs"`, `"btrfs"`, `"fallback"`, or `"disabled"`. Informational only; `"fallback"` never makes a run `partial`.                                                                        |
| `snapshot_fallback_reason` | string           | Container items when `snapshot_mode` is `"fallback"` and a reason was recorded                                                    | Why Snapshot-and-Resume fell back to stop-and-archive. Informational only.                                                                                                              |
| `container_downtime_ms`    | integer          | Container items when stop-to-start downtime was measured                                                                          | Milliseconds the container was stopped during the backup. Informational only.                                                                                                           |
| `container_group`          | string           | Container items belonging to a Container Group                                                                                    | Name of the Container Group that stopped and started the container together. Informational only.                                                                                        |
| `auto_update`              | object           | Container items evaluated by post-backup container auto-update                                                                    | Auto-update outcome object (fields below). Informational only; never changes item `status` or Backup Run `status`.                                                                      |
| `zfs_dataset`              | string           | ZFS items when `status` is `"ok"` and `settings.dataset` is set                                                                   | ZFS dataset name backed up. Informational only.                                                                                                                                         |
| `zfs_snapshot`             | string           | ZFS items when `status` is `"ok"` and the engine created a snapshot                                                               | Snapshot name recorded as the parent for subsequent incremental or differential runs. Informational only.                                                                               |
| `zfs_backup_type`          | string           | ZFS items when `status` is `"ok"` and the engine reported it                                                                      | Actual ZFS backup type performed (`"full"`, `"incremental"`, or `"differential"`). Informational only.                                                                                  |
| `vm_checkpoint`            | string           | VM items when `status` is `"ok"` and libvirt created a checkpoint                                                                 | Libvirt checkpoint name recorded for subsequent incremental or differential runs. Informational only.                                                                                   |
| `vm_backup_type`           | string           | VM items when `status` is `"ok"` and the engine reported it                                                                       | Actual VM backup type performed (`"full"`, `"incremental"`, or `"differential"`). Informational only.                                                                                   |
| `vm_forced_poweroff`       | object           | Cold VM items when graceful shutdown timed out with `vm_shutdown_failure_policy: "force"` (on both `"ok"` and `"failed"` entries) | Object with `timeout_seconds` (integer) and `reason` (string). Emits a `vm.forced_poweroff` notification; does not by itself make the run `partial`.                                    |
| `vm_shutdown_aborted`      | object           | Cold VM items when graceful shutdown timed out with `vm_shutdown_failure_policy: "abort"` (item `status` is `"failed"`)           | Object with `timeout_seconds` (integer), `final_state` (string), `restarted` (boolean), and optional `restore_error` (string).                                                          |

**`database_dump` object fields:**

| Field                | Type             | When present     | Description                                                                                                                    |
| -------------------- | ---------------- | ---------------- | ------------------------------------------------------------------------------------------------------------------------------ |
| `captured`           | boolean          | Always           | `true` when a validated dump (and its metadata) is stored in the Restore Point.                                                |
| `kind`               | string           | Always           | Engine kind: `"postgres"`, `"mysql"`, `"mariadb"`, `"mongodb"`, `"redis"`, `"valkey"`, `"sqlite"`, or `""` if undetermined.    |
| `uncompressed_bytes` | integer          | Always           | Uncompressed dump size in bytes as produced by the engine (summed across databases for SQLite Online Backup).                  |
| `validated`          | boolean          | Always           | `true` when the dump passed engine validation checks with no failures.                                                         |
| `oplog`              | boolean          | Always           | `true` when a MongoDB dump captured the oplog (`--oplog`); `false` for all other engines.                                      |
| `error`              | string           | When dump failed | Sanitised failure reason. Presence makes the Backup Run `partial` while item `status` remains `"ok"`.                          |
| `warnings`           | array of strings | When non-empty   | Informational warnings (for example SQLite databases stored on `/mnt/user`). Does not by itself make the Backup Run `partial`. |

**`auto_update` object fields:**

| Field            | Type    | When present                        | Description                                                                         |
| ---------------- | ------- | ----------------------------------- | ----------------------------------------------------------------------------------- |
| `status`         | string  | Always                              | One of `"updated"`, `"up_to_date"`, `"skipped"`, `"rolled_back"`, or `"failed"`.    |
| `reason`         | string  | On skips (when recorded)            | Why the container was skipped.                                                      |
| `error`          | string  | On rollbacks and failures           | Why the update failed or rolled back.                                               |
| `old_digest`     | string  | When digests were resolved          | Short `sha256:` digest of the previous image.                                       |
| `new_digest`     | string  | When digests were resolved          | Short `sha256:` digest of the candidate or new image.                               |
| `retained_image` | string  | When the previous image is retained | Short ID of the previous image kept until the container's next successful update.   |
| `container_down` | boolean | Only when `true`                    | `true` when the container was left not running after an update or rollback failure. |

#### Restore Run item fields

Restore Runs store a JSON array in `log` with `name` (string), `type` (string), `status` (`"ok"`, `"failed"`, `"cancelled"`, or `"not_attempted"` for items not started after an operator stops the restore), `duration` (string, omitted on `not_attempted`), `size_bytes` (integer, on `"ok"` when size is known), `error` (string, on `"failed"`), `readiness_checks` (array of strings, on approved Restore Requests), and `vm_readiness` (object on VM restores with `startup`, `running`, `cleanup_stop`, `application_health`, and optional `guest_check`, `guest_outcome`, `tcp_port`).

#### Mapping per-item results to Backup Run status

For a Backup Run that was not cancelled, Vault classifies the run's `status` from the per-item results:

- **`completed`**: Every attempted item has `status: "ok"`, no item has `skipped_files`, and no item has `database_dump.error`.
- **`partial`**: At least one item succeeded (`items_done > 0`), and at least one of the following holds:
  - one or more items have `status: "failed"` (including a stop failure, backup/upload failure, cold VM shutdown abort, or a container Vault could not restart — including a Coordinate stop/start only container left stopped),
  - one or more `"ok"` items have a non-empty `skipped_files` array, or
  - one or more `"ok"` items have a non-empty `database_dump.error`.
- **`failed`**: One or more items failed and zero items succeeded (`items_done == 0`), or zero items were processed even though items were configured (for example every remaining container was Coordinate stop/start only).
- **`cancelled`**: The run was stopped by operator cancellation or the no-progress stall watchdog.

All other fields — including `verified`, `unchanged`, `database_dump.warnings` (without `database_dump.error`), `snapshot_mode` / `snapshot_fallback_reason` (fallback), `container_downtime_ms`, `container_group`, `auto_update` (even `rolled_back` or `failed`), `zfs_*`, `vm_checkpoint`, `vm_backup_type`, and `vm_forced_poweroff` — are informational on the run record and never by themselves make a Backup Run `partial` or `failed`.

#### Example Backup Run `log` array

```json
[
  {
    "name": "immich-postgres",
    "type": "container",
    "item_id": "immich-postgres",
    "settings": "{\"database_dump\":true,\"group\":\"immich\"}",
    "status": "ok",
    "size_bytes": 52428800,
    "verified": true,
    "container_group": "immich",
    "snapshot_mode": "zfs",
    "container_downtime_ms": 1850,
    "database_dump": {
      "captured": false,
      "kind": "postgres",
      "uncompressed_bytes": 0,
      "validated": false,
      "oplog": false,
      "error": "pg_dump: connection refused"
    }
  },
  {
    "name": "Flash Drive",
    "type": "folder",
    "item_id": "flash",
    "settings": "{\"preset\":\"flash\",\"flash_scope\":\"full\"}",
    "status": "ok",
    "size_bytes": 314572800,
    "skipped_files": ["/boot/config/corrupt.bin"]
  },
  {
    "name": "plex",
    "type": "container",
    "item_id": "plex",
    "settings": "{}",
    "status": "ok",
    "size_bytes": 10485760,
    "snapshot_mode": "fallback",
    "snapshot_fallback_reason": "/mnt/user/appdata/plex spans 2 disks or pools",
    "container_downtime_ms": 14200,
    "auto_update": {
      "status": "updated",
      "old_digest": "sha256:aaaaaaaaaaaa",
      "new_digest": "sha256:bbbbbbbbbbbb",
      "retained_image": "111111111111"
    }
  }
]
```

Vault masks secrets in storage responses. Send the masked value to keep the stored secret on update. If you change a connection field in this list, enter the secret again.

| Storage type          | Connection fields                                                                         |
| --------------------- | ----------------------------------------------------------------------------------------- |
| SFTP                  | `host`, `port`, `host_key`, `known_hosts_file`                                            |
| SMB                   | `host`, `port`                                                                            |
| WebDAV                | The scheme, host, and port of `url`, and `insecure_skip_verify`                           |
| S3                    | `endpoint`, `bucket`, `region`                                                            |
| Google Drive          | `client_id`                                                                               |
| Proxmox Backup Server | `host`, `port`, `datastore`, `username`, `fingerprint`, `ca_cert`, `insecure_skip_verify` |

`POST /storage/test` accepts an optional `id` to test an edit. It uses the same rule for stored secrets. Without `id`, Vault rejects a masked secret.

`POST /storage/detect-dedup` takes the same `{id?, type, config}` body and reports whether the storage holds a deduplicated repository: `{"dedup_repository": true|false}`. Disaster Recovery Step 1 calls it before it saves its connection. The check is read-only: it looks for `_vault/repo.json`, which a deduplicated repository always has, and writes nothing. Vault returns `400` for an invalid request or config, `404` for an unknown `id`, `502` with the storage error when the storage cannot be read, and `504` when the check times out. A failed check never reports `false`.

## Anomalies

| Method | Endpoint              | Description                                                                          |
| ------ | --------------------- | ------------------------------------------------------------------------------------ |
| GET    | `/anomalies`          | List anomalies as `{"anomalies": [...], "next_cursor": ""}`                          |
| GET    | `/anomalies/{id}`     | Read one anomaly                                                                     |
| POST   | `/anomalies/{id}/ack` | Close one open anomaly with `{"action": "dismiss"}` or `{"action": "mark_expected"}` |
| POST   | `/anomalies/ack-bulk` | The same for `ids`. The response is `{"acknowledged": N, "skipped": N}`              |

`GET /anomalies` accepts `state` (`open`, `acknowledged`, `resolved`, `expected`; more than one with commas, or `all` for every state), `severity`, `scope_kind`, `scope_id`, `since` (RFC 3339, or relative such as `-30d`), `limit` (1 to 500, default 100), `order=id`, and `cursor`. With `order=id`, send `next_cursor` as `cursor` to get the next page. Without `state` it lists open anomalies only. A reason can have up to 500 characters.

## Mounts

| Method | Endpoint               | Description                 |
| ------ | ---------------------- | --------------------------- |
| GET    | `/mounts`              | List mounted Restore Points |
| GET    | `/mounts/{id}`         | Get one mount               |
| POST   | `/mounts/{id}/unmount` | Unmount a Restore Point     |

A Restore Point is still mounted when some of its Backup Items cannot be read. The mount is then `active`, its `error` names the items it does not show, and the activity log has a warning. The `error` of an `active` mount also names the Classic Backup Items of the same Restore Point, which a mount never shows. For an older imported Restore Point that does not record which items succeeded, it names the ones that the backup may also hold. That is not a fault, so the activity log does not mention it. The Restore page shows this text as a warning.

## Replication

A replication source's `schedule` field takes the same cron expressions as a job's (see [Jobs](#jobs)); an empty string means the source is only synced on demand.

On a `vault replica`, you can create, edit, test, and sync a source. The replica returns `403` if you try to delete a source. The replica also refuses these operations:

- Storage garbage collection and orphan deletion
- Import
- Circuit breaker closure
- Forced storage destination deletion and backup file deletion
- History and activity purges, and run acknowledgement
- Anomaly acknowledgement

A sync copies only jobs with `source_id` set to `0` on the remote server. These jobs originated on that server. Vault skips jobs that the remote server copied from another source. To receive those jobs, add their origin server as a source.

For each copied restore point, Vault records a completed backup run with the original backup date. The run appears in History, and the point appears in the job's restore points. A replicated job has no configured items. Give `item_name` and `item_type` in a restore request.

Vault records `partial` if the remote backup was unsuccessful or incomplete. Otherwise it records `success`. If the remote server cannot list run history, Vault uses only the failures on the restore point.

Vault links an incremental or differential point to the local copy of the backup that it depends on. If Vault did not copy that backup, Vault does not record the dependent point.

If Vault cannot download or record a point, the sync ends as `partial`. If Vault records nothing, the sync ends as `failed`. `last_sync_error` names the first job that failed and why. Vault updates `last_sync_success_at` only on `success`. A later sync retries the failed copy.

If the source has no `storage_dest_id`, Vault selects the first storage destination that supports `replication`. The first sync saves that choice. Each sync assigns that destination to replicated jobs from this source that have no destination.

A sync does not copy the remote `_vault/packs` store. If a restore point uses deduplication manifests, Vault reports an error and does not download its files. Vault can copy classic backups, such as VM and ZFS backups, from a deduplicated destination.

Vault stops a download if response headers or an individual read take two minutes. Time spent writing to local storage does not count. Vault has no limit on the total download time.

If the server refuses a request, Vault shows the HTTP status and the JSON `error` message. Vault removes control characters and limits the message to 200 characters.

| Method | Endpoint                 | Description                   |
| ------ | ------------------------ | ----------------------------- |
| GET    | `/replication`           | List replication sources      |
| POST   | `/replication`           | Create replication source     |
| POST   | `/replication/test-url`  | Test a replication URL        |
| GET    | `/replication/{id}`      | Get replication source        |
| PUT    | `/replication/{id}`      | Update replication source     |
| DELETE | `/replication/{id}`      | Delete replication source     |
| POST   | `/replication/{id}/test` | Test replication connection   |
| POST   | `/replication/{id}/sync` | Start replication immediately |
| GET    | `/replication/{id}/jobs` | List replicated jobs          |

Responses never contain a source's API key: `config` shows `••••••••` instead, and `credentials_locked` is `true` when this server's `vault.key` cannot open it. On update, omitted fields keep their stored values, an omitted, blank or masked `api_key` keeps the stored key, and a new value replaces it. Changing `url` requires sending the key again, so a stored key only goes to the server it was entered for. `warning` is set when the source uses plain HTTP to another machine. Plain HTTP stays allowed, so use it only on a network you trust.

## Recovery

| Method | Endpoint                                   | Description                                                                                                      |
| ------ | ------------------------------------------ | ---------------------------------------------------------------------------------------------------------------- |
| GET    | `/recovery/catalog`                        | List recorded Job and Restore Point metadata (daemon mode, available to AI Agent Keys)                           |
| GET    | `/recovery/restore-points`                 | Find Restore Points across Jobs and check recorded Backup Item membership                                        |
| GET    | `/recovery/restore-points/{rpid}/evidence` | Inspect one Backup Item at a Restore Point                                                                       |
| GET    | `/recovery/plan`                           | Get the recovery plan and item status for each step. A step has status `warning` if an item has no restore point |
| GET    | `/recovery/drills`                         | Restore Drill status per DB-backed Backup Item and the running drill. See [Restore Drills](#restore-drills)      |
| POST   | `/recovery/drill-targets`                  | Designate a container as a Drill Target (#856). See [Drill Targets](#drill-targets)                              |
| DELETE | `/recovery/drill-targets/{id}`             | Remove a Drill Target (#856)                                                                                     |
| GET    | `/recovery/drill-targets/candidates`       | List database containers with whether each can be a Drill Target, and why not (#856)                             |
| GET    | `/recovery/path-audit`                     | Find job and item paths that do not exist on this server. The Recover Vault wizard uses this operation           |
| POST   | `/recovery/path-remap`                     | Rewrite audited paths to new locations; refuses a folder that another Deduplicated Destination uses              |
| POST   | `/recovery/kit`                            | Download the Disaster Recovery Kit ZIP. See [Disaster Recovery Kit](#disaster-recovery-kit)                      |

### Disaster Recovery Kit

`POST /recovery/kit` takes `{"include_server_key": false}` (an empty body means `false`; other fields are refused with `400`) and returns `application/zip` with `Cache-Control: no-store` and `Content-Disposition: attachment; filename="vault-dr-kit-<host>-<YYYY-MM-DD>.zip"`. Read-only replicas and AI Agent Keys get `403`.

The ZIP always holds `recovery-guide.html`, `recovery-manifest.json`, `README.txt`, and one `templates/destination-<id>-<type>.json` per S3, SFTP, SMB, WebDAV or Google Drive Destination. The manifest has `format_version`, `server` (`hostname`, `unraid_version`, `vault_version`, `exported_at`, `server_key_fingerprint`, `backup_passphrase_configured`, `server_key_included`), `destinations` (`name`, `type`, `deduplicated`, `database_backup`, `details`, `secrets_needed`, `recover_template`, `template_file`, `recover_command`), `jobs` (`name`, `enabled`, `schedule`, `destination`, `items`, `latest_restore_point` with the `destination` it is stored on, and `restore_point_destinations`, every Destination still holding the Job's Restore Points) and `steps`. Destination details come from an allowlist of non-secret fields per backend; URLs keep only scheme, host and path, and an S3 endpoint saved without a scheme gets `https://` as the adapter adds it. Secrets appear only as the `<ENTER_SECRET>` placeholder in templates. A URL whose login is in it keeps its user name (WebDAV) and asks for the password; a URL Vault cannot open with this server's `vault.key` becomes a placeholder and is listed in `secrets_needed`.

With `"include_server_key": true` the ZIP also holds `vault.key` and `SECURITY-WARNING.txt` at its root. That request is local only (`403` over an API key) and shares the 5-per-minute limit of `GET /settings/server-key` (`429` past it); with no server key loaded it answers `503`. After the daemon has sent the ZIP, Vault records the `vault.key` copy, which clears `server_key_at_risk`. Every export the daemon has sent sets the `dr_kit_exported_at` setting (RFC 3339, UTC) and `server_key_fingerprint`; neither can be changed through `PUT /settings`. "Sent" means the daemon finished writing the response: an export still counts if the client then disconnects, the Unraid proxy fails, or the browser blocks the download, as with `GET /settings/server-key`.

### Restore Drills

A Restore Drill reads the backup's own file list for every Backup Item of a Restore Point that recorded a Database Dump, restores only the databases it lists (and their sidecars) into a Vault-owned `0700` staging directory, and checks each database read-only on the host. An item passes only when every database the backup recorded was restored and passed. SQLite databases get `PRAGMA integrity_check` (`quick_check` above 1 GiB, 5 minutes per database). PostgreSQL, MySQL, MariaDB, MongoDB, Redis and Valkey Database Dumps are replayed into a throwaway container started from the backed-up image, with no network, and removed with its volumes afterwards; the image is never pulled. A drill never writes to the Destination, never starts, stops or recreates the backed-up container or VM, and never opens a network connection. Its staging directory is removed when it ends, and at daemon start. See [ADR 0016](adr/0016-restore-drills.md).

Starting a drill answers `202` with the run record (`status: "running"`). A second drill while one runs answers `409` with `{"code": "restore_drill_running"}`, and any start while Restore Drills are turned off (`restore_drills_enabled` is `false`, #855) answers `409` with `{"code": "restore_drills_disabled"}`; a Restore Point with no Database Dumps, or imported AppData Backup history, answers `422`; another Job's Restore Point answers `404`; a draining daemon answers `503`. Read-only replicas refuse the `POST` routes with `403`, and AI Agent Keys are refused on every drill route.

A run record has `id`, `job_id`, `restore_point_id` (null once the Restore Point is deleted), `restore_point_created_at`, `trigger` (`manual` or `scheduled`), `status` (`running`, `passed`, `partial`, `failed`, `skipped`, `cancelled`), `started_at`, `completed_at`, `duration_ms`, `summary`, `items_total`, `items_passed`, `items_failed`, `items_skipped`, and, from `GET /jobs/{id}/drills/{drid}`, `items`. Each item has `item_name`, `db_engine`, `status` (`passed`, `failed`, `incomplete`, `skipped`, `skipped_image_missing`, `cancelled`; `incomplete` means some databases were checked but not all, and counts towards `items_skipped`), `duration_ms`, `probe_detail` and `error_summary`, plus `image_ref`, `used_tag_fallback`, `oom_killed`, `custom_image`, `designated_container` (the Drill Target the dump was replayed into, or empty) and `target_changed` (whether the drill emptied that target's data) for drill kinds that use a container. Text fields are capped at 4 KiB and never contain the staging path.

The status is `passed` when every item passed, `failed` when none passed and one failed, `skipped` when nothing could be tested, `cancelled` when the drill was cancelled, timed out or interrupted, and `partial` otherwise. A drill with an `incomplete` item is never `passed`. History older than 90 days is pruned, except the latest passed and the latest failed result per Job, Backup Item and drill kind, and the latest drill in which every result of an item passed.

`GET /recovery/drills` returns `{"enabled": <bool>, "active": <run or null>, "items": [...], "jobs": [...], "drill_targets": [...]}`. `enabled` is the `restore_drills_enabled` setting (#855). `jobs` lists each Job that owns a listed item, once, as `job_id`, `job_name`, `enabled` and `drill_schedule`. Items whose latest Database Dump kind has no drill kind are left out, here and in the drill counts and step 6 of the health summary. Each item has `job_id`, `job_name`, `item_name`, `dump_kind`, `latest` and `last_passed` (each null or `drill_run_id`, `restore_point_id`, `restore_point_created_at`, `drilled_at`, `status`, `db_engine`, `probe_detail`, `error_summary`, and for a container drill `image_ref`, `used_tag_fallback`, `oom_killed`, `custom_image`, `designated_container` and `target_changed`, left out when empty or false) and, for an item drilled by more than one kind, `engines`. `latest` is the worst result of the item's latest drill; `last_passed` is from the latest drill in which every result of the item passed.

`skipped_image_missing` means the image the backup recorded is not on this server; drills never download images. `used_tag_fallback` means the recorded image ID was gone and the local image with the recorded tag was used. `oom_killed` means the throwaway container ran out of memory. `custom_image` (also on each item of a run record) means the drill used the custom drill image chosen for the container item (#855): a Job container item's `settings.drill_image`, an image name such as `postgres:17` or an image ID of at most 255 characters, set only on a container item. A Job save with any other value answers `400`. When the drill runs, the image must already be on the server and be an image of the dump's database, by its name or a local tag; otherwise the item is `skipped_image_missing` and says why. The drill container keeps the same isolation. Settings `drill_container_memory_mib` (default `1024`, `256`–`8192`) and `drill_container_timeout_minutes` (default `10`, `2`–`60`, per database) set the container limits; other values answer `400`. Each container also gets 1 CPU, 256 processes and no swap.

#### Drill Targets

A Drill Target (#856) is an existing container a Restore Drill replays a Database Dump into, instead of a throwaway Drill Container. Every drill into it replaces its data. `drill_targets` in `GET /recovery/drills` lists them, each with `id`, `container_name`, `container_id` (when it was designated), `db_kind`, `confirmed_at` and `created_at`.

`POST /recovery/drill-targets` takes `{"container_name": "pg-drill", "db_kind": "postgres", "confirm": true}` and answers `201` with the target as stored. `confirm` must be `true` (`400` otherwise), and `db_kind` one of `postgres`, `mysql`, `mariadb`, `mongodb`, `redis`, `valkey`. It answers `409` when a Job backs the container up (including one that adds it while Docker is checked; the database refuses either claim once the other is recorded) or it is already a target, and `422`, saying why, when the container does not exist or cannot be one: a container created with `--rm`, a server not listening on 127.0.0.1 (IPv6-only listeners included), a `host` or `container:` network mode, another database (MySQL and MariaDB, and Redis and Valkey, count as one), no readable credentials (a MySQL or MariaDB target needs a root password that is not random), data not on one writable bind mount or named volume, a server pointed at a config file Vault does not read (or, for MySQL and MariaDB, configuration mounted under `/etc/mysql` or at `/etc/my.cnf`), a server port Vault cannot parse (a port set through a shell variable included), a container that could control the host (privileged, `pid: host`, `SYS_ADMIN` or similar, or a mount reaching the Docker, containerd or libvirt socket, such as `/var/run`), a Redis or Valkey configuration file inside the data directory a drill empties, another writable bind mount or volume besides the data mount (read-only mounts and tmpfs are fine), a server that does not listen on loopback, a PostgreSQL socket moved elsewhere, another mount inside the data directory, a data directory at a share, pool or appdata root (such as `/mnt/user/appdata`) or outside where a restore writes, a data mount another container also mounts (it or a folder inside it), or one a backed-up container shares. A backed-up container shares the data when it mounts it, or a folder inside it, read-only or writable, or when it mounts a folder holding it writable (`/` and `/mnt/user` included). A read-only mount of a folder holding the data, such as a monitor's read-only `/`, does not count, and neither does a read-only mount that every Job backing that container up excludes. A writable one counts even when excluded. The reason names the mount, says whether it is writable, and gives where the container mounts it, a Redis or Valkey server with AOF on, or a throwaway Drill Container. `DELETE /recovery/drill-targets/{id}` answers `204`, `404`, or `409` while a running Restore Drill uses the target or an interrupted drill has not yet put it back. Both `POST` and the candidates list ask Docker and may take up to 30 seconds. Replicas answer `403` to `POST` and `DELETE`, and so do AI Agent Keys.

`GET /recovery/drill-targets/candidates` answers `{"available": <bool>, "candidates": [...]}`: each database container Docker reports, sorted by name, as `container_name`, `db_kind` (the database it runs), `eligible` and `reason` (why it cannot be a target, by the same checks as `POST`, or `it is already a drill target`; empty when eligible). It changes nothing. Without Docker, and on a replica, `available` is `false` and the list is empty; a Docker error answers `503`. AI Agent Keys get `403`.

A Job container item names one with `settings.drill_target` (a container name), only on a container item, never together with `drill_image`. A Job save answers `400` when the name is not a Drill Target, is the item itself, or is a target for another database, and when any container item is itself a Drill Target. Auto-include Jobs never add a Drill Target.

A drill into a target checks it again (a target recreated since it was designated is skipped), saves each network's endpoint settings (static IPv4 and IPv6 addresses, aliases, links, driver options, MAC address and gateway priority) as Docker reports them before stopping it, stops it if it runs, and disconnects it from every network, empties its data directory, places a Redis or Valkey snapshot, starts it with no network (it stops if one is attached) and replays and probes with the target's own credentials. Afterwards, whether it passed, failed, was cancelled or timed out, it stops the target, reconnects every network with its saved settings and starts it again if it was running. A step of that clean-up that fails makes the item `failed` and says which. A target that cannot be used makes the item `skipped`, saying why, and nothing on the target changes. That includes a target that is stopped when the drill starts and has a static address on a network whose MAC address Docker does not report for a stopped container (Docker 29 reports none): the item asks you to start it, since a reconnect without its MAC would give it a new one. A PostgreSQL or MongoDB target keeps its own admin login. Its own PostgreSQL user keeps its password and attributes, and a MongoDB replay leaves out the backup's users and roles. A MongoDB dump taken from a replica set with its oplog is `skipped` for a target, because the oplog cannot be replayed with those users left out. A MySQL or MariaDB target takes the backup's users and passwords, as a real restore would. The next drill sets it up again from its own environment. A target whose filesystem has less free space than twice the dump plus 1 GiB, counting the data it holds now, is `skipped`; a drill that brings it below 512 MiB free is stopped and `failed`. If the target does not stop after the drill, it is left disconnected and the item says so. Before changing the target, Vault writes how to put it back to a file in the flash config directory, and start-up finishes the job after a crash. `DELETE` answers `409` while that record is kept.

`PUT /jobs/{id}/drill-schedule` with `{"drill_schedule": "0 5 * * 0"}` sets only that field (#855), from the Disaster Recovery page: an empty string means manual drills only. It answers `200` with `job_id`, `job_name`, `enabled` and `drill_schedule`; `400` for a missing or invalid schedule, `404` for a missing Job and `422` for imported AppData Backup history. Replicas and AI Agent Keys are refused.

Setting `restore_drills_enabled` (default `true`) turns every Restore Drill off when `false`: manual starts answer `409`, scheduled drills do nothing, Job drill schedules are kept, and the health summary leaves drills out (no drill counts and no `first_restore_drill` step). Setting it back to `true` resumes them. Other values answer `400`.

A Job's `drill_schedule` runs drills with `trigger: "scheduled"` (#795). A due drill waits a random 0–10 minutes, then defers while a Backup Run or Restore Run is running on the Job's Destination (an Activity Log entry, a check every 10 minutes, skipped after 6 hours). It waits for a running drill instead of answering `409`. Missed times are not caught up at start-up, at most one scheduled drill per Job waits at a time, and read-only replicas schedule none. A finished drill sends `drill.failure` or `drill.success` (see [Notifications](#notifications)) and updates the `restore_drill_failed` Anomaly of each item: a failed result raises or refreshes a critical Anomaly, a fully passed item resolves it, and `skipped`, `skipped_image_missing`, `incomplete` and `cancelled` results leave it as it is. A cancelled drill sends no `drill.failure` and raises no Anomaly, even for an item that failed before the cancel. The Anomaly is also resolved within 5 minutes once its item leaves the Job or the Job is deleted. Its notification goes only to channels not subscribed to `drill.failure`, which already told them. Alerts and Anomaly details name a reason per failed item (`ran out of memory`, `could not read from the Destination`, `a database the backup recorded is missing`, `did not finish in time`, `Docker could not run the drill container`, `the database image is not on this server` or `restore or integrity check failed`); the drill's error text stays in `GET /jobs/{id}/drills/{drid}` and the Restore Drills card.

The WebSocket sends `restore_drill_started` (`drill_run_id`, `job_id`, `restore_point_id`, `items_total`) and `restore_drill_completed` (`drill_run_id`, `job_id`, `restore_point_id`, `status`, `items_passed`, `items_failed`, `items_skipped`). Each finished drill also writes an Activity Log entry in the `restore` category.

### Recovery catalog

`GET /recovery/catalog` returns the same data as the MCP tool `list_recovery_catalog`. Optional query parameters are `job_id` and `limit_per_job`. The default limit is 200 Restore Points per Job. The maximum is 1000. Each Job has a `truncated` flag.

The response contains Job IDs, names, enabled and replicated flags, Restore Point metadata and recorded item membership. Membership is `recorded` or `unknown`. Chain status describes recorded parent links. If the chain exceeds the catalog limit, Vault reports an unknown chain. Vault reads this catalog from the database. The catalog excludes storage paths, configuration and backup file contents.

### Backup Item evidence

In daemon mode, AI Agent Keys can use both Restore Point endpoints. Supply `item_type` (`folder`, `container` or `vm`) and the exact `item_name`. Discovery returns Restore Points in descending ID order with membership `confirmed`, `missing` or `unknown`. The default page size is 100 and the maximum is 200. Pass the response's `next_before_id` as `before_id` to read the next page. Older records can confirm a name without confirming its type.

Evidence for a selected point lists its Backup Chain from oldest to newest. Each step shows membership, whether restore uses its stored data and the result of a metadata probe for required data. For container Restore Points, Recovery Evidence and chain steps also report `image_format` (`digest` or `archive`) and `image_digest` when recorded; classic digest-only points require `image_ref.json` (or `image_ref.json.age`) instead of `image.tar`, and approved container restore review surfaces the same `image_format`, `image_digest`, and `pin_saved_image` effect. Deduplicated restore uses the selected point's manifest. An imported deduplicated point without a recorded parent uses its complete manifest. Vault checks the repository header and the pack range for the manifest using the local chunk index. Classic evidence checks the recorded item directory or object metadata. VM disk evidence requires a recorded object inventory. Classic Docker volume coverage is unknown without an object inventory and volume manifest. Vault reads the saved configuration and checks the volume archives during operator review. Vault reports `unknown` if a probe cannot finish within its time or object limit or if the Destination cannot provide the necessary metadata.

Verification shows the latest recorded mode, status and times, plus any backup-time Verification flag. Missing prerequisites and known unusable artifacts prevent approval eligibility. Unavailable artifact evidence or a failed Verification produces a warning. If the required folder archive is available but its replay index or final listing is unavailable, Vault reports `folder_replay_evidence_unavailable`. The folder remains eligible and replay pruning may be skipped. Storage probes check metadata without reading backup payloads.

### Manual container restore overrides (`/jobs/{id}/restore`)

Two optional Boolean fields give approval for a container restore. Both default to `false` and apply to all items in the request.

For a container that needs an override, open **Restore** → **Container approvals** in the manual wizard. The [MCP request tool](mcp.md#migrate-restore_item-clients) and the AI Agent Key REST endpoints refuse these fields.

- `allow_host_privileges` — restore host-level settings (privileged mode, host network, IPC or PID, added capabilities, devices, host paths outside `/mnt`) from a backup this server did not make: imported or replicated.
- `allow_unpinned_image` — for a deduplicated or classic digest-only container backup whose recorded image digest is missing locally and cannot be pulled from the registry, use the image the tag points to now.

### Restoring the database (`restore-db`)

`POST /storage/{id}/restore-db` takes a JSON body:

- `storage_path` — path of the database backup on the destination, e.g. `_vault/vault.db.latest.age` (encrypted) or a timestamped copy like `_vault/vault.db.2026-07-01T02-00-00.age`. Unencrypted backups use the `.db` extension.
- `passphrase` — the Backup Passphrase. Specify it for an encrypted database backup.
- `verify_only` — when `true`, validates the backup (and passphrase) without replacing the current database.

List the available backups first with `GET /storage/{id}/db-backups`.

Restoring a database preserves the configured API Key and the current AI Agent Key set. The daemon keeps AI Agent Key revocations alongside `vault.key` so an older snapshot cannot reactivate a revoked key.

The response's `locked_credentials` counts restored storage destinations, replication sources and Notification Channels sealed with a different `vault.key`. See [Stored credentials and vault.key](guides/disaster-recovery.md#stored-credentials-and-vaultkey).

`POST /storage` answers `400` when a remote destination has no host (SFTP, SMB, NFS), user (SFTP), share (SMB), export (NFS), URL (WebDAV), bucket or region (S3), `refresh_token` (Google Drive), or host, datastore or login (Proxmox Backup Server).

### Proxmox Backup Server (`pbs`)

`config` takes `host`, `port` (default `8007`), `datastore`, `namespace` (optional, must exist), a login, a certificate setting, `retention_mode` (`pbs`, the default, or `vault`), `bandwidth_limit_mbps` (limits the data of backups and restores), and for encryption `encryption_key` (the content of a PBS keyfile, at most 16 KiB) and `encryption_key_passphrase`. Vault opens the keyfile when you save, and answers `400` when it cannot. Reads mask both and have `encryption_key_fingerprint`, which Vault works out itself: a value that you send is ignored. With a keyfile, Vault encrypts everything it stores there. `dedup_enabled` and `backup_database_enabled` are refused.

The login is either `token_id` (`user@realm!token`) with `token_secret`, or `username` (`user@realm`) with `password`. Vault answers `400` for both, and removes the secret of the login that is not used. A user with two-factor authentication needs a token.

Without a certificate setting, the certificate must come from a trusted authority. Otherwise set one of `fingerprint` (SHA-256), `ca_cert` (the certificate of your authority in PEM format, without a private key) or `insecure_skip_verify` (`true` accepts every certificate, which is not secure). Vault answers `400` for more than one.

The answer of `PUT /storage/{id}` has `warnings`, a list of texts for the operator. It is empty for most changes. After a change of the login while Restore Points exist, it says to change the owner of the backup groups in Proxmox Backup Server.

`PUT /storage/{id}` answers `409` when it would remove or replace a keyfile that an encrypted Job or a Restore Point needs, or while a backup is running. Add a second destination for another keyfile. `POST /jobs` and `PUT /jobs/{id}` answer `400` for an encrypted Job on a destination without a keyfile.

`supports` is `true` for `primary`, `secondary`, `backup_folder`, `backup_container`, `backup_plugin`, `backup_flash`, `restore`, `browse`, `delete_backups` and `keyfile_encryption` only: a Job with folder, container, plugin and Flash Drive items can use it, alone or next to other Destinations. `POST /jobs/{id}/drills` then tests the newest Restore Point on another Destination. Such a Restore Point has an empty `storage_path`, the backup type `full`, and a `pbs` object in its `metadata` that names the snapshot. `encryption` in the metadata is `keyfile` for an encrypted one, and `pbs.key_fingerprint` names the key. See [Format of a Proxmox Backup Server snapshot](pbs-snapshot-format.md). Its Verification and mounting it answer `422`. Its contents listing reads only the metadata of the snapshot. It answers `410` when the snapshot or the item in it is gone from the server, and `503` for another problem with the server; the error text says what is wrong. A restore with `file_paths` downloads only the data of those files. When you change the login, change the owner of the backup groups in Proxmox Backup Server too: it refuses backups and restores from another login. Only a change from a token to its own user needs no new owner. A failed test names the cause. For a certificate that is not trusted, the message has the fingerprint that the server presented. `capacity.source` is `pbs-status`; with it, `total_bytes` `0` means that the server hides the space from the token.

With `retention_mode` `pbs`, Vault deletes no snapshot. The Restore Points there are in `server_managed` of the retention preview, and `DELETE` of a Restore Point, or of a Job with `deleteFiles=true`, removes only the records. With `vault`, Vault deletes the snapshots that the Retention Policy of each Job does not keep, and `DELETE` deletes the snapshot too. `DELETE` of one Restore Point answers `204` when it is done. It answers `409` when the snapshot is protected, or when a restore or another operation uses the Restore Point or the Destination, and `503` for a problem with the server. The Restore Point then stays.

A Restore Point has `unavailable_reason` when Vault did not find its snapshot the last time it looked. Vault looks after each Backup Run and with each health check. It removes the record of a snapshot that was deleted on the server only when the server still lists another complete snapshot of the same Backup Group.

### Google Drive sign-in (`/storage/gdrive/connect`)

Both calls take the body of `POST /storage/test`: `type` (`gdrive`), `config`, and an optional `id`. Leave `client_id` and `client_secret` empty to use Vault's Google client.

1. `POST /storage/gdrive/connect` returns `device_code`, `user_code`, `verification_url`, `expires_in` and `interval`. The user opens `verification_url` on any device and enters `user_code`.
2. Send the same body plus `device_code` to `POST /storage/gdrive/poll` every `interval` seconds. `status` is `pending`, `slow_down` (wait 5 seconds longer between calls), `denied`, `expired` or `connected`.
3. With `connected`, the answer has a `refresh_token`. Put it in the `config` that you save.

Vault answers `502` when Google refuses the request or cannot be reached.

### Scan results (`/storage/{id}/scan`)

`backups` lists the backups you can import. `skipped` lists each backup that Vault found but cannot offer, and each Job folder that it could not list. It is an empty array when there are none. An entry has the same fields as an entry in `not_imported`, and its `reason` is `unsupported_format`, `not_vault_backup` or `storage_unreadable`. See [Import results](#import-results-storageidimport). A folder without a `manifest.json` is not a backup, so `skipped` does not list it.

`vault_db` is the newest copy of the Vault database under `_vault/`, or `null`. Send its `path` to `/storage/{id}/restore-db` as `storage_path`, with the `passphrase` when `encrypted` is true.

`already_imported` counts the backups on a `pbs` Destination that Vault has already, which `backups` leaves out. `notice` is text for people: it explains a scan of a `pbs` Destination that found nothing new, such as missing rights, or one that did not read everything. `next` is then the name of the last backup that it read. Send it as `after` in the body of the next scan to go on with the older ones (`400` for a name that is not valid). Other Destinations have `0`, an empty `notice` and an empty `next`.

An entry from a `pbs` Destination has `storage_path` (the name of the snapshot, such as `host/<group>/2026-12-01T02:00:00Z`), `job_name`, `job_id`, `server_id`, `server_name`, `this_server`, `signed`, `unsigned`, `backup_type` (always `full`), `created_at`, `size_bytes`, `encryption` (`none` or `keyfile`), the first 20 `items`, `items_total`, and `items_missing`, the number of items that are not in the snapshot. `signed` is `true` when the keyfile of the Destination proves who made the snapshot. Otherwise, names, IDs and `this_server` are claims. `unsigned` is `true` for a snapshot without encryption when the Destination has a keyfile: anyone who can write to the datastore could have made it. The rest of the request body has no effect.

A scan of a `pbs` Destination starts with the newest backups, and stops after 1000 backups or 90 seconds. The answer is `503` with the reason when Proxmox Backup Server cannot be reached or refuses the login.

### Import results (`/storage/{id}/import`)

Send the entries from `/storage/{id}/scan` as `backups`, with an optional `passphrase`. The status is `200` when Vault processed the request, also when it imported nothing. `imported`, `already_imported` and the length of `not_imported` add up to `total`, the number of backups you sent.

For a `pbs` Destination, Vault uses only the `storage_path` of an entry and reads the rest from Proxmox Backup Server again. `passphrase` has no effect. The answer is `503` as for a scan, and `409` when another import from Proxmox Backup Server is running.

```json
{
  "imported": 1,
  "total": 3,
  "already_imported": 1,
  "not_imported": [
    {
      "storage_path": "docs/2026-12-01_020000",
      "job_name": "docs",
      "reason": "locked",
      "message": "This backup is locked. Enter the Backup Passphrase it was made with."
    }
  ]
}
```

`job_name` is empty when Vault does not know it. `message` is text for people and can change; use `reason` in scripts:

| `reason`             | Meaning                                                                                                            |
| -------------------- | ------------------------------------------------------------------------------------------------------------------ |
| `locked`             | No passphrase, or one that does not open the backup. The message says if only the original `vault.key` can open it |
| `unsupported_format` | A newer Vault made the backup, or it uses a format this version does not support                                   |
| `not_vault_backup`   | The path holds no valid Vault backup, or the backup does not belong to that Job folder                             |
| `job_conflict`       | A Job with that name already exists and uses another Destination                                                   |
| `storage_unreadable` | Vault could not read the Destination, or could not open its deduplicated repository                                |
| `internal_error`     | Vault could not save the records. The Vault log has the details                                                    |
| `changed`            | `pbs` only. The manifest is damaged or was changed: it does not match the snapshot it is in                        |
| `future_time`        | `pbs` only. The time of the backup is more than 24 hours in the future                                             |
| `not_reached`        | `pbs` only. One import takes 90 seconds at most, and stores a limited amount. Import this backup again             |

If the list contains an AppData Backup archive, Vault refuses the whole request with `400`. Use the [guided migration](#appdata-backup-guided-migration).

### Unlocking dedup destinations (`dedup-keys/rewrap`)

Vault protects deduplicated destinations with the server's `vault.key`. After recovery to a server with a different key, send `{"passphrase": "…"}` to `POST /storage/dedup-keys/rewrap`.

The API opens each destination through its Backup Passphrase escrow and encrypts the key again with this server's key. Each deduplicated backup that runs with a Backup Passphrase writes this escrow.

Vault keeps the previous `_vault/repo.json` as `_vault/repo.json.<time>.bak` until it validates the new header. Then Vault removes that copy because the old key can still open it.

An empty passphrase returns status without changes. The response is
`{"destinations": [{"storage_id", "name", "status", "error"}]}`. The status can be
`ok`, `rewrapped`, `not_initialised`, `locked_needs_passphrase`,
`locked_no_escrow`, `locked_wrong_passphrase`, or `error`. Replicas refuse this operation.

While a destination is still sealed with another key, browsing its restore
points (`GET /jobs/{id}/restore-points/{rpid}/contents`) returns
**424** with `{"code": "dedup_key_mismatch", "error": "…"}`. The error says what can open it.
If the storage fails while Vault reads the recovery copy of the key, the answer is **503** without a code.
An item whose manifest ID is invalid cannot be browsed: the answer is **404**, and the error says so.

You can still restore or verify a deduplicated restore point from such a
destination. Send the Backup Passphrase as `passphrase` to
`POST /jobs/{id}/restore` or `POST /jobs/{id}/restore-points/{rpid}/verify`.
Vault tries its own key, then this passphrase, then the saved one, and does not
change the destination's keys. If none opens the destination, the run fails and
its error says whether the passphrase is wrong, a passphrase is needed, or the
destination has no recovery copy and needs the original `vault.key`.

### Restore Requests

In daemon mode, use `PATCH /settings/assistant-keys/{id}` from the Vault host with `{"restore_request":true}` to grant a named AI Agent Key permission to prepare, follow and withdraw its own requests. Send `false` to remove the permission and keep recovery inspection. Reconnect the assistant's MCP session after changing permission.

| Method | Endpoint                          | Access                                                            |
| ------ | --------------------------------- | ----------------------------------------------------------------- |
| POST   | `/restore-requests`               | AI Agent Key with Restore Request permission                      |
| GET    | `/restore-requests`               | Vault host operator review                                        |
| GET    | `/restore-requests/{id}`          | Owning AI Agent Key with permission or Vault host operator review |
| POST   | `/restore-requests/{id}/withdraw` | Owning AI Agent Key with permission                               |
| POST   | `/restore-requests/{id}/review`   | Signed-in Unraid operator via the native Vault action             |
| POST   | `/restore-requests/{id}/approve`  | Signed-in Unraid operator via the native Vault action             |
| POST   | `/restore-runs/{runID}/stop`      | Signed-in Unraid operator via the native Vault action             |

To submit, send positive `job_id` and `restore_point_id` values, the exact `item_name`, and `write_mode` of `replace` or `merge`. Send `item_type` of `folder`, `container`, or `vm`. The default is `folder`. Omit `destination` to review the configured original location, or supply a path allowed by the alternate location policy. The request covers one whole item. Vault returns `201` with a pending `id`, `review_link`, evidence, effects, and eligibility. The link opens the review in the Unraid UI and carries no authorization. Submission performs no restore. A signed-in Unraid operator can select **Approve and run** in the review. The native Unraid action issues server-side operator proof. The daemon checks the proof and the reviewed operation before it admits the run. Enter any required Backup Passphrase in the review. The general API proxy and standalone Vault interface cannot approve a request.

An exact repeat of a pending submission returns `200` with `reused: true`, the existing ID, captured review and original expiry. The response reports the working ledger. Check the initial submission for any flash persistence warning. Withdraw the pending request and submit again to capture a new review. Each AI Agent Key can hold five unexpired pending requests and submit six new requests per rolling hour. Withdrawn requests count towards the rolling limit. When a new operation exceeds either limit, Vault returns `429`. Follow a pending request, withdraw one to free a pending slot, or retry after the rolling window.

During classic Backup Chain replay, Vault can remove earlier writes that the final listing excludes when it can read the listing and the earlier steps' indexes.

Vault retains requests after withdrawal or expiry. The review window is 24 hours from creation. At the exact expiry time, a pending request becomes expired even if withdrawal arrives first. Repeated withdrawal returns the recorded state. If flash persistence failed, the warning stays visible until Vault confirms the withdrawal is saved. A repeated withdrawal can retry the flash write at most once per minute. List defaults to `status=pending`. Use `status=withdrawn,expired,invalidated,completed,failed,interrupted,cancelled` to see terminal requests, and pass `next_before` from the result as `before` for the next page. The default `limit` is 50, with a maximum of 200.

A Flash Drive Backup cannot be restored to its original location. Vault
marks such a request ineligible with reason `flash_boot_overwrite`, and
returns `400` for a `destination` on the boot drive. A folder whose original
location is `/boot`, `/boot/config` or a folder that contains them is
ineligible with reason `boot_drive_target`, and such a `destination` returns
`400`. A folder that is no longer in the Job may be an older Flash Drive
Backup, so Vault also returns `400` for a `destination` on the boot drive. A request to a staging
folder carries the warning `flash_start_array_disabled`: Vault always sets
`startArray="no"` in the extracted `config/disk.cfg`.

Vault returns `400` for invalid inputs or an item known to be absent, `403` for insufficient permission, and `404` for unknown or non-owned requests. A database maintenance conflict returns `409`. An approval returns `424` when no Backup Passphrase can open the Deduplicated Destination, and a Docker container request then has the reason `no_recovery_copy`. A committed change with a failed hybrid flash flush includes `persistence_warning`. Assistant responses omit resolved paths, raw point metadata, credentials, and internal source identifiers. The operator review includes the resolved target path. Enter any required Backup Passphrase in Vault. Use the manual Restore wizard for selected-file restores and explicit container overrides.

An approved request includes a stable `run_id` and a `run` summary with status, item counts, live progress when available, and readiness checks. Folder application health is `unchecked`. The operator view also shows the verified approval time and Unraid account name when present. A busy Runner leaves the request pending. A change to the reviewed source or write effects invalidates the request. A repeated approval returns the existing Restore Run. After a restart, an unfinished run is marked interrupted. Prepare a new request to retry.

The native Unraid stop action verifies operator proof bound to the exact Restore Run ID. It returns `202` with `run_id` and `status: stopping` after Vault saves the stop audit. It returns `409` with the recorded status when that run is no longer active, or `404` when the ID is not a Restore Run that can be stopped. The same action also stops a Restore Run started from the Restore wizard. A plain Cancel already in progress wins, and no operator stop is recorded for that run. If Vault signals the stop but cannot save its audit to flash, it returns `503`. An API key, direct local connection, or the general Unraid API proxy cannot authorize this action. Use the Restore Request status to distinguish `cancelled` from a restore that finished before the stop took effect. The requesting assistant can follow the redacted outcome and stop request time.

#### VM Restore Requests

Set `item_type` to `vm` and `write_mode` to `replace`. A request covers one VM at the selected Restore Point. Vault uses the VM's recorded full backup and any required checkpoint layers. A full VM backup can be recorded in a Job's incremental Restore Point. Use `destination` to put the backed-up disks and NVRAM in an allowed alternate directory. Both location choices use the saved VM name and UUID.

The operator's `vm` review shows disk targets, NVRAM, existing-domain actions, and the saved start policy. Assistant responses omit this projection. Vault requires the recorded disk and firmware artifacts and refuses a path used by another domain. For encrypted configuration, an operator enters the Backup Passphrase to see the effects and enters it again when approving.

A tracked VM run can include `vm_readiness` in the request result, the per-item run log (see [Per-item run results](#per-item-run-results)), and the terminal item event. It reports `startup`, `running` and `cleanup_stop`, with `guest_check` and `guest_outcome` for a configured QEMU guest agent or TCP check. Outcomes are `passed`, `failed` or `not_attempted`. A TCP result includes the port. Application health is `unchecked`.

## MCP (Model Context Protocol)

| Method | Endpoint | Description                                                                         |
| ------ | -------- | ----------------------------------------------------------------------------------- |
| Any    | `/mcp`   | Streamable-HTTP MCP entry point (Claude Desktop, web AI clients). Daemon mode only. |
| Any    | `/mcp/*` | MCP transport sub-paths used by the protocol                                        |

See [MCP Integration](mcp.md) for the available tools and client configuration.

## WebSocket

Connect to `/api/v1/ws` for real-time event streaming. Events include:

- `backup_progress` / `restore_progress` — progress of the item currently running: `item`, `item_type`, `percent`, `message`, plus the [progress fields](#progress) below
- `job_state` — backup or restore lifecycle transitions
- `runner_queue` — current and queued jobs
- `config_changed` — emitted after any CRUD mutation (jobs, storage, settings, replication) so dashboards refresh derived state
- `storage_health` — emitted when a destination health check or backup-run recovery updates persisted health (`storage_dest_id`, `status`, `error`, `last_health_check`)
- `anomaly.raised` / `anomaly.updated` — a new or changed anomaly. `data` is the same object as `GET /anomalies/{id}` returns
- `anomaly.bulk_resolved` / `anomaly.bulk_acked` — several anomalies closed at once. Reload the list
- `import_completed` — emitted after a successful Storage → Import run

### Progress

`GET /runner/status` and every `backup_progress` / `restore_progress` event describe the current item's work in its current phase:

| Field                                       | Meaning                                                                                                                     |
| ------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------- |
| `phase`                                     | `scanning`, `preparing`, `processing`, `transferring`, `verifying`, or `finalizing`                                         |
| `phase_started_at`                          | When the phase began (RFC 3339)                                                                                             |
| `bytes_done` / `bytes_total`                | Bytes processed in this phase. A total of `0` means unknown                                                                 |
| `files_done` / `files_total`                | Files processed in this phase. A total of `0` means unknown                                                                 |
| `progress_determinate`                      | If Vault knows the total, this value is `true`. `percent` (`current_item_percent` in the status) gives the phase percentage |
| `rate_bytes_per_sec` / `rate_files_per_sec` | Smoothed rate, sampled at most once a second                                                                                |
| `eta_seconds`                               | Estimated seconds to finish the phase. The value is `0` until at least 30 seconds and 1 percent of the work have elapsed    |
| `last_progress_at`                          | Time of the last change in progress. An old value can show that the operation has stopped                                   |

Before a Backup Run is recorded, while it checks its Destinations, `GET /runner/status` reports `phase` `checking_destinations` with no `run_id` and no current item.

Counters do not decrease. If Vault retries an upload, it keeps the previous maximum until it makes more progress. If work exceeds the expected total, Vault increases the total. A phase shows at most 99% until the next phase starts.

If Vault does not know the total, `progress_determinate` is `false`. Show the phase and counters without a percentage.

The JSON omits zero and `false` values. Read an absent counter as `0` and an absent `progress_determinate` as `false`. If Vault has no structured progress for the item, it omits all progress fields.

The WebSocket follows the same access rules as the rest of the API: same-origin or an [allowlisted origin](#authentication), plus local access or the `X-API-Key` header.

## Examples

### List all jobs

```bash
curl http://localhost:24085/api/v1/jobs
```

### Create a storage destination

```bash
curl -X POST http://localhost:24085/api/v1/storage \
  -H "Content-Type: application/json" \
  -d '{"name": "Local Backup", "type": "local", "config_json": "{\"path\": \"/mnt/user/backups\"}"}'
```

### Trigger a backup

```bash
curl -X POST http://localhost:24085/api/v1/jobs/1/run
```

### Test a storage connection

```bash
curl -X POST http://localhost:24085/api/v1/storage/1/test
```

### Check health

```bash
curl http://localhost:24085/api/v1/health
```

`version` is shared by every build between two releases. `commit` and `build_date` name the exact build. `vault version` prints the same three values. A build without this metadata, such as `go run`, reports `dev`.

---

## AppData Backup Guided Migration

All endpoints under `/api/v1/migrations/appdata` are **primary-daemon only**. Read-only replicas return `403 Forbidden`, and AI Agent Keys are denied by default.

| Method   | Path                                                                              | Description                                                                                                                                                          |
| -------- | --------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `GET`    | `/api/v1/migrations/appdata/detect`                                               | Detect local AppData Backup plugin configs without mutating state                                                                                                    |
| `GET`    | `/api/v1/migrations/appdata/sessions`                                             | List persisted Migration Sessions                                                                                                                                    |
| `POST`   | `/api/v1/migrations/appdata/sessions/discover`                                    | Start or resume a Migration Session (`mode`: `"auto"` or `"manual"`)                                                                                                 |
| `GET`    | `/api/v1/migrations/appdata/sessions/{id}`                                        | Get full hydrated Migration Session (schedules, sets, artifacts, reviews)                                                                                            |
| `POST`   | `/api/v1/migrations/appdata/sessions/{id}/refresh`                                | Re-scan source config and `ab_*` sets; marks missing sets unavailable without deleting history                                                                       |
| `POST`   | `/api/v1/migrations/appdata/sessions/{id}/cancel`                                 | Cancel an active background operation for the session                                                                                                                |
| `POST`   | `/api/v1/migrations/appdata/sessions/{id}/verify`                                 | Verify legacy archive readability and SHA-256 checksums                                                                                                              |
| `GET`    | `/api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/contents`        | Browse archive entries safely without extracting (`limit`, `offset`, `prefix`)                                                                                       |
| `POST`   | `/api/v1/migrations/appdata/sessions/{id}/import`                                 | Import selected legacy sets into read-only Legacy History Jobs                                                                                                       |
| `POST`   | `/api/v1/migrations/appdata/sessions/{id}/reconstruct`                            | Convert discovered schedules (from `config.json` or folder-only `ab_*` inference) into `standard` Vault Jobs or append selected items                                |
| `DELETE` | `/api/v1/migrations/appdata/imported-history/{jobId}`                             | Atomically remove an Imported History Job, its imported Restore Points, and unreferenced read-only legacy Destination from Vault's DB only (files on disk untouched) |
| `POST`   | `/api/v1/migrations/appdata/sessions/{id}/reviews/{reviewId}`                     | Record a review decision (`accepted`, `replaced`, `removed`)                                                                                                         |
| `POST`   | `/api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/restore`         | Restore a legacy artifact to a safe alternate destination                                                                                                            |
| `POST`   | `/api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/inplace-plan`    | Build a deterministic in-place legacy restore plan and plan hash                                                                                                     |
| `POST`   | `/api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/inplace-approve` | Issue a time-bounded, single-use approval bound to `plan_hash`                                                                                                       |
| `POST`   | `/api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/inplace-restore` | Execute an approved in-place legacy restore                                                                                                                          |
| `POST`   | `/api/v1/migrations/appdata/sessions/{id}/complete`                               | Mark the Migration Session `completed`. No checks have to pass first                                                                                                 |
| `POST`   | `/api/v1/migrations/appdata/repair/scan`                                          | Read-only scan of previous AppData Backup imports (`eligible`, `already_repaired`, `ambiguous`)                                                                      |
| `POST`   | `/api/v1/migrations/appdata/repair/apply`                                         | Idempotently upgrade eligible previous imports into Legacy History Jobs                                                                                              |

### Migration Error & Status Semantics

- `200 OK` — Operation succeeded. `POST .../complete` is idempotent once completed (`already_completed: true`).
- `400 Bad Request` — Invalid input, unsupported artifact type, or unsafe destination path.
- `403 Forbidden` — Called on a read-only replica or with an AI Agent Key.
- `404 Not Found` — Session, schedule, review, or artifact not found, or auto-discovery found no local config.
- `409 Conflict` — Naming/destination conflict (`conflicts`), operation cancelled, source unavailable, or approval mismatch/expired/consumed.
- `422 Unprocessable Entity` — Hostile archive rejected during verification, browsing, or extraction (path traversal, symlink escape, control characters).
