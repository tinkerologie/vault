---
status: accepted
---

# One Backup Run pipeline with Stop Unit capture

Amends [ADR 0014](0014-multi-destination-job-fan-out.md). Spec: [#951](https://github.com/tinkerologie/vault/issues/951).

ADR 0014 added fan-out as a second Backup Run pipeline beside the single-Destination one. The two copies drifted apart. For example, fan-out skipped container health checks ([#950](https://github.com/tinkerologie/vault/issues/950)), and the two used different rules for staging, retention and outcome recording. We now run every Backup Run through one pipeline: a Job with only a Primary Destination is fan-out with one target.

## Decision

- **Stop Unit capture.** Each Stop Unit is staged, its containers restart, and it is delivered to every Destination. Its staging space is then freed and the next Stop Unit begins. Containers are not stopped during uploads. Staging must hold the largest Stop Unit, not the whole run.
- **Capture strategies in the one pipeline.**
  - **Staged** is the default.
  - **Streaming** applies when the only target is one Deduplicated Destination: chunks stream straight into it, as before, so those Jobs need no staging space for the item.
  - **Fallback** applies when a Stop Unit is estimated not to fit in the staging space. It is captured and delivered item by item while it stays stopped, and the Backup Run records a warning that names the shortfall.
- **One set of outcome rules.** Fan-out's rules apply to every run, and give the single-Destination results when there is one target. Retention runs only for Destinations that received a Restore Point. `job_run_completed` is always broadcast. Every run stores a Destination Outcome for each target.
- **Locking.** Every Backup Run takes a shared maintenance lock on each target ([ADR 0006](0006-runtime-and-maintenance-exclusion.md)).
- **Deferred Upload is retired.** With Stop Unit capture it would only make a run stage everything before uploading.

## Considered options

- **Keep two pipelines that share helpers.** Rejected: two orchestration paths still drift.
- **Freeze the whole run for every Job.** This is ADR 0014's original fan-out model. Rejected: staging would have to hold the whole run, which breaks Jobs that fit today.
- **Upload while containers are stopped, for every Job.** This is the previous single-Destination model. Rejected: it breaks ADR 0014's promise to stop each container once and briefly.
- **Fail a Stop Unit that doesn't fit in staging.** Rejected: Jobs that work today would start failing.

## Consequences

- ADR 0014's consequence "hold one frozen capture" becomes "hold the largest Stop Unit". A stop_all Job now needs staging space for all of its containers unless the fallback applies.
- In the fallback, containers stay stopped for longer. The run warning is the only signal.
- Proof that behaviour is preserved is a characterisation table that runs both old paths, not a feature flag ([#952](https://github.com/tinkerologie/vault/issues/952)).
- The old single-Destination pipeline is deleted ([#958](https://github.com/tinkerologie/vault/issues/958)). The characterisation table still runs every scenario for a one-Destination Job and a two-Destination Job.

Sources: [GLOSSARY.md](../../GLOSSARY.md), [internal/runner/runner.go](../../internal/runner/runner.go), [internal/runner/fanout.go](../../internal/runner/fanout.go).
