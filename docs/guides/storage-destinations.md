# Storage Destinations

Click **Browse** on a storage destination to see its files. The browser is read-only. You can also use it in replica mode.

Vault writes compressed (and optionally encrypted) backup archives to a storage destination. This page explains how to configure each supported type.

## Overview

![Storage type picker](../screenshots/13-add-storage-picker.png)

| Type                      | When to use                                                                                 |
| ------------------------- | ------------------------------------------------------------------------------------------- |
| **Local**                 | Unraid array share, directly attached USB/SSD, or any locally mounted path                  |
| **SFTP**                  | Any Linux/BSD server reachable by SSH — another NAS, a VPS, a cloud VM                      |
| **SMB**                   | Windows shares and Samba servers, including Synology and TrueNAS SCALE                      |
| **NFS**                   | NFS exports from Linux/BSD servers and most NAS devices                                     |
| **WebDAV**                | Stateless HTTP backup target — Nextcloud, ownCloud, Synology WebDAV, generic WebDAV servers |
| **S3**                    | AWS S3 and S3-compatible object storage — Backblaze B2, MinIO, Cloudflare R2, Wasabi        |
| **Google Drive**          | An offsite copy in a Google account you already have                                        |
| **Proxmox Backup Server** | Folders, containers, plugins and the flash drive, with deduplication by the server          |

---

### What a destination supports

Every type except [Proxmox Backup Server](#proxmox-backup-server), which holds folders, containers, plugins and Flash Drive Backups only, can hold the backups of all Backup Item types. Some features depend on deduplication:

| Feature                         | Classic | Deduplicated                    |
| ------------------------------- | ------- | ------------------------------- |
| Mount a Restore Point           | No      | Yes                             |
| Stream a backup without staging | No      | Yes                             |
| Orphan cleanup                  | Yes     | No, use **Run cleanup** instead |
| Staging beside the destination  | Local   | Local                           |

If a destination does not support an action, Vault hides or disables it. A request for it is refused with the reason.

## Local

| Field                             | Description                                                                                                                                                                                                                                                           |
| --------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Path**                          | Absolute path to a dedicated folder for Vault's backups (e.g. `/mnt/user/backups/vault`). The directory must exist and be writable by the `vault` process; Vault warns you when you save a path that does not exist. See [Allowed local paths](#allowed-local-paths). |
| **Stage beside this destination** | Stage temporary backup archives in a `.vault-stage` directory on this destination's disk rather than in cache pools or system temp. For a Job with Secondary Destinations, only the Primary Destination's setting applies.                                            |

**Notes:**

- Local destinations are the fastest option — no network overhead.
- Avoid putting backups on the same array as the source data if you want protection against disk failure.
- Vault wakes the destination disk when it writes data. Vault does not keep disks active between runs.
- **Use a dedicated folder.** Vault keeps its backups in `<job name>/<run>/` folders, plus `_vault/` for deduplicated data and database backups. Other files in the folder are never deleted, but a dedicated folder keeps backups easy to find and manage.
- **Staging beside the destination.** If you enable this option, Vault puts temporary archives in the hidden `.vault-stage` directory on the destination disk. This reduces the space that large archives use on cache drives. Vault excludes `.vault-stage` if the destination is inside the backup source.

### Allowed local paths

Vault runs as root, so it refuses local destinations that could expose system files to its cleanup (issue #514). The rules apply when you save or test a destination, and again every time Vault uses one. A saved destination that breaks them stops working until you edit its path. You can still delete it with **Keep backup files**.

| Rejected path                                                                                                                                                | Why                                                                |
| ------------------------------------------------------------------------------------------------------------------------------------------------------------ | ------------------------------------------------------------------ |
| An empty or relative path                                                                                                                                    | It would resolve against the daemon's working directory.           |
| `/`, `/usr` (including `/usr/local/emhttp`), `/etc`, `/boot`, `/root`, `/bin`, `/sbin`, `/lib*`, `/proc`, `/sys`, `/dev`, `/run`, and system parts of `/var` | System and Unraid WebGUI files, and anything below them.           |
| Any folder that contains one of those, such as `/var`                                                                                                        | It contains protected system files.                                |
| `/mnt`, `/mnt/user`, `/mnt/user0`, `/mnt/disks`, `/mnt/remotes`, `/mnt/addons`, `/tmp`, `/home`, `/opt`, `/srv`, `/media` themselves                         | Shared parents. Use a subfolder such as `/mnt/user/backups/vault`. |

Vault checks the path as typed and again after following symlinks, so a link that points at a protected location is rejected too. A pool or disk root such as `/mnt/backup_pool` is allowed. The directory picker cannot select its root listing or a rejected folder.

### Deleting a destination and its files

**Delete Storage & Files** removes only data that Vault can prove it owns:

- Restore points that Vault recorded for jobs on the destination
- Run directories that contain a Vault `manifest.json`
- The deduplication repository in `_vault/`

If another Destination uses the same folder, nothing is deleted and you can select **Keep backup files**. Two Deduplicated Destinations cannot use the same folder.

Vault's database backups in `_vault/` are kept, and so is everything else in the folder. If some files could not be removed, the destination is still deleted and the page shows a warning. If Vault cannot open or list the destination, nothing is deleted, the destination is kept, and you can select **Keep backup files**. Deleting a job or a restore point, and retention cleanup, follow the same rules.

---

## SFTP

| Field                    | Description                                                                                                                                                           |
| ------------------------ | --------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Host**                 | Hostname or IP of the SSH server                                                                                                                                      |
| **Port**                 | SSH port (default: `22`)                                                                                                                                              |
| **Username**             | SSH user with write access to the remote path                                                                                                                         |
| **Password**             | Password for the SSH user (not required if using a key)                                                                                                               |
| **Remote Path**          | Absolute path **on the SSH server** where Vault will store backups (e.g. `/volume1/vault-backups`). The directory must exist and the user must have write permission. |
| **Host Key Fingerprint** | Optional. The server's SHA-256 host key fingerprint, from `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub` on the server.                                           |

**Host key verification.** Vault uses the configured `known_hosts_file` or **Host Key Fingerprint** if present. If neither is present, Vault records the first key it receives in **Logs**. On later connections, Vault refuses a different key from that address.

If the network is untrusted, compare the fingerprint in **Logs** with the server's fingerprint. If you replace the server, Vault shows both fingerprints when the connection fails. Confirm the new fingerprint. Then enter it in **Host Key Fingerprint**. An unreadable `known_hosts_file` or an incorrectly formatted fingerprint causes an error.

**Tips:**

- Prefer key-based authentication for unattended backups. Add the Unraid server's public key (`~/.ssh/id_rsa.pub`) to the remote user's `~/.ssh/authorized_keys`.
- Test the connection before saving — Vault will attempt to list the remote directory and report any permission or connectivity errors.
- SFTP is the most broadly supported remote protocol and works with virtually any server running OpenSSH.
- Each upload pipelines up to 64 requests using compatible 32 KiB packets, including compressed or encrypted streams whose size is unknown. This avoids waiting for a network round trip per packet. **Parallel uploads** controls how many files Vault uploads at the same time. Vault uses pipelining for each file.

---

## SMB / CIFS

| Field        | Description                                                                                                                           |
| ------------ | ------------------------------------------------------------------------------------------------------------------------------------- |
| **Host**     | Hostname or IP of the SMB server                                                                                                      |
| **Share**    | The top-level SMB share name as configured on the server (e.g. `Backups`). This is the share name only — not a path.                  |
| **Path**     | Optional sub-folder **within the share** where Vault will write its data (e.g. `vault/my-server`). Leave blank to use the share root. |
| **Username** | SMB user with write access                                                                                                            |
| **Password** | SMB password                                                                                                                          |
| **Domain**   | Windows domain (leave blank for workgroup/Samba)                                                                                      |

**Understanding Share vs Path:**

```
SMB server: \\nas\Backups\vault\my-server
             └── host   └── share
                              └── path (sub-folder within share)
```

The **Share** field maps to the first component after the hostname. The **Path** field is everything after that.

**Tips:**

- SMB is the best choice for Synology NAS, Windows Server, and TrueNAS SCALE.
- Vault enforces a 30-second dial timeout so a misconfigured SMB destination will fail fast rather than hanging.

---

## NFS

| Field           | Description                                                                                                                                                          |
| --------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Host**        | Hostname or IP of the NFS server                                                                                                                                     |
| **Export Path** | The path the NFS server exports — matches the entry in `/etc/exports` on the server (e.g. `/mnt/user/backups`). This is what gets mounted, not a sub-path within it. |
| **Base Path**   | Optional sub-directory **within the mounted export** where Vault will write its data. Leave blank to use the export root directly.                                   |

**Understanding Export Path vs Base Path:**

```
NFS server exports: /mnt/user/backups
                     └── export path (what gets mounted)

Vault writes to:    /mnt/user/backups/vault/my-server
                                      └── base path (sub-folder within mount)
```

**Tips:**

- The export path must be listed in `/etc/exports` on the NFS server and the Unraid server's IP must be allowed.
- Vault uses NFS version 4 by default. Make sure that the server has `nfs-utils` or an equivalent package.
- NFS offers the lowest overhead for LAN backups to a Linux-based NAS.

---

## WebDAV

| Field                                  | Description                                                                                                                                                                                                        |
| -------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| **Server URL**                         | Full URL to the WebDAV endpoint, e.g. `https://nextcloud.example.com/remote.php/dav/files/username/` for Nextcloud or `https://webdav.example.com/` for a generic server. Must start with `http://` or `https://`. |
| **Username**                           | WebDAV username (leave blank for anonymous access — not recommended for production).                                                                                                                               |
| **Password / App Token**               | Password or app-specific token. For Nextcloud, generate an [app password](https://docs.nextcloud.com/server/latest/user_manual/en/session_management.html) under Settings → Security.                              |
| **Base Path**                          | Optional sub-folder under the server URL where Vault will write its data.                                                                                                                                          |
| **Allow self-signed TLS certificates** | Skip TLS validation. Only enable for trusted private servers.                                                                                                                                                      |
| **Chunk size (MiB)**                   | Optional. Files larger than this are split into independent WebDAV PUT requests with a manifest sidecar. Default `0` = 50 MiB. Set `-1` to disable chunking.                                                       |
| **Stall timeout (seconds)**            | Optional. Abort an upload if no bytes flow for this many seconds. Default `300`. Set `-1` to disable the stall watchdog.                                                                                           |
| **Overall request timeout (seconds)**  | Optional time limit for each WebDAV request. The default of `0` gives no time limit. Use this value for large backups on slow connections.                                                                         |

**Security Best Practices:**

- **Use a dedicated, least-privileged service account** scoped only to the backup directory — do not reuse a personal or admin account.
- **Avoid anonymous access for production backups.** Anonymous writes leave the destination open to unauthenticated tampering and prevent per-account auditing.
- **Always use TLS (`https://`).** WebDAV uses HTTP Basic or Digest authentication. Without TLS, Basic sends credentials in cleartext. Digest authentication also exposes credentials to attacks without TLS.
- **Restrict server-side write permissions to the backup path.** Configure the WebDAV server so the service account cannot read or modify other users' data.

**Notes:**

- WebDAV is **stateless HTTP**: each operation opens its own connection and closes it. This avoids the per-user concurrent-connection caps that affect SFTP/SMB on managed providers like Synology and TrueNAS.
- Vault uploads large WebDAV files in chunks and writes a small JSON manifest. If the network fails during an upload, Vault retries the current chunk.
- Existing non-chunked WebDAV backups remain readable. Vault detects a chunk manifest when present and falls back to the original single-file read path otherwise.
- Vault uses `gowebdav`'s auto-auth, so Basic and Digest authentication are negotiated automatically.
- For Nextcloud, the server URL **must** include `/remote.php/dav/files/<username>/` — the share-root WebDAV endpoint is not the file-storage endpoint.
- For ownCloud, use `/remote.php/webdav/`.

---

## S3 / S3-Compatible

| Field                           | Description                                                                                                                                                                                                            |
| ------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Bucket**                      | Existing S3 bucket name. Vault will not create the bucket for you.                                                                                                                                                     |
| **Region**                      | AWS region code (e.g. `us-east-1`). For S3-compatible providers, use the region required by the provider (e.g. `us-west-002` for Backblaze B2).                                                                        |
| **Access Key ID**               | IAM user access key with `s3:GetObject`, `s3:PutObject`, `s3:DeleteObject`, `s3:ListBucket` on the bucket.                                                                                                             |
| **Secret Access Key**           | Matching secret key.                                                                                                                                                                                                   |
| **Endpoint**                    | Optional. Required for S3-compatible providers. Examples: `https://s3.us-west-002.backblazeb2.com` (B2), `https://<account>.r2.cloudflarestorage.com` (R2), `http://minio.local:9000` (MinIO). Leave blank for AWS S3. |
| **Base Path**                   | Optional key prefix prepended to every object Vault writes.                                                                                                                                                            |
| **Force path-style addressing** | Enable for older S3-compatible servers (e.g. older MinIO) that do not support virtual-hosted-style buckets. For AWS S3, leave this setting off.                                                                        |
| **Upload timeout (minutes)**    | Optional. Hard ceiling on a single object upload (including multipart transfers). Default `0` = 240 (4 hours). Raise for very large files over slow links.                                                             |
| **Part size (MiB)**             | Part size for multipart uploads. A value of `0` uses 64 MiB. S3 permits a maximum of 10,000 parts. With the default part size, this gives a maximum of 625 GiB. The permitted part size is 5 to 5120 MiB.              |

**Provider notes:**

- **AWS S3** — Leave Endpoint blank. Region must match the bucket's region.
- **Backblaze B2** — Use the S3-compatible endpoint shown in your bucket's settings (e.g. `https://s3.us-west-002.backblazeb2.com`) and the matching region (`us-west-002`).
- **MinIO** — Set Endpoint to your MinIO base URL (`http://minio.local:9000`). Enable **Force path-style** for older releases.
- **Cloudflare R2** — Use endpoint `https://<account-id>.r2.cloudflarestorage.com` and region `auto`.
- **Wasabi** — Use endpoint `https://s3.<region>.wasabisys.com`.
- **MEGA S3** — Use the S3 endpoint from your MEGA storage settings. The `SignatureDoesNotMatch` error MEGA used to return on every PutObject is now handled automatically (see Tips).
- **IDrive E2 / iDrive360** — Use the regional endpoint shown in the IDrive panel. Same checksum-trailer handling as MEGA / B2.

**Tips:**

- Vault uses the AWS SDK v2's reusable client, which pools HTTP connections internally — a single S3 destination can sustain many concurrent uploads.
- Server-side encryption is your provider's responsibility. Vault's own encryption (Settings → Security) layers on top and protects backups even from the storage operator.
- **`SignatureDoesNotMatch` during upload.** Some S3-compatible providers reject the checksum trailer that the AWS SDK sends. The connection test can pass because it sends no file data. Vault omits the trailer when you set a custom **Endpoint**. Vault still uses its own SHA-256 verification. If the error continues, examine the endpoint URL and region.
- **Part size.** S3 permits a maximum of 10,000 parts for each upload. The maximum object size is `part_size × 10,000`. The 64 MiB default permits an object of approximately 625 GiB. Part sizes of 256 MiB, 512 MiB, and 1 GiB permit approximately 2.44 TiB, 4.88 TiB, and 9.77 TiB.

  Estimate peak upload memory as `part_size × 5 × parallel_uploads`. The default of three parallel uploads uses approximately 960 MiB with 64 MiB parts. With 1 GiB parts, it uses approximately 15 GiB. Set **Memory limit** under **Settings** → **General** → **Memory** to a value more than this estimate. Above this soft limit, the garbage collector runs more often. The Memory card identifies jobs that can exceed the limit. The run log shows a warning when an affected upload starts. AWS S3, Backblaze B2, MinIO, Cloudflare R2, and Wasabi accept parts from 5 MiB to 5 GiB.

---

## Google Drive

Vault keeps its backups in one folder of your My Drive. It cannot see your other files.

1. Select **Google Drive** and click **Connect Google Drive**.
2. Click **Copy code and open Google**. You can also open the address on your phone and type the code.
3. Sign in to Google, enter the code and allow access.
4. Vault shows **Connected to Google Drive**. Click **Test connection**, then save.

| Field             | Description                                                                                                                              |
| ----------------- | ---------------------------------------------------------------------------------------------------------------------------------------- |
| **Folder**        | The folder in My Drive. Vault creates it. The default is `Vault`. Give each Vault server that uses the same account a folder of its own. |
| **Client ID**     | Optional. See [Use your own Google client](#use-your-own-google-client).                                                                 |
| **Client secret** | Optional. The secret of that client.                                                                                                     |

**Notes:**

- Vault needs a sign-in with a code because Google does not send a browser back to a server on a home network.
- Backups count against the storage of the Google account. When the account is full, backups fail with an out-of-space error.
- Vault deletes old backups for good, not to the trash, so they free space at once. Empty folders do go to the trash, because deleting a folder would also delete files that Vault cannot see.
- Do not move or rename files in the folder.
- Google limits how fast an app can call Drive, and how much an account can upload in a day (750 GB for Workspace). A deduplicated destination makes fewer, larger files, but the first backup of a large server can take several days.
- Shared drives are not supported.
- Vault cannot tell two Google accounts apart. If you add two deduplicated destinations in different accounts, give their folders different names.
- **Encrypt the backups.** Google can read files that are not encrypted. Set a Backup Passphrase and turn on encryption for the Job.

**If access stops.** Google ends a sign-in when you remove Vault from your Google account, sometimes when you change your password, or after six months without use. Edit the destination and click **Reconnect**. Your backups stay where they are.

**On a new server.** Add the destination with the same Google account, folder and client. Google shows Vault only the files made with the same client, so a different client finds no backups.

### Use your own Google client

A build of Vault can have its own Google client. If yours has none, or if you want a Google quota that you do not share, create a client. It is free.

1. Open the [Google Cloud console](https://console.cloud.google.com/) and create a project.
2. Enable the [Google Drive API](https://console.cloud.google.com/apis/library/drive.googleapis.com) for it.
3. Open the [Google Auth Platform](https://console.cloud.google.com/auth/overview), click **Get started** and complete the form. Select **External** as the audience.
4. Under **Audience**, click **Publish app**. In testing mode, Google ends each sign-in after 7 days and scheduled backups stop. If the button is not available, Google wants a home page and a privacy policy address under **Branding** first.
5. Under **Clients**, create a client of the type **TVs and Limited Input devices**. No other type works.
6. Enter its client ID and client secret in Vault, then connect.

Google can show a warning that it has not verified the app. The app is your own, so you can continue.

Keep the client. Without it, Vault cannot see the backups that were made with it, although you can still download them from Drive yourself.

---

## Proxmox Backup Server

Vault can back up folders, containers, plugins and the flash drive to a Proxmox Backup Server (PBS) and restore them. Vault is tested with PBS 4.2.

**What you can back up:** a Job with folders, containers, plugins and the flash drive. PBS can be its only destination, or the Primary or an [additional destination](backup-jobs.md#multiple-storage-destinations-primary--secondary) next to others. Vault refuses a Job with VMs or ZFS datasets, and an encrypted Job on a PBS destination without a [keyfile](#encryption-on-proxmox-backup-server). The Job editor says why. A Job can use two PBS destinations, but not two with the same server, datastore and namespace: PBS lets only one backup at a time write into a group.

**In Proxmox Backup Server:**

1. Create a datastore, or choose an existing one. If you want a namespace for Vault, create that too. Vault does not create namespaces.
2. Under **Configuration** → **Access Control**, create a user and an API token for Vault. Copy the token secret: PBS shows it only once.
3. Give the role `DatastorePowerUser` on the datastore or the namespace to the user **and** to the token. A token never has more rights than its user.
4. On the **Dashboard**, click **Show Fingerprint** and copy the fingerprint.

**In Vault:** select **Proxmox Backup Server**, complete the fields, click **Test connection**, then save.

| Field                       | Description                                                                                                                                                                            |
| --------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Host**                    | Host name or IP address of the server, without `https://`.                                                                                                                             |
| **Port**                    | The default is `8007`.                                                                                                                                                                 |
| **Datastore**               | Name of the datastore.                                                                                                                                                                 |
| **Namespace**               | Optional. An existing namespace, such as `unraid/tower`. Blank uses the root of the datastore.                                                                                         |
| **Log in with**             | An API token (recommended), or a user name and password.                                                                                                                               |
| **API token ID**            | The token with its user, such as `vault@pbs!unraid`.                                                                                                                                   |
| **API token secret**        | Vault stores it encrypted and never shows it again.                                                                                                                                    |
| **User name**, **Password** | The user with its realm, such as `vault@pbs`. Vault stores the password encrypted and never shows it again.                                                                            |
| **Certificate check**       | How Vault knows that it talks to your server. See [Certificate check](#certificate-check-for-proxmox-backup-server).                                                                   |
| **Certificate fingerprint** | The SHA-256 fingerprint of the server certificate. PBS makes its own certificate by default, so you usually need it. Leave it blank if the certificate comes from a trusted authority. |
| **CA certificate**          | The certificate of your own authority, in PEM format. Shown when you select **Own CA certificate**.                                                                                    |
| **Bandwidth limit (Mbps)**  | Limits the data of backups and restores with this server. All parallel transfers share the limit. `0` means no limit.                                                                  |
| **Retention**               | Who deletes old backups: Proxmox Backup Server (the default) or Vault. See [Retention on Proxmox Backup Server](#retention-on-proxmox-backup-server).                                  |

**Token or password:** use an API token. You can revoke it without a new password for the user. A user with two-factor authentication cannot log in with a password here, and the test says so. With a password, Vault logs in by itself again when a login of PBS ends after two hours, so long runs continue.

**How Vault stores the backups:**

- Each Backup Run makes one snapshot with one archive for each folder, container, plugin or flash drive. The files are not packed, so you can browse and download them in PBS, unless they are encrypted.
- Each snapshot is a full backup, but Vault sends only the data that PBS does not have. A second run without changes sends almost nothing.
- Vault first copies a folder or a container to the [staging folder](backup-jobs.md), so that folder needs enough free space. A container starts again before Vault sends its data to PBS.
- All snapshots of a Job are in one backup group, `host/<server>-<random ID>-job-<number>`. The group stays the same when you rename the Job or the server. The Job name is in the notes of each snapshot.
- If one item fails, the snapshot has the others and the run is **partial**. If all fail, there is no snapshot.
- If you cancel a run, the snapshot has the items that had fully reached PBS. If none had, there is no snapshot.
- PBS keeps a snapshot only when the run completes it. If the connection to PBS is lost before that, the run has no snapshot on PBS, also not of the items that were already sent. The other destinations of the Job are not affected. A server that does not respond for 5 minutes counts as lost.
- You can restore a whole folder or container, or select single files and folders. Vault shows the file list without downloading the backup, and downloads only the data that it needs for the files you select.
- You cannot mount a Restore Point from PBS.
- Extended attributes and ACLs of files are not stored. This is the same on the other destination types.

**Containers:**

- The archive of a container has its settings, its template, its [Database Dump](backup-jobs.md) and one folder for each volume, `volume_<number>`. The file `volumes.json` names the volume of each folder.
- Vault stores the digest of the image, not the image. A restore downloads that image from its registry, or uses it when it is still on the server. If it is not available, the restore stops before it changes anything, and you can select **Use the image's current tag**.
- This is also so when another destination of the Job stores the images. Each destination can restore the container without the others.
- An image that you built has no digest. Vault then stores the image too, with a warning in the run log, and the restore needs no registry.
- Stop and start, Container Groups, Snapshot-and-Resume, Database Dumps and automatic updates work as with other destinations.
- Sockets, pipes and devices are not stored. The run log names them, and programs make them again. Each hard link becomes a separate file, and a sparse file is restored with its full size on disk.

**Plugins and the flash drive:**

- A plugin comes back with its installer and its configuration, as from any other destination.
- A Flash Drive Backup holds server secrets such as `vault.key`, the licence key and passwords. Everybody who can read the datastore can read them in a snapshot without encryption, so Vault shows a warning until the destination has a [keyfile](#encryption-on-proxmox-backup-server).
- Vault never restores a Flash Drive Backup onto the running flash drive. [Restore it to a staging folder, or download the ZIP or one file](disaster-recovery.md#restoring-a-flash-drive-backup). Vault then sets the array not to start on its own. The snapshot on PBS is not changed.
- **If you download the files in the PBS web UI,** or restore them with the official client, Vault cannot do that. Set `startArray="no"` in `config/disk.cfg` yourself before the first start.

**Next to other destinations:**

- PBS always gets the complete items, so each run with PBS stages every folder and container in full, also for an incremental or differential Job. Each item is still read from the source once, and a container stops once.
- Classic destinations keep their Backup Chains: from the same copy, each stores only what changed since its own last Restore Point. This needs extra staging space for the changes.
- If PBS is offline when a run starts, the run continues without it and reads only the changes, as in a Job without PBS.

**What PBS does instead of Vault:**

- **Retention,** unless you change it. See [below](#retention-on-proxmox-backup-server).
- **Verification.** Add a verify job in PBS. **Verify backups after writing** has no effect there. Verification after a backup and scheduled Verification check the other destinations of the Job, and Vault reports that it skips PBS.
- **Restore Drills.** A drill tests the newest backup on another destination of the Job, and the Activity Log says so. If PBS is the only destination, there are no drills.

**Notes:**

- **Another login.** PBS makes the token or user that created a backup group its owner, and refuses backups and restores from another login. When you change the token or the user, select **Change Owner** for each group of Vault in PBS (**Datastore** → **Content**). Vault warns you when Restore Points exist. Only a change from a token to its own user needs no new owner.
- **A second server with a copy of the Vault database** writes into the same backup groups. Set up a second server without the copy.
- **If the certificate is not trusted,** the test shows the fingerprint that the server presented. Compare it with the one on the PBS dashboard before you enter it. If they are different, another server can be answering.
- **When you change the host, port, datastore, user or certificate check,** enter the token secret or password again. Vault does not send a saved secret to a different server.
- **PBS gives the same answer for a datastore that does not exist and for a token without rights.** The message of the test names both causes.
- **Space.** PBS hides the size of the datastore from a token that has rights on a namespace only. The storage card then shows the space as unavailable.
- **Deduplication.** PBS deduplicates by itself, so the destination has no deduplication option.
- Deleting the destination removes it from Vault only. Vault cannot delete files on PBS, so **Delete Vault backup files** is not available.
- `vault recover` does not support PBS. The Disaster Recovery Kit lists the connection details without the secret.

### Certificate check for Proxmox Backup Server

| Choice                               | Use it when                                                                                                                                     |
| ------------------------------------ | ----------------------------------------------------------------------------------------------------------------------------------------------- |
| **Trusted authority or fingerprint** | The normal choice. Enter the fingerprint for the certificate that PBS made itself, or leave it blank for a certificate from a public authority. |
| **Own CA certificate**               | Your own authority signed the certificate. Vault then trusts only this authority, and **Host** must be a name in the certificate.               |
| **No check (not secure)**            | Only for a short test.                                                                                                                          |

> **Warning:** With **No check**, Vault accepts every certificate. Someone on the network can pretend to be your server, and receive the login and the backups. A fingerprint also works with a self-signed certificate, so you do not need this choice. Each Backup Run writes a warning to its log while the check is off.

A fingerprint must be entered again when PBS gets a new certificate. A CA certificate stays valid for new certificates of the same authority.

### Encryption on Proxmox Backup Server

A PBS destination encrypts with a **PBS keyfile**, not with the Backup Passphrase. It is the same keyfile that `proxmox-backup-client` uses, so the official client can restore the backups of Vault with it, and Vault can read encrypted snapshots of the official client.

1. Use a keyfile that you have, or make one on a computer with the official client: `proxmox-backup-client key create encryption-key.json`. The passphrase is optional (`--kdf none` makes a keyfile without one). Vault does not make keyfiles.
2. **Keep a copy of the keyfile and its passphrase outside the server.** Without them, nobody can restore the backups. They are not in the Disaster Recovery Kit, which only shows the fingerprint of the key.
3. In the destination, click **Import keyfile**, pick the file, enter its passphrase if it has one, and save. Vault opens the keyfile before it saves it, and stores both encrypted with `vault.key`.

What it does:

- Vault encrypts everything that it stores on this destination before it leaves the server, for every Job, also for a Job with **Encryption** set to **None**. Backups from before the import stay unencrypted.
- A Job with encryption can use a PBS destination only when it has a keyfile. Vault refuses it otherwise. The other destinations of the Job still use the Backup Passphrase.
- You can browse encrypted backups and restore single files in Vault as usual, without a passphrase.
- PBS still sees the backup group, the time, the Job name in the notes, the archive names (`folder-<item name>`) and the sizes. It cannot see the names or the contents of the files.
- The PBS web UI cannot browse encrypted snapshots. A PBS verify job works, but it can only check that the data did not change on the disk.
- Unchanged data is still not sent again. The first backup after the import sends everything once.
- Vault checks the signature of an encrypted snapshot before a restore. If somebody changed the snapshot or put another one in its place, Vault restores nothing.
- Vault cannot check who made a snapshot without encryption. See [Importing backups](#importing-backups-from-proxmox-backup-server) before you import one.

**Another keyfile:** you cannot remove or replace the keyfile while an encrypted Job uses the destination, or while a Restore Point needs it. To use another keyfile, add a second Proxmox Backup Server destination, and select it in the Job. Keep the first destination until you do not need its Restore Points. You can import the same key again, for example with another passphrase.

### Retention on Proxmox Backup Server

The **Retention** setting of the destination says who deletes old backups there.

| Setting                                        | Who deletes old backups                                                                                                       | When you delete a Restore Point, or a Job with its backup files |
| ---------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------- |
| **Managed by Proxmox Backup Server** (default) | A prune job that you add in PBS. The retention policy of a Job does not apply                                                 | Vault removes only its record. The snapshot stays on PBS        |
| **Managed by Vault**                           | Vault, after each run, by the [retention policy](backup-jobs.md#retention) of each Job. Do not add a prune job in PBS as well | Vault deletes the snapshot, and then its record                 |

- In both modes, add a garbage collection job in PBS. It frees the space of deleted snapshots.
- Vault deletes only a snapshot that one of its Restore Points names. It never deletes other snapshots, or a whole backup group.
- A snapshot that is **protected** in PBS stays, and the Activity Log says so. To delete it, remove the protection in PBS first.
- A retention policy never deletes an [imported backup](#importing-backups-from-proxmox-backup-server), and does not count it.
- When you change the setting to **Managed by Vault**, the next run deletes every snapshot that the policy of the Job does not keep. With Long-Term Retention, the preview in the Job editor shows how many these are after you save the destination.

**Snapshots that were deleted on PBS.** After each run and with each health check, Vault looks which snapshots still exist:

- If PBS still shows other backups of the Job but not this one, Vault removes the Restore Point from its list.
- If PBS shows no backup of the Job at all, Vault keeps the Restore Points and marks them **Unavailable**. PBS gives the same answer when all backups were deleted and when the login changed or lost its rights. Check the login and the destination. When the backups are visible again, the mark goes away at the next check.
- A Restore Point is also marked **Unavailable**, and kept, if you changed the destination to another server or datastore that does not have its snapshot.
- If PBS does not answer, Vault changes nothing.

**If the connection is lost at the end of a run,** Vault does not know at first whether PBS has the snapshot, so it looks for up to one minute. If it still cannot tell, the run fails with a message. Then look in PBS: import the snapshot, or delete it there.

**When you delete a Job with its backup files,** the Activity Log says how many snapshots Vault deleted, how many stay because they are protected or because another Job needs them, and how many it did not find.

### Importing backups from Proxmox Backup Server

A Vault that does not have the Restore Points, such as one on a new server, can read them from PBS. For all steps after a server failure, see [Recovering from Proxmox Backup Server](disaster-recovery.md#recovering-from-proxmox-backup-server).

1. Add the PBS destination with the datastore and the namespace of the backups, and import the [keyfile](#encryption-on-proxmox-backup-server) if they are encrypted.
2. Click **Import** on its card. Vault lists the backups of all Vault servers in that namespace that it does not have yet, and names the server and the Job of each. It ignores the backups of other programs.
3. Select the backups and click **Import**.

- **Who made it.** Only a backup that is encrypted with your keyfile proves who made it. Everybody who can write to the datastore can make the others, with any server name and any content. If the destination has a keyfile, Vault marks a backup without encryption and does not select it. Import it only when you know it, for example from the time before the keyfile. It goes to a Job of its own.
- **Jobs.** Each Job of the other server becomes a new, disabled Job without a schedule. If a Job with that name exists here, the new one gets the name of the server too. Vault never adds the backups of another server to one of your own Jobs. If you deleted a destination and add it again, its Job gets the destination and its Restore Points back.
- **Settings.** The new Job gets the folders, the exclusions and the main options. Settings that Vault does not know, or that are unusually large, stay out.
- **Folders on the flash drive.** Vault never restores a folder of an imported backup to `/boot`. Choose a folder under `/mnt`.
- **New backups** of such a Job go to a new backup group. Vault never writes into the group of the other server.
- **Retention.** Vault's retention never deletes an imported backup, also with **Managed by Vault**, because another server may still use it. This includes backups of this server that you import again.
- **Status.** An imported backup does not count as a run of your Job on the Dashboard.
- **Deleting.** Delete an imported backup yourself in Vault or in PBS, or with a prune job in PBS. With **Managed by Vault**, deleting an imported Restore Point in Vault, or its Job with the backup files, deletes the snapshot too.
- **Again.** You can scan and import as often as you like. Vault adds only what it does not have.
- **Refused backups.** The list shows each backup that Vault cannot import, and why: the keyfile is missing or is another one, a newer Vault made it, its manifest was changed, or its time is more than a day in the future. Items that are not in the snapshot are left out, and the list says how many.
- **Many backups.** One scan starts with the newest backups. It reads at most 1000 and takes at most 90 seconds. If some are left, Vault says how many. Click **Look for older backups** to go on.

**If the scan finds nothing,** the login may not see the backups. PBS hides the backups of another token, and gives an empty list instead of an error. Do one of these, then click **Scan again**:

- Give the role `DatastoreReader` on the datastore or the namespace to the token **and** to its user, or to the user if you log in with a password. Vault can then import and restore these backups, but cannot delete them.
- In PBS, open **Datastore** → **Content** and select **Change Owner** for each group. The new owner is the token or user of this Vault. Do this only when the old server no longer uses the group, because its backups fail afterwards.

Also check that the destination has the right datastore and namespace.

---

## Testing a Connection

After filling in the fields, always click **Test connection** before saving. What the test checks depends on the destination type:

- **All types** — the destination is reachable and the credentials work.
- **Local, SFTP, NFS, WebDAV** — Vault also writes and deletes a small test file, so write access is confirmed. On local destinations the test file has a unique name, so an existing file is never overwritten.
- **Google Drive** — Vault writes, reads and deletes a small test file.
- **S3** — Vault only checks that the bucket exists and is accessible (no data is written).
- **SMB** — Vault only lists the configured directory (no data is written).
- **Proxmox Backup Server** — Vault checks the certificate, the login, the datastore and the namespace (no data is written).

If the test fails, correct the problem before you save. An S3 or SMB test can pass on a read-only bucket or share because the test does not write data.

### Re-verifying a Saved Destination

- **Test (Storage card)** — on the primary daemon, clicking **Test** on a saved destination runs a persisted health check (`POST /api/v1/storage/{id}/health-check`), updates the `Healthy` / `Unhealthy` badge immediately, refreshes capacity on success, and clears the Dashboard `Needs attention` banner once reachable. In read-only replica mode, **Test** runs a stateless connectivity probe without mutating primary state.
- **Reset breaker** — closes an open circuit breaker and immediately runs a persisted health check so a recovered destination clears both `Breaker open` and `Unhealthy` in one click.
- **Completed Backup Runs** — a `completed` or `partial` backup run that backs up at least one item automatically clears a prior stale `Unhealthy` status for that destination.

### Health checks and storage that sleeps

Vault checks every destination once a day in the background and shows the result as a `Healthy` or `Unhealthy` badge. Repeated failures open the destination's circuit breaker.

These results never stop a backup. When a Backup Run starts, Vault tests each of its destinations again. If a test fails, Vault tries twice more, after 2 and then 4 seconds, so a NAS that is still starting its file service is not missed. A backup fails a destination only if it is still offline after the last try. The run log records the result of each check. An open breaker only stops Vault from retrying a failed backup automatically. To stop a backup while it is still checking its destinations, cancel the Job; Vault then records no run.

For storage that is powered off between backups, such as a NAS that wakes on a schedule just before its backup window, select **Check health only when a backup starts** on the destination. Vault then:

- skips the daily background health check for it, so it is never marked `Unhealthy` while asleep;
- shows an `On demand` badge instead of `Healthy` or `Unhealthy`. Each backup saves its run-start check as the last check, and you can hover the badge to see it;
- does not count a failed check towards the Dashboard **Needs attention** banner or the Global Dead Man's Switch. An open breaker still counts;
- clears any failure and open breaker left by earlier background checks when you turn the option on;
- if a job no longer backs up to it but it still holds that job's old restore points, retention waits until it is reachable after a later run. The run log notes this once per run, without a warning.

**Test** on the Storage card still checks the destination when you ask, and each Backup Run still checks it when it starts.

---

## Importing Existing Backups

If you have existing native Vault backups on a storage destination, you can import them:

1. Go to **Storage** and find the destination
2. Click **Import** on the destination card
3. If your backups are in a sub-folder, enter the sub-folder path in the **Subfolder** field
4. Click **Scan** — Vault lists all native Vault backups that contain a Vault `manifest.json`
5. Select the backups to import and click **Import**

Vault shows imported native Vault backups as restore points on their jobs.

A Proxmox Backup Server destination has no sub-folders, and its Jobs are imported in another way. See [Importing backups from Proxmox Backup Server](#importing-backups-from-proxmox-backup-server).

### AppData Backup (`ab_*`) Archives and Previous-Import Repair

AppData Backup archives (`ab_YYYYMMDD_HHMMSS` folders) are **not** imported through the native Vault backup importer and cannot be restored through the native container restore pipeline.

- **New migrations:** Use **Storage → Migrate from AppData Backup** (`/migration`) to discover, inventory, verify, and import AppData Backup sets into read-only **Legacy History Jobs** with dedicated legacy artifact restoration. See the [AppData Backup Migration Guide](appdata-backup-migration.md) for the complete walkthrough.
- **Previous imports:** If you previously imported AppData Backup archives using Vault's older importer, those records are **not restorable** until repaired. Open **Storage → Repair Previous Imports** to rescan and idempotently upgrade eligible records into the guided Migration Session model. Ambiguous, conflicting, or unverifiable records are left untouched with review warnings and are never automatically deleted or merged.

---

## Encryption

If you enable age encryption for a classic backup job, Vault encrypts its archives before upload. Keep the Backup Passphrase in a safe place. Use the passphrase to restore the encrypted backup.

Vault applies age encryption the same way for all storage types.

---

## Next steps

- Create a job that writes to your new destination: [Backup Jobs](backup-jobs.md)
- Keep a copy of your settings with your data for recovery: [Disaster Recovery](disaster-recovery.md)
