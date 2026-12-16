---
status: accepted
---

# Multi-channel notifications and a shared outbound transport

Vault sends alerts through **Notification Channels**: database rows (`notification_channels`) with a provider `type`, the events they subscribe to, an optional Anomaly severity floor and a provider `config` whose secrets are sealed at rest. The built-in Unraid channel is a non-deletable singleton. A Job may restrict its alerts to chosen channels (`job_notification_channels`, cascading on either side); with none chosen it uses every enabled channel. This replaces the fixed Unraid toggle and single Discord webhook kept in `settings`.

- **One event registry.** Canonical event keys and behavioral flags (`backup.success`, `backup.partial`, `backup.failure`, `backup.items_missing`, `restore.success`, `restore.failure`, `anomaly`, since #836 the warning `vm.forced_poweroff`, since #801 `container.update_failed` (a post-backup auto-update left a container not running), and since #795 `drill.failure` and the opt-in `drill.success`) live in the leaf catalog `internal/notifyevents`, paired with labels and UI groups in `internal/notify`'s display metadata table (`eventDisplayMeta`). The API and UI read the registry, so adding a new event requires adding a catalog entry in `internal/notifyevents` and its display metadata entry in `internal/notify`. A stalled backup is a `backup.failure`. Every alert, including missing Job items, goes through the dispatcher; nothing calls a provider directly.
- **One provider interface.** A provider validates its config, names its destination fields and sends a channel-neutral `Message`. Adding a provider is one `RegisterProvider` call plus its form fields in the web UI. `Validate` runs when a channel is saved or a draft is tested. Sends don't re-validate: `Send` checks only what it can't do without (the destination) and leaves out invalid optional settings. So a stored channel keeps sending even if a cosmetic value would no longer pass.
- **Two rules decide delivery.** Backup events need both the Job's Notify On and the channel's subscription. Anomalies respect the global and per-Job severity settings, then each channel's own floor. Job-scoped Anomalies and Restore Runs follow the Job's channel selection; Destination Anomalies go to every subscribed channel.
- **Fan-out never blocks a run.** The dispatcher sends on background goroutines, at most four at once, each with its own timeout. One channel failing doesn't affect the others. Each send records `last_sent_at` or `last_error` and `last_error_at`. A channel whose secrets this server's `vault.key` can't open (Credentials Locked) is skipped with a log line. It also counts in the locked-credentials total a database restore reports. At shutdown the daemon stops new deliveries and waits up to 5 seconds for those in flight, after the runner drains and before the final flush.
- **All outbound HTTP uses `internal/outbound`.** It has two tiers. The SaaS tier sends HTTPS only to a fixed list of hostnames. The endpoint tier sends to operator-chosen URLs. It checks every resolved address when it dials, so DNS rebinding cannot bypass it. It refuses:

  - loopback, link-local, multicast and unspecified addresses
  - cloud metadata addresses (AWS IPv4 and IPv6, Alibaba `100.100.100.200`) and Tailscale's own `100.100.100.100`

  IPv6 forms that carry an IPv4 address are judged by that address: NAT64 `64:ff9b::/96` and `64:ff9b:1::/48`, IPv4-compatible `::/96`, 6to4 `2002::/16` and SIIT. It allows RFC 1918, IPv6 ULA and the Tailscale `100.64.0.0/10` range, and plain HTTP only on those private addresses. This includes this server's own LAN address and its Docker bridge networks. Self-hosted receivers (ntfy, Gotify, Uptime Kuma, webhook services) commonly run as containers on the same Unraid server, and the operator chooses the URL. The SaaS tier still reaches only its fixed public HTTPS hostnames. Both tiers ignore proxy settings, never follow redirects, time out after 10 seconds, read at most 4 KB of a response and remove URLs and secrets from errors.

- **Secrets follow ADR 0005.** Reads return the redaction marker. Sending the marker back keeps the stored secret only while the destination stays the same; otherwise the edit returns `ErrSecretRetarget`. "Destination" covers two things:

  - the provider's declared visible destination fields
  - any masked field holding a URL, such as `webhook_url`, retyped to anything but its stored URL. This holds whatever the provider declares, so a webhook URL can't be moved to carry a kept auth header or signing key elsewhere.

  URLs are compared by origin, path and query (scheme and host case, a default port and a trailing slash don't count), for declared `*_url` fields such as a server URL too. Many receivers (Zapier, Make, webhook.site, a reverse proxy in front of several apps) put each tenant in the path, so a new path on the same host is a new destination (#786 review).

  The draft test endpoint applies the same rule when given a saved channel's ID.

On upgrade, a one-time migration does the following:

- **Unraid channel.** It creates the channel, always enabled. With `notifications_enabled` true it subscribes to every event. Otherwise it subscribes only to Anomalies and missing items, which that toggle never muted.
- **Discord channel.**
  - It moves a non-empty `discord_webhook_url` into a sealed "Discord" channel and maps `discord_notify_on` to events. `never` keeps only Anomalies, which that setting never muted.
  - It repairs legacy options the old settings page never validated: a pasted `<@&id>` role becomes the bare ID, and Mention On is trimmed and lower-cased. It drops unusable options and writes an Activity Log warning naming them.
  - It then clears the plaintext webhook.
- **Legacy settings.** The legacy keys are no longer read, and `POST /settings/discord/test` is retired.

**Consequence (decided, operator may override):** the spec requires Notify On and channel events to both allow a backup alert. This changes the default configuration. Legacy Discord sent every backup outcome by default, while Jobs default to "Failures only". So after the upgrade, every Discord user on defaults stops receiving backup success alerts. To keep them, set a Job's Notify On to "All backups". The upgrade writes one Activity Log warning saying so when it applies.

Sources: [internal/notifyevents](../../internal/notifyevents/), [internal/notify](../../internal/notify/), [internal/outbound/outbound.go](../../internal/outbound/outbound.go), [internal/db/notification_repo.go](../../internal/db/notification_repo.go), [internal/db/migrations.go](../../internal/db/migrations.go), [internal/api/handlers/notifications.go](../../internal/api/handlers/notifications.go), [issue #783](https://github.com/tinkerologie/vault/issues/783).
