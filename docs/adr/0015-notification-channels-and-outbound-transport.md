---
status: accepted
---

# Multi-channel notifications and a shared outbound transport

Vault sends alerts through **Notification Channels**: database rows (`notification_channels`) with a provider `type`, the events they subscribe to, an optional Anomaly severity floor and a provider `config` whose secrets are sealed at rest. The built-in Unraid channel is a non-deletable singleton. A Job may restrict its alerts to chosen channels (`job_notification_channels`, cascading on either side); with none chosen it uses every enabled channel. This replaces the fixed Unraid toggle and single Discord webhook kept in `settings`.

- **One event registry.** Events (`backup.success`, `backup.partial`, `backup.failure`, `restore.success`, `restore.failure`, `anomaly`) are registered in `internal/notify` with a label and group. The API and UI read the registry, so a new event (such as a restore drill outcome) is one `RegisterEvent` call. A stalled backup is a `backup.failure`.
- **One provider interface.** A provider validates its config, names its destination fields and sends a channel-neutral `Message`. Adding a provider is one `RegisterProvider` call plus its form fields in the web UI.
- **Two rules decide delivery.** Backup events need both the Job's Notify On and the channel's subscription. Anomalies respect the global and per-Job severity settings, then each channel's own floor. Job-scoped Anomalies and Restore Runs follow the Job's channel selection; Destination Anomalies go to every subscribed channel.
- **Fan-out never blocks a run.** The dispatcher sends on background goroutines, at most four at once, each with its own timeout. One channel failing doesn't affect the others. Each send records `last_sent_at` or `last_error` and `last_error_at`. A channel whose secrets this server's `vault.key` can't open (Credentials Locked) is skipped with a log line.
- **All outbound HTTP uses `internal/outbound`.** It has two tiers. The SaaS tier sends HTTPS only to a fixed list of hostnames. The endpoint tier sends to operator-chosen URLs. It checks every resolved address when it dials, so DNS rebinding cannot bypass it. It refuses loopback, link-local, multicast, unspecified and cloud metadata addresses. It allows RFC 1918, IPv6 ULA and the Tailscale `100.64.0.0/10` range, and plain HTTP only on those private addresses. Both tiers ignore proxy settings, never follow redirects, time out after 10 seconds, read at most 4 KB of a response and remove URLs and secrets from errors.
- **Secrets follow ADR 0005.** Reads return the redaction marker. Sending the marker back keeps the stored secret only while the destination fields stay the same; changing them returns `ErrSecretRetarget`. The draft test endpoint applies the same rule when given a saved channel's ID.

On upgrade, a one-time migration creates the Unraid channel from `notifications_enabled`. It moves a non-empty `discord_webhook_url` into a sealed "Discord" channel and maps `discord_notify_on` to events. `never` keeps only Anomalies, which that setting never muted. The migration then clears the plaintext webhook. The legacy keys are no longer read, and `POST /settings/discord/test` is retired.

**Consequence:** combining Notify On with channel events changes one upgrade case. A migrated Discord channel no longer receives success alerts for a Job left on the default "Failures only". Set that Job's Notify On to "All backups" to keep them.

Sources: [internal/notify](../../internal/notify/), [internal/outbound/outbound.go](../../internal/outbound/outbound.go), [internal/db/notification_repo.go](../../internal/db/notification_repo.go), [internal/db/migrations.go](../../internal/db/migrations.go), [internal/api/handlers/notifications.go](../../internal/api/handlers/notifications.go), [issue #783](https://github.com/tinkerologie/vault/issues/783).
