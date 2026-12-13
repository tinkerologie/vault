---
status: accepted
---

# Container Snapshot-and-Resume and its orchestration

A container that is stopped for its whole archive can be down for minutes. On a ZFS or btrfs pool, Vault can instead stop it only long enough to take a read-only snapshot, start it again, and archive from the snapshot. The decision on the workflow is in [issue #777](https://github.com/tinkerologie/vault/issues/777); this record covers how it is built and the safety rules that must hold.

## Decision

**Opt-in, per container, all-or-nothing.** The Job toggle `snapshot_resume` is off by default for new and existing Jobs. A container item may override it with `settings.snapshot_resume` (`inherit`, `on`, `off`), and the runner hands the resolved value to the engine. Keep running (`no_stop`) wins: such a container is never stopped or snapshotted. A container is snapshotted only when every volume its backup would read resolves to a ZFS dataset or btrfs subvolume on one Unraid disk or pool under `/mnt`, with no mount or subvolume nested below it. Snapshots are not recursive, so a nested one would be archived as an empty directory. Anything else (XFS, a `shfs` share spread over several disks, a named volume in `docker.img`, a pool root, ZFS and btrfs mixed) falls back to stop-and-archive, and the run log gives the reason.

**Sequence.** The container config and template are saved, the differential check and the pre-stop Database Dump run while the container is up, then Vault stops it, plans and takes the snapshots, starts it at once and archives from the snapshot. Planning reads only, and runs before the stop. Several volumes on one dataset or subvolume share one snapshot. The manifest keeps the original host paths (`volumes.json` `Source`/`ResolvedSource`, dedup `__vol__` keys), so differential runs and restores do not change. A snapshot that cannot be created is removed with anything else already created, and the container stays stopped and is archived the standard way. A fallback is informational, never a Partial Backup or an Anomaly. Each item records `snapshot_mode` (`zfs`, `btrfs`, `fallback`, `disabled`), `snapshot_fallback_reason` and `container_downtime_ms`.

**Resolution in-process.** Exclusive Shares are resolved with `EvalSymlinks`. A path that is still on `fuse.shfs` is mapped through the `system.LOCATIONS` xattr read with `getxattr(2)`, and only a single location is accepted. Filesystems are identified by `statfs(2)` magic, ZFS datasets by the longest mount point in `/proc/self/mountinfo`, and btrfs subvolume roots by inode 256. Only nested btrfs subvolumes need a command (`btrfs subvolume list`). All of this sits behind an injectable `snapresume.System`; the kernel calls live in a Linux-only file, and the non-Linux stub makes every container ineligible.

**Names and destruction.** ZFS snapshots are `<dataset>@vault_appdata_<YYYYMMDD_HHMMSS>_<seq>`, distinct from `ZFSHandler`'s `vault_backup_`. They are read through `.zfs/snapshot`, or mounted at `/run/vault/snap/` when `snapdir=disabled` hides it. btrfs snapshots are `.vault_snap_<YYYYMMDD_HHMMSS>_<seq>` created with `-r` inside the share directory (never the pool root, which Unraid would show as a share), and every archiver skips such directories. Vault destroys only names matching these exact patterns, one snapshot per command, never with `-r` or `-R`. `zfs destroy` that finds the snapshot busy is retried once and then marked with `-d`; a btrfs path must also be clean, not reached through a symlink (`EvalSymlinks(p) == p`) and a subvolume root. Release runs in a `defer` on its own bounded context, so a cancelled or panicking backup still cleans up. A prefix-scoped orphan reaper runs at daemon start (in the background) and before any run that may take snapshots. It skips snapshots the process is still using.

**Never start what Vault did not stop.** The engine's quiesce step restarts a container only if this backup stopped it: once after the snapshot, or after archiving on the fallback path. A deferred safety net restarts it on a panic or early return, and the start is detached from cancellation.

**Reuse.** `snapresume.Manager.Plan` takes sources from any number of containers and plans one snapshot per dataset or subvolume, and `Plan.Take` returns a `Session` that implements `engine.SnapshotView`. A batch orchestrator (stop_all and Container Groups, #800) can take one shared session and hand it to each container backup with `engine.WithSnapshotView`; a container the view fully covers archives from it. Until then, `stop_all` keeps every container stopped and takes no per-container snapshots.

## Consequences

- Downtime on eligible pools drops to the stop, the snapshot and the start. Non-eligible containers behave exactly as before.
- Unraid 7.0 ships OpenZFS 2.2, which has no `snapdir=disabled`; the temporary-mount path matters from OpenZFS 2.3. In released OpenZFS, `-d` does not clear a snapshot that is busy because of open files. Such a snapshot is logged and left for the reaper.
- A btrfs snapshot inside a share is briefly visible through `/mnt/user`. Other Vault archives skip it; other tools that walk the share (the mover on a share with secondary storage) may see it while it exists.
- A container whose appdata has child datasets (`cache/appdata/plex` as its own dataset) is eligible only when each volume sits inside one dataset with nothing mounted below it.

Sources: [internal/snapresume](../../internal/snapresume), [internal/engine/snapshot_resume.go](../../internal/engine/snapshot_resume.go), [internal/runner/snapshot_resume.go](../../internal/runner/snapshot_resume.go), [issue #799](https://github.com/tinkerologie/vault/issues/799).
