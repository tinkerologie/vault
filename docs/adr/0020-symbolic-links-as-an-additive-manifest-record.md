---
status: accepted
---

# Symbolic links as an additive record in the dedup manifest

Backups to a **Deduplicated Destination** left out every symbolic link ([issue #1002](https://github.com/tinkerologie/vault/issues/1002)). The dedup manifest had no place for one: its file map knows only regular files and directories. The format is hard to change later, because Restore Points live as long as their retention, and a person can go back to an earlier Vault release.

## Decision

- **A separate, optional record.** `Manifest.Links` (`links` in the JSON) maps the path of each link, relative to the source root, to its target, modification time and numeric owner. It is left out when there are no links. A container volume's links are in that volume's sub-manifest.
- **Never in the file map.** Releases that do not know links restore every entry of `files` that is not a directory as a regular file, so a link there would become an empty file.
- **The manifest version stays 1.** The format comment asks readers to refuse a higher version, but no reader does, so raising it would protect nobody. Releases that do not know the record ignore it, and restore the same files and directories as before, without the links.
- **Targets are stored as read.** A target can be absolute or dangling. One that is not valid UTF-8 is also stored as bytes in `target_raw`, because a JSON string would change it.
- **Links come from the run that writes the manifest.** They are never carried forward from the parent. Every run sees every link, so an incremental run on a parent without the record is complete.
- **Readers distrust the record.** `Manifest.ValidateLinks` refuses a path outside the item, a path that is also a file or directory, and anything below a link. No Vault backup writes these. Whether a target is safe is decided where the link is created, by the rules of the classic extractor: a relative target must resolve inside the restore root, and an absolute target is recreated as recorded. A link that fails is skipped and logged, and a link that is already at its path stays as it is.
- **Restores create links last,** after all files and directories, and for a container after those of all its volumes and file mounts. Nothing in a restore is written through a link it creates.

## Considered options

- **An entry in the file map with a link mode bit.** Rejected: earlier releases would restore an empty file in place of each link.
- **A higher manifest version.** Rejected: earlier releases do not check it.
- **Links as chunks.** Rejected: targets are short, and links that own no chunks leave Garbage Collection and Verification unchanged.

## Consequences

- Restore Points made before this decision have no links, and nothing can add them. A new backup is needed.
- The first run that records links is reported as changed, also when nothing else changed.
- A link whose path holds an existing directory at restore time is not created, and the directory is kept. The rest is restored, and the restore then reports the error, as classic restores do.
- A file or directory in the backup replaces an old link at its path. What the link leads to is not touched. For a directory this holds only in a full restore: a partial restore refuses, because the rest of the directory would be missing. A container restore refuses too when the data of another mount is reached through the link. Classic restores follow the same rules.
- An old link is set aside while its replacement is made, and comes back when that is refused, fails or is cancelled.
- A container restore from a backup that this server cannot vouch for checks its bind mounts again after the links exist, because Docker follows links. If one now leads to a host path, the restore needs approval before the container is replaced.

Sources: [internal/dedup/manifest.go](../../internal/dedup/manifest.go), [internal/engine/restore_links.go](../../internal/engine/restore_links.go), [internal/engine/folder.go](../../internal/engine/folder.go), [ADR 0004](0004-destination-owned-deduplication.md), [ADR 0009](0009-operator-approved-mcp-restores.md), [issue #1006](https://github.com/tinkerologie/vault/issues/1006), [issue #1007](https://github.com/tinkerologie/vault/issues/1007).
