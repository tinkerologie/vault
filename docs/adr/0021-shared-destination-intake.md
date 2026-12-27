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
- A lock inside Intake makes the checks and the write of one change a single step. It is not held while backup files are deleted, which can take long on remote storage. Instead, Intake marks the Destination and its location as being emptied, and refuses to put another Destination there.
- Job Intake asks for the same mark, inside its own transaction, and refuses a Job that names the marked Destination as Primary or Secondary. Delete sets the mark before it counts what uses the Destination, so a refused delete has never removed files. Job Intake does not take the exclusive claim: Garbage Collection and retention hold that too, and they must not block Job edits.
- A forced delete disables the Jobs that had the Destination as Primary in the transaction that deletes it, and reloads the scheduler when there were any.
- The lock is also not held while a local path is resolved, because a hung mount can take forever to answer. A change that needs a path stops, resolves it without the lock and starts again.

## Limits

- A Destination is one row, so its write needs no aggregate transaction. Two edits of one Destination are applied one after the other, so for a field that both set, the later one wins.
- The flush is best effort, and a queued broadcast does not guarantee delivery.
- AppData Backup migration, recovery sessions and database restores write Destinations through separate paths, outside the lock.
- The mark covers Jobs that Job Intake saves. AppData Backup migration sessions and database restores can write Jobs without asking for it. Replication and import are kept out by the exclusive claim, which they need for the Destination they write to.

Sources: [internal/destinations/intake.go](../../internal/destinations/intake.go), [internal/destinations/delete.go](../../internal/destinations/delete.go), [internal/api/handlers/storage.go](../../internal/api/handlers/storage.go), [internal/mcp/server.go](../../internal/mcp/server.go), [issue #1071](https://github.com/tinkerologie/vault/issues/1071).
