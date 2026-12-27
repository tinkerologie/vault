---
status: accepted
---

# Primary plus Secondary Destination fan-out per Job

Amended by [ADR 0019](0019-one-backup-run-pipeline-with-stop-unit-capture.md): one Backup Run pipeline with Stop Unit capture. Amended on 2026-12-27 for [#1079](https://github.com/tinkerologie/vault/issues/1079): retention protects ancestors across Destinations, see [below](#amendment-ancestors-on-other-destinations-1079).

Issue [#803](https://github.com/tinkerologie/vault/issues/803) asks for a single **Job** to back up to multiple **Destinations** so workloads (especially Docker containers) do not have to stop twice for two separate Jobs. We considered three architectures: (1) keeping a required **Primary Destination** with 0..N optional **Secondary Destinations** on one Job, (2) replacing `jobs.storage_dest_id` with equal peer Destinations, and (3) introducing a separate "Backup Copy Job" type.

## Decision

- **Primary + Secondary model:** A Job retains its required `storage_dest_id` as its **Primary Destination** (preserving backward compatibility across REST, MCP, CLI, and default restore lookup) and can attach 0..N **Secondary Destinations** in a `job_destinations` table. **Job Intake** ([ADR 0007](0007-atomic-job-aggregate-mutation.md)) validates and commits the Job, its Job Items, and its Secondary Destinations atomically, rejecting duplicates, read-only Destinations, and Secondary Destinations on **Replicated Jobs** or **Imported History Jobs**.
- **Single-capture fan-out across Classic and Deduplicated Destinations:** During a **Backup Run**, Vault stops containers once per item/group, captures each Backup Item once to a frozen local capture (local Primary or **Staging Area**), restarts containers immediately, and fans out concurrently (bounded by the Job's upload concurrency) to Primary and Secondary Destinations. Any mix of Classic and **Deduplicated Destinations** is allowed: Classic Destinations upload the staged archives, while each Deduplicated Destination streams entries into its own `dedup.Repo` with its own keys and chunk index ([ADR 0004](0004-destination-owned-deduplication.md)).
- **Per-Destination Restore Points, Backup Chains, and Retention:** Each Destination that succeeds in a Backup Run creates its own **Restore Point** (`restore_points.storage_dest_id`, backfilled from `jobs.storage_dest_id` for existing rows) and maintains an independent **Backup Chain** per `(Job, Destination)`. When any healthy Destination on an incremental or differential Job has no usable baseline for an item, Phase 1 takes one shared full capture (preserving single-stop semantics) and records a self-contained Full Backup on each Destination (deduplicating unchanged chunks on Deduplicated Destinations) before subsequent runs resume incremental or differential backups. Secondary Destinations inherit the Job's **Retention Policy** by default (`inherit_retention = true`) and may optionally override count, days, and LTR buckets; pruning runs independently per `(Job, Destination)`.
- **Partial failure, retries, and observability:** Per-Destination outcomes are stored in `job_run_destinations`. If the Primary fails, Vault still delivers to healthy Secondary Destinations. Mixed outcomes finish as a **Partial Backup** (keeping succeeded Restore Points usable) and **skip automatic full-Job retries** so healthy containers are not stopped again; auto-retry fires only when all Destinations fail. Post-backup and scheduled **Verification** cover all Destinations on the Job.
- **Lifecycle:** Removing a Secondary Destination from a Job preserves its existing Restore Points for recovery. Deleting a Destination that is only a Secondary detaches it from affected Jobs with a warning without disabling those Jobs, while deleting a Primary Destination keeps existing guard/disable behavior.

## Consequences

- Every Restore Point, Backup Chain lookup, Restore Request, Verification, and Retention pass must scope by `restore_points.storage_dest_id` rather than assuming `jobs.storage_dest_id`.
- Multi-destination Jobs require sufficient **Staging Area** (or local Primary) capacity to hold one frozen capture while containers are restarted and fan-out runs. _Amended by [ADR 0019](0019-one-backup-run-pipeline-with-stop-unit-capture.md):_ every Backup Run, including single-Destination Jobs, now runs this pipeline one **Stop Unit** at a time, so staging must hold the largest Stop Unit rather than one frozen capture of the whole run.
- Clarifies [ADR 0013](0013-native-appdata-job-conversion-and-imported-history-retirement.md): the single-Destination restriction continues to apply to read-only **Imported History Jobs** and **Replicated Jobs**, while standard Vault Jobs support Primary + Secondary fan-out.

## Amendment: ancestors on other Destinations (#1079)

Dated 2026-12-27. A Backup Chain is normally on one Destination, but a Job whose Primary changed can have an incremental on one Destination whose parent is on another. Pruning each Destination without looking at the others deleted such parents.

- Each Destination still has its own policy, and that policy still chooses only from the Restore Points on that Destination.
- A sweep of one Destination looks at all of the Job's Restore Points. It keeps every ancestor of a point that stays, and of every point still recorded on another Destination, also when the policy will expire that point there. That Destination may be unreachable, held or read-only, so its points may stay.
- An ancestor kept only for points that expire goes in a later sweep, once they are gone. Deleting takes one sweep longer, and no sweep leaves a Restore Point without its parent.
- The sweep, the preview and the **Retained for chain** label use one evaluation ([internal/retention](../../internal/retention/retention.go)).

Sources: [GLOSSARY.md](../../GLOSSARY.md), [ADR 0004](0004-destination-owned-deduplication.md), [ADR 0007](0007-atomic-job-aggregate-mutation.md), [issue #803](https://github.com/tinkerologie/vault/issues/803).
