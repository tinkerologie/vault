# Format of a Proxmox Backup Server snapshot

This page describes what Vault stores on a PBS Destination, and what it records
about it in its database. Read it before you change `internal/runner/pbs_*.go` or
`internal/db/restore_point_pbs.go`. The decisions behind it are in
[ADR 0023](adr/0023-proxmox-backup-server-destination.md).

## Snapshot

One Backup Run makes one snapshot. The snapshot is complete in itself: it needs no
earlier one.

| Part        | Value                                                                              |
| ----------- | ---------------------------------------------------------------------------------- |
| Backup type | `host`                                                                             |
| Backup ID   | `<server ID>-job-<Job ID>`, for example `tower-1a2b3c4d-job-7`                     |
| Backup time | Unix seconds. Always later than the newest snapshot of the group                   |
| Namespace   | The one of the Destination                                                         |
| Notes       | The Job name at the time of the backup. For people only: Vault never reads it back |

The **server ID** is the sanitized hostname and eight random hexadecimal digits.
Vault makes it once, before the first backup to PBS, and keeps it in the setting
`pbs_server_id`. The settings API neither shows nor changes it. It is part of the
database, so a restored Database Backup continues the same groups.

A database that is copied to a second server takes the ID with it, and both
servers then write to the same groups. Vault cannot tell a copy from a replaced
server. No data is lost, because each Restore Point names its own snapshot. The
run log has a warning when PBS holds a newer snapshot than the database knows. That
also happens after a Restore Point was deleted in Vault only.

## Files

| File                       | Content                                               |
| -------------------------- | ----------------------------------------------------- |
| `<archive>.mpxar.didx`     | Names and metadata of the files of one item (PXAR v2) |
| `<archive>.ppxar.didx`     | Contents of the files of the same item                |
| `vault-manifest.json.blob` | What the snapshot holds. See below                    |
| `index.json.blob`          | The own manifest of PBS                               |

A snapshot of a run that was cancelled, or in which an item failed, can also hold
index files of the interrupted item, because PBS refuses to finish a snapshot with
an open index. Such an archive is not complete. Only the items that
`vault-manifest.json.blob` lists can be restored.

The archive name is `<item type>-<item name>`. Characters outside
`A-Z a-z 0-9 . _ -` become `_`, and the name is cut to 64 characters. Eight
hexadecimal digits of the SHA-256 of the item name follow when that changed the
name. The name is the same in every run, because PBS finds the unchanged data of
an item through it.

### Encryption

With a keyfile in the Destination, the snapshot has the format of the official
client with `--keyfile`:

- Every chunk and blob is encrypted with AES-256-GCM, each with a new random IV.
  Only `index.json.blob` is not. It has the crypt mode `encrypt` for each file, the
  fingerprint of the key, and an HMAC signature.
- The digest of a chunk is the SHA-256 of the data **and a secret that comes from the
  key**. PBS can still find equal chunks of one key, but cannot guess the content.
- PBS can read the notes, the backup ID and the archive names, which have the item
  names in them.

On a read, `internal/pbs` checks the signature first, then that the signed type, ID
and time are those of the snapshot, then the tag and the digest of each chunk. A file
that the manifest calls encrypted is refused when it is not. `pbsdest.OpenSnapshot`
compares the snapshot with `pbs.key_fingerprint` of the Restore Point, so that an
unencrypted snapshot cannot take the place of an encrypted one.

### Inside an archive

The root of an archive holds the staged files of the item, for every item type:

- A staged tar of a folder tree, such as `data.tar.zst`, becomes the folder `data`
  with the files themselves. Its index and listing files are left out. The folder
  has the mode, owner and time from `folder_meta.json` or `volumes.json`.
- A container image (`image.tar`) and a Database Dump (`database.sql`,
  `database.archive`, `database.rdb`) stay one file, without the compression of
  the Job, because PBS finds no unchanged data in a compressed file.
- Every other file is stored as it is, for example `folder_meta.json`.

The archive of a container also has:

| Path                          | Content                                                                                         |
| ----------------------------- | ----------------------------------------------------------------------------------------------- |
| `config.json`, `template.xml` | The settings of the container, and its Unraid template                                          |
| `image_ref.json`              | The digest of the image. Missing when the image has none                                        |
| `image.tar`                   | The image, only when it has no digest                                                           |
| `volumes.json`                | Each mount: source, target, `archive` (name of its folder plus `.tar`), and why it was left out |
| `volume_<16 hex digits>/`     | The files of one mount. A mounted single file is one file in that folder                        |

A plugin has `<name>.plg`, `plugin_meta.json`, and the folder `config` when it had
a configuration. `has_config` in `plugin_meta.json` says whether it had one, so a
lost folder is an error and not a plugin without settings.

A Flash Drive Backup is a `folder` item. `flash_items` in the manifest names it,
with its scope: `data` holds `/boot`, or only `/boot/config`. A reader must know
such an item before it restores it, because Vault never writes it to the running
flash drive, and sets `startArray="no"` in what it restores. The snapshot holds
`disk.cfg` as it was.

A restore makes the staged files again, with each folder as an uncompressed tar.
The engine then restores them as from any other Destination, with the same checks
of paths and links. Staging refuses hard links, special files, links in the root,
and two entries for one staged file.

### Reading a part of an archive

`<archive>.mpxar.didx` lists every file, with the place of its contents in
`<archive>.ppxar.didx`. The file picker reads only the first. A restore of some
files reads the first, and those chunks of the second that hold these files and
the files in the root of the archive. An archive in the older PXAR v1 format
(`<archive>.pxar.didx`), which Vault does not write, has both in one stream, so
listing it reads everything.

A Restore Request binds the checksums that the index of PBS has for both files. If
the snapshot has other content later, the approval is not valid any more.

## `vault-manifest.json.blob`

This is the `manifest.json` that every other Destination has, with one more key,
`pbs`. The metadata of the Restore Point in the database has the same key:

```json
{
  "version": 2,
  "job_name": "Documents",
  "job_id": 7,
  "backup_type": "full",
  "items": [
    {
      "name": "docs",
      "type": "folder",
      "id": "",
      "settings": { "path": "/mnt/user/docs" }
    }
  ],
  "item_sizes": { "docs": 1048576 },
  "item_types": { "docs": "folder" },
  "pbs": {
    "version": 1,
    "server_id": "tower-1a2b3c4d",
    "server_name": "Tower",
    "namespace": "unraid",
    "backup_type": "host",
    "backup_id": "tower-1a2b3c4d-job-7",
    "backup_time": 1798675200,
    "key_fingerprint": "f7:68:…:a6",
    "items": [
      {
        "name": "docs",
        "type": "folder",
        "archive": "folder-docs",
        "size": 1048576
      }
    ]
  }
}
```

- `items` at the top lists every item of the Job. `pbs.items` lists only those
  that the snapshot holds. An item that failed is in the first list only.
- `pbs.key_fingerprint` names the key that encrypted the snapshot. It is missing for
  an unencrypted one. `encryption` at the top is the setting of the Job, and says
  nothing about the snapshot: a keyfile encrypts what every Job stores. In the
  metadata of the Restore Point, `encryption` is `keyfile` or `none`.
- An item is identified by its name **and** type.
- `size` is the size before the deduplication and compression of PBS.
- `item_image_formats` and `item_image_digests` describe container images, as on
  other Destinations.
- `item_read_from` has, for each item, the time from which a change may be missing
  in the backup. The next incremental backup compares with it. `volumes_read_from`
  has an earlier time for some volumes of a container, by path on the host. Both
  are as on other Destinations.
- `pbs.version` counts apart from `version`. Raise it only when an earlier Vault
  would restore the snapshot wrongly. Add keys without raising it.

Each entry of `pbs.items` has a `checksum`: the `csum` that `index.json` lists for
`<archive>.mpxar.didx` and `<archive>.ppxar.didx`, joined by `+`. The Restore Point
keeps it, and Vault refuses to read an archive with another checksum. So nobody
who can write to the datastore can replace a backup without Vault noticing.

**Everything here is untrusted input**, because another server can have written it.
`RestorePoint.PBSSnapshot` refuses a record that is not complete, names a newer
version, or has a name that PBS does not accept.

## Import

`internal/runner/pbs_import.go` reads the manifests with `Client.Look`, which
uses plain downloads: a reader session would leave a task log on the server for
each snapshot.

- The namespace, backup ID and time come from the PBS listing. A manifest that
  names another ID or time, or another key than the snapshot has, is refused.
- An item counts only when its archive is in the snapshot, and its name must stay
  inside a folder.
- The Job is found by the backup group, never by the Job number or name alone. The
  Restore Points of a group go to the Job that has some of that group, to the Job
  that made it (same server ID, number and name), or to a new Job.
- `imported` in the metadata marks the point. `RestorePoint.ImportedFromPBS` keeps
  a retention policy from deleting it, and the points of the Job's own group keep
  their slots.

## When Vault deletes or loses a snapshot

`internal/runner/pbs_retention.go` has the rules. `judgePBSPoint` is the only code
that lets a record go because of what PBS lists.

- Vault deletes a snapshot only by the namespace, type, ID and time that a Restore
  Point records, never a whole group, and never one that another Restore Point on
  the same datastore names too.
- `restore_points.pbs_seen_on` is the server and datastore that last listed the
  snapshot. A record goes only if the snapshot was seen there before, and PBS now
  lists another finished snapshot of the group but not this one.
- In every other case where the snapshot is not listed, the record stays, and
  `unavailable_reason` says why. The next look that finds the snapshot clears it.
- PBS lists a snapshot while its backup runs. It has no `index.json.blob` until it
  is finished, so it does not count as another snapshot.

## Restore Point

The Restore Point has an empty `storage_path`, backup type `full`, no parent and
no checksums. Code that reads files by path must ask the
[support table](architecture.md) first, or treat an empty path as "no files".
