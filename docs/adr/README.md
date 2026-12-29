# Architecture decisions

The initial records describe the architecture in release [v2026.11.00](https://github.com/tinkerologie/vault/tree/v2026.11.00). The source code and operating conditions give the reasons for the decisions.

See the [glossary](../../GLOSSARY.md), [implementation context](../../CONTEXT.md) and [architecture overview](../architecture.md). Record a new, linked ADR when superseding a decision.

- [0001: Ship a pure Go daemon with an embedded UI](0001-pure-go-daemon-and-embedded-ui.md)

- [0002: Keep working state separate from durable configuration snapshots](0002-hybrid-configuration-persistence.md)

- [0003: Share Job mutation policy across REST and MCP](0003-shared-job-intake.md)

- [0004: Own deduplicated content at the Destination](0004-destination-owned-deduplication.md)

- [0005: Distinguish host-local trust from remote access](0005-host-trust-and-secret-ownership.md)

- [0006: Serialize conflicting runtime and offline maintenance work](0006-runtime-and-maintenance-exclusion.md)

- [0007: Commit a Job and its items together](0007-atomic-job-aggregate-mutation.md)

- [0008: Give daemon workers one shutdown owner](0008-daemon-runtime-shutdown.md)

- [0009: Require operator approval for MCP restores](0009-operator-approved-mcp-restores.md)

- [0010: Scope post-backup deduplicated verification to session writes](0010-post-backup-vs-scheduled-dedup-verification.md)

- [0011: Separate legacy migration history from production Jobs](0011-separate-legacy-history-from-production-jobs.md) (superseded by 0012)

- [0012: Simplify AppData Backup migration and separate imported history from future Jobs](0012-simplified-appdata-migration-and-imported-history.md) (superseded by 0013)

- [0013: Native AppData Backup Job conversion and DB-only Imported History retirement](0013-native-appdata-job-conversion-and-imported-history-retirement.md)

- [0014: Primary plus Secondary Destination fan-out per Job](0014-multi-destination-job-fan-out.md) (amended by 0019)

- [0015: Multi-channel notifications and a shared outbound transport](0015-notification-channels-and-outbound-transport.md)

- [0016: Restore Drills](0016-restore-drills.md)

- [0017: Container Snapshot-and-Resume and its orchestration](0017-container-snapshot-and-resume.md)

- [0018: Opt-in Digest-Only Container Backups for classic Destinations](0018-classic-digest-only-container-images.md)

- [0019: One Backup Run pipeline with Stop Unit capture](0019-one-backup-run-pipeline-with-stop-unit-capture.md) (amends 0014)

- [0020: Symbolic links as an additive record in the dedup manifest](0020-symbolic-links-as-an-additive-manifest-record.md)

- [0021: Share Destination mutation policy across REST and MCP](0021-shared-destination-intake.md)

- [0022: Google Drive sign-in with a device code](0022-google-drive-sign-in.md)

- [0023: Proxmox Backup Server Destination](0023-proxmox-backup-server-destination.md) (proposed)
