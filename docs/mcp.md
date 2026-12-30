# MCP Integration

Vault exposes a [Model Context Protocol](https://modelcontextprotocol.io/) (MCP) server for AI assistants and automation tools.

## Transports

| Transport       | Endpoint                         | Use Case                                     |
| --------------- | -------------------------------- | -------------------------------------------- |
| Streamable HTTP | `http://<host>:24085/api/v1/mcp` | All clients through a stdio bridge or tunnel |

> Vault no longer supports `vault mcp --db <path>`. This command wrote directly to the database. It did not notify the scheduler or the UI and did not flush changes to flash storage. Use the `mcp-remote` stdio bridge to connect a local client to the HTTP endpoint.

<!-- Separator: keeps these two callouts as distinct blockquotes (MD028). -->

> For a Claude Desktop custom connector, use an HTTPS endpoint that Anthropic's servers can connect to. A LAN address is not available from those servers. A self-signed certificate is not valid for this connection. See the two methods under **Claude Desktop**.

## AI Agent Keys

Open **Settings** → **Security** → **AI Agent Keys** in the Unraid web UI. Enter a name and create a key. Copy the value before you dismiss it. Give each AI agent its own key so you can revoke access separately.

Send the key in the `X-API-Key` header on every request to the daemon. An AI Agent Key can use `list_recovery_catalog`, `find_restore_points` and `get_recovery_evidence`. The same permissions apply through an SSH tunnel. Use TLS or a trusted network to protect the key in transit.

The catalog lists Jobs, Restore Points, recorded parent links and recorded backup item names. Vault reports `unknown` when a Restore Point has no item membership records. The tool accepts optional `job_id` and `limit_per_job` fields. The default limit is 200 Restore Points per Job. The maximum is 1000. The tool reads catalog metadata from the database and makes no storage changes.

Use `find_restore_points` with the exact `item_name` and `item_type` (`folder`, `container` or `vm`). Use `get_recovery_evidence` with those same fields and a `restore_point_id` to check the required Backup Chain, artifact metadata, container image format/digest (`image_format`, `image_digest`), and Verification for a candidate. Both tools return the same structured evidence as the [REST endpoints](api.md#backup-item-evidence).

An operator can enable **Allow Restore Requests** for a key in Settings. Reconnect the MCP client after changing permission. Vault checks the key on each call.

| Tool                       | Input                                                                                                                        | Result                                                                       |
| -------------------------- | ---------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------- |
| `submit_restore_request`   | `job_id`, `restore_point_id`, exact `item_name`, `write_mode` (`replace` or `merge`), optional `item_type` and `destination` | Pending request, review link, evidence and write effects                     |
| `restore_item`             | [Legacy request fields](#migrate-restore_item-clients)                                                                       | The same pending request response                                            |
| `get_restore_request`      | `id`                                                                                                                         | Redacted request, linked Restore Run and recorded outcome for the owning key |
| `withdraw_restore_request` | `id`                                                                                                                         | Recorded state after attempting to withdraw the owning key's pending request |

A request covers one whole folder, Docker container, or VM and expires after 24 hours. Use `folder`, `container`, or `vm` for `item_type`. The default type for `submit_restore_request` is `folder`. Use `replace` for VMs. A missing request and another key's request both return a tool error. See the [REST contract](api.md#restore-requests) for state and error details.

An exact repeat returns the existing pending ID and `reused: true`. Each key can hold five unexpired pending requests and submit six new requests per rolling hour. Vault returns a tool error when a new operation reaches either limit. Withdraw a pending request to free a pending slot, or retry after the rolling window.

After the operator approves and the Runner admits the request, use `get_restore_request` to follow the same `run_id` to its recorded outcome. Only a signed-in Unraid operator can stop that run. If the stop takes effect, the tool reports `cancelled` and the stop request time. Vault reports item counts and readiness checks and labels application health as `unchecked`.

## Configuration

### Claude Desktop

Pick the path that matches how you reach your server.

#### LAN-only (recommended): `mcp-remote` stdio bridge

Claude Desktop starts [`mcp-remote`](https://www.npmjs.com/package/mcp-remote) on your device.
Install Node.js on the device that runs Claude Desktop.
Set Vault to listen on a LAN address under **Settings** → **Vault** in Unraid.
The default address (`127.0.0.1`) permits only local connections.
HTTP sends the API key without encryption. Use HTTP only on a trusted LAN.
A LAN address also enables mDNS. See [Network discovery](getting-started.md#network-discovery-mdns).

For recovery inspection, configure the bridge with an AI Agent Key.

```json
{
  "mcpServers": {
    "vault": {
      "command": "npx",
      "args": [
        "-y",
        "mcp-remote",
        "http://<host>:24085/api/v1/mcp",
        "--allow-http",
        "--header",
        "X-API-Key:<your-ai-agent-key>"
      ]
    }
  }
}
```

#### Custom Connector: public HTTPS endpoint

For a custom connector, use an HTTPS endpoint that Anthropic's servers can connect to. The endpoint must use a publicly trusted certificate. Vault can serve HTTPS with `--tls-cert` and `--tls-key`.

You can use a tunnel or a reverse proxy with a publicly trusted certificate.

> **Caution:** A proxy or tunnel that runs on the Unraid host connects to Vault from the host itself, and Vault trusts the host without a key. Vault asks for a key only when the request shows that a proxy passed it on. Make sure that the proxy sends the `X-Forwarded-For` header and the original host name. Many proxies add this header by default. nginx does not, so add these lines to the `location` block that contains `proxy_pass`:
>
> ```nginx
> proxy_set_header Host $host;
> proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
> ```
>
> Then request `https://…/api/v1/jobs` through the proxy without a key. The answer must be `401`. If it is `200`, stop the proxy: everyone who can connect to it controls Vault.

In Claude Desktop, add the public `https://…/api/v1/mcp` URL under **Settings** → **Connectors**.

### Claude Code

Configure a client that can send the AI Agent Key header. This example reads the key from the environment.

```json
{
  "mcpServers": {
    "vault": {
      "type": "http",
      "url": "http://127.0.0.1:24085/api/v1/mcp",
      "headers": { "X-API-Key": "${VAULT_ASSISTANT_KEY}" }
    }
  }
}
```

The daemon binds to loopback by default, so reach it over an SSH tunnel
(`ssh -L 24085:127.0.0.1:24085 root@<server-ip>`, or
`ssh -L 24085:<server-ip>:24085 root@<server-ip>` if Vault is bound to the
server's IP, where nothing listens on loopback) and point the URL at
`http://127.0.0.1:24085/api/v1/mcp`. For a client that only speaks stdio, bridge it
with the same header through `mcp-remote`.

## Available Tools

Vault offers 37 tools to host-local and administrator clients. AI Agent Keys expose three inspection tools and four more tools when **Allow Restore Requests** is enabled. For settings, encryption, recovery planning and storage import, use the [REST API](api.md).

### Jobs

| Tool              | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| ----------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `list_jobs`       | List all backup jobs                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `get_job`         | Get a job and its items; includes non-blocking `advisories` (such as `flash_unencrypted_destination`, or `restore_points_on_former_destination` when Restore Points stay on a Destination the job no longer uses) when any apply                                                                                                                                                                                                                                                                                                                                      |
| `create_job`      | Create a new backup job. Accepts optional `container_image_digest_only` (Boolean, default `false`, for Classic Destinations) and `secondary_destinations` (`storage_dest_id`, optional `inherit_retention` defaulting to `true`, and retention overrides). Container item `settings` accept `group` and `skip_backup` (Container Groups). Returns non-blocking `advisories` when any apply                                                                                                                                                                            |
| `update_job`      | Update an existing job. Accepts `secondary_destinations` (omit to keep, `[]` to clear), `container_image_digest_only` (omit to keep existing setting), `container_order`, `respect_autostart_delays`, `default_stop_timeout_seconds`, `snapshot_resume`, `auto_update_containers`, `auto_update_observe_seconds` (30–300), `vm_shutdown_timeout_seconds` (30–3600), `vm_shutdown_failure_policy` (`force` or `abort`) and `drill_schedule` (cron, or `""` for manual Restore Drills only) among its optional fields. Returns non-blocking `advisories` when any apply |
| `delete_job`      | Delete a job. `delete_files: true` also deletes its backups, except on a Proxmox Backup Server that manages the retention itself                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `run_job`         | Start a backup immediately                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `get_job_history` | Job run history (see [Per-item run results](api.md#per-item-run-results) for the `log` array schema)                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |

### Storage

| Tool                 | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| -------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `list_storage`       | List storage destinations. `supports` says what each can be used for                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `get_storage`        | Get a storage destination. `supports` says what it can be used for                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `create_storage`     | Create a storage destination. Refuses a blank name. Types: `local`, `smb`, `nfs`, `sftp`, `webdav`, `s3` and `pbs` (Proxmox Backup Server, for Jobs with folder, container and plugin items and the flash drive; a keyfile in `encryption_key` encrypts it, and `retention_mode` says who deletes old backups; log in with a token, or with `username` and `password`). Add Google Drive in the UI. Optional `counts_as_offsite` overrides the offsite default; `health_check_on_demand: true` skips the daily background health check |
| `update_storage`     | Update a storage destination. Refuses a changed `type` (the current type is accepted) and any change to a read-only legacy destination. Optional `counts_as_offsite` sets the offsite override; set `reset_counts_as_offsite: true` to clear it back to the backend default. Optional `health_check_on_demand` turns the daily background health check off (`true`) or back on (`false`). `warnings` in the answer says what the user must do in Proxmox Backup Server after a change of the login                                     |
| `delete_storage`     | Delete a storage destination. Refuses when Primary jobs reference it or it still holds Restore Points, or when it is a read-only legacy destination; detaches Secondary-only references without disabling those jobs and reports `detached_jobs`                                                                                                                                                                                                                                                                                       |
| `test_storage`       | Test a storage connection                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| `list_storage_files` | List files in storage                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |

### Discovery

| Tool              | Description                |
| ----------------- | -------------------------- |
| `list_containers` | Discover Docker containers |
| `list_vms`        | Discover libvirt VMs       |
| `list_folders`    | Discover folder presets    |
| `list_plugins`    | Discover Unraid plugins    |

### Status

| Tool                      | Description                                                                                                                                                                                                                                                             |
| ------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `get_health`              | Basic health check                                                                                                                                                                                                                                                      |
| `get_health_summary`      | Dashboard health metrics, including `no_offsite_copy`, `offsite_copy`, `dead_mans_switch_delivery_error`, `setup_checklist`, `drills_passing`, `drills_failing` and `last_drill_at`                                                                                     |
| `get_recovery_kit_status` | Read-only Disaster Recovery Kit export status: `exported_at` (RFC 3339 or `null`), `status` (`never`, `current`, `stale`, or `unknown` for legacy exports recorded without a fingerprint), and `matches_current_server_key`. Never returns key material or kit contents |
| `get_runner_status`       | Current backup/restore state, with phase, byte and file counters, rate, and ETA                                                                                                                                                                                         |
| `get_activity_log`        | Recent activity log                                                                                                                                                                                                                                                     |
| `get_run_logs`            | Per-run streaming log entries                                                                                                                                                                                                                                           |

### Restore

| Tool                    | Description                                                                                                   |
| ----------------------- | ------------------------------------------------------------------------------------------------------------- |
| `list_recovery_catalog` | List recorded recovery metadata across Jobs and Restore Points                                                |
| `find_restore_points`   | Find Restore Points across Jobs and check recorded Backup Item membership                                     |
| `get_recovery_evidence` | Inspect recorded membership, the required Backup Chain, storage metadata and Verification for one Backup Item |
| `list_restore_points`   | List restore points for a job                                                                                 |
| `restore_item`          | Prepare one Restore Request for operator approval                                                             |

#### Migrate `restore_item` clients

Keep sending `job_id`, `restore_point_id`, `item_type` and the exact `item_name`. Omit `destination` to use the original location. Omitted or `false`, `clean_destination` requests a merge. Send `true` to request that the restore location is cleared first, where the item type permits it. A VM restore always replaces its disks, so an omitted value requests `replace` for `item_type: vm`. Before #944 an omitted value requested the clear for every item type. Submit each item in a separate request.

Read `id`, `status: pending`, `review_link`, `expires_at` and `eligible_for_approval` from the result. Show the review link to the operator. Resolve the relative link against the Unraid web UI origin. The link carries no authorization. The same response applies to the global API Key, host-local MCP and a permitted AI Agent Key.

The signed-in operator opens the link in Unraid or selects the request under **Restore** → **Pending Restore Requests**. The operator reviews the evidence and write effects, enters the Backup Passphrase in Vault when necessary and selects **Approve and run**. A busy Runner leaves the request pending. The run starts only after Vault verifies the operator's approval and admits the exact reviewed operation.

Remove `passphrase` and any container override fields from client calls. For a container that requires an override, open **Container approvals** in the manual Restore wizard. Use the manual wizard for plugin, ZFS and selected-file restores.

Follow legacy requests in Unraid through the review link or **History**. To follow or withdraw requests from MCP, configure an AI Agent Key with **Allow Restore Requests**, submit with that key and use `get_restore_request` or `withdraw_restore_request` with the returned ID.

### Replication

| Tool                 | Description                                                                |
| -------------------- | -------------------------------------------------------------------------- |
| `list_replication`   | List replication sources                                                   |
| `get_replication`    | Get a replication source                                                   |
| `delete_replication` | Delete a replication source and its replicated jobs, and stop its schedule |

### Anomalies

| Tool                  | Description             |
| --------------------- | ----------------------- |
| `list_anomalies`      | List recorded anomalies |
| `get_anomaly`         | Read one anomaly        |
| `acknowledge_anomaly` | Acknowledge one anomaly |

### Notifications

| Tool                         | Description                                                                                                                                                                                         |
| ---------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `list_notification_channels` | List configured Notification Channels with masked secrets, subscribed events, delivery status (`last_sent_at`, `last_error`, `last_error_at`), `credentials_locked` and warnings                    |
| `test_notification_channel`  | Send a test message through a saved Notification Channel by `id` and record its delivery status. Accepts no config or destination input, is rate limited to 10/min, and is absent in read-only mode |

## REST-Only Endpoints

Use the REST API for these operations.

- Settings management and encryption configuration
- Storage scan and import workflows
- File downloads from storage
- Replication create and sync flows
- Recovery plan endpoint

See [API Reference](api.md) for the complete REST surface.
