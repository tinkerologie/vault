---
status: accepted
---

# Share Destination mutation policy across REST and MCP

[ADR 0003](0003-shared-job-intake.md) gave Job changes one policy. Destination changes had two: the REST handlers and the MCP tools each carried their own. The copies disagreed. Through MCP, a client could edit a read-only legacy Destination, change a Destination's type and create one with a blank name, and no configuration flush or change broadcast followed. Copying the missing checks into MCP would have left two copies to drift again.

## Decision

Destination Intake (`internal/destinations`) owns the policy for changing a Destination. REST and MCP share one instance. They decode input, call it and render the result.

- It owns validation, the read-only legacy guard, the merging of masked secrets, the check that two Deduplicated Destinations do not share a location, and the effects.
- A Destination's type and deduplication setting are fixed at creation. A caller may send the saved value back.
- Where REST and MCP disagreed, the REST rule applies. REST status codes and bodies did not change.
- After the change is saved, Intake schedules the configuration flush and then broadcasts `config_changed`, the order Job Intake uses ([ADR 0007](0007-atomic-job-aggregate-mutation.md)). A refused or failed change does neither. A delete that disabled Jobs first reloads the scheduler, so that their schedules stop.

Create, update, delete and the path remap of a recovery go through Destination Intake.

- Delete holds the exclusive claim ([ADR 0006](0006-runtime-and-maintenance-exclusion.md)) for its whole duration, file cleanup included. It checks everything it can refuse before it deletes a file. MCP has no option to force a delete or to delete backup files.
- Path remap accepts a read-only legacy Destination, because recovery must be able to find imported history on new disks. It still refuses a location that another Deduplicated Destination uses.
- A lock inside Intake makes the checks and the write of one change a single step. It is not held while backup files are deleted, which can take long on remote storage. Instead, Intake refuses to put a Destination in a location that is being emptied.

## Limits

- A Destination is one row, so its write needs no aggregate transaction. Two edits of one Destination are applied one after the other, so for a field that both set, the later one wins.
- The flush is best effort, and a queued broadcast does not guarantee delivery.
- AppData Backup migration, recovery sessions and database restores write Destinations through separate paths, outside the lock.
- Job Intake does not take the claim. A Job saved with the Destination as its Primary during a file cleanup that was not forced makes the record delete fail after the files are gone.

Sources: [internal/destinations/intake.go](../../internal/destinations/intake.go), [internal/destinations/delete.go](../../internal/destinations/delete.go), [internal/api/handlers/storage.go](../../internal/api/handlers/storage.go), [internal/mcp/server.go](../../internal/mcp/server.go), [issue #1071](https://github.com/tinkerologie/vault/issues/1071).
