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
- After the change is saved, Intake schedules the configuration flush and then broadcasts `config_changed`, the order Job Intake uses ([ADR 0007](0007-atomic-job-aggregate-mutation.md)). A refused or failed change does neither.

Create and update go through Destination Intake. Issue [#1073](https://github.com/tinkerologie/vault/issues/1073) moves delete, with its exclusive claim ([ADR 0006](0006-runtime-and-maintenance-exclusion.md)), and path remap to it.

## Limits

- A Destination is one row, so its write needs no aggregate transaction. The checks read the database before the write: of two edits of one Destination at the same moment, the later one wins.
- The flush is best effort, and a queued broadcast does not guarantee delivery.
- AppData Backup migration, recovery sessions and database restores write Destinations through separate paths.

Sources: [internal/destinations/intake.go](../../internal/destinations/intake.go), [internal/api/handlers/storage.go](../../internal/api/handlers/storage.go), [internal/mcp/server.go](../../internal/mcp/server.go), [issue #1071](https://github.com/tinkerologie/vault/issues/1071).
