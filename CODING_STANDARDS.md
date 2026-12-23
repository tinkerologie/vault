# Coding Standards

Use this file when you review a change. It holds only rules that need judgement.
If a linter or a test can check a rule, put the rule there instead.

Each rule names the change that taught it. Add a rule only after a real defect
passed review.

## Every consumer

When a change stops counting a class of records, or changes what the records
mean, check every reader of that data. Records include runs, samples and items.

Look at each of these:

- detectors
- stored baselines
- history queries and lists
- purge and retention
- size and dump caps

**Ask:** Does one shared predicate decide which records count? If each reader
has its own filter, one of them will be wrong.

**Why:** #980 excluded cancelled runs from one anomaly detector. The stored
baseline, run history, purge and dump caps still used them. Review needed three
rounds to find every reader.

## Capture path versus incremental

When a change moves where or how Vault captures data, check incremental
selection again. Examples are staging, streaming and Stop Units.

**Ask:** Does the next incremental still include a new file whose modification
time is older than the last backup? A file that was moved or extracted into
place keeps its old time, so `mtime` or `changed_since` alone can miss it.

**Why:** #964 added staged capture. A `changed_since` incremental then skipped
new files that had old modification times. Those files were in no backup.

## Locks belong to the callee

A destructive operation takes its own maintenance lock
([ADR 0006](docs/adr/0006-runtime-and-maintenance-exclusion.md)). Do not rely on
each caller to take the lock first.

If a caller must already hold the lock, give it a separate function whose name
ends in `Held`. `CleanupStorageDestinationHeld` is an example.

**Ask:** If a new caller uses this function without reading its body, is the
operation still safe?

**Why:** #962 moved a storage cleanup's lock to the caller. The cleanup itself
was then unprotected. `TestDestructiveOperationsRefuseDuringAdoption` failed in
CI.
