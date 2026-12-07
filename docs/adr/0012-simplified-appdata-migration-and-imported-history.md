---
status: superseded by ADR-0013
---

# Simplify AppData Backup migration and separate imported history from future Jobs

Supersedes [ADR 0011](0011-separate-legacy-history-from-production-jobs.md).

Vault keeps the single-Destination-per-Job invariant so imported AppData Backup archives are never copied or exposed to Retention Policy, Garbage Collection, Replication, or ordinary deletion. Imported `ab_*` backup sets continue to live under a disabled, read-only **Imported History Job** pointing at the original folder, and users browse and restore those Restore Points from Vault's standard Restore page rather than inside the migration wizard.

For future Vault backups, migration no longer requires a dedicated, schedule-locked "Production Job" or mandatory validation/cutover gates. Users can either create a new Vault Job (selecting an existing or new writable Destination) or append discovered items into an existing Vault Job without altering that Job's Destination, schedule, or retention. Newly created Jobs start disabled (unlocked) so they do not overlap the old plugin until the user enables them, and setting differences are surfaced as non-blocking notes rather than mandatory review gates.
