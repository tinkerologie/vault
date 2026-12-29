# Proxmox Backup Server (PBS) Integration Research

**Date:** 2026-12-29  
**Target:** `tinkerologie/vault` (Go 1.27.5, pure-Go `CGO_ENABLED=0` per [ADR 0001](../adr/0001-pure-go-daemon-and-embedded-ui.md), AGPL-3.0)  
**Primary Sources:** Official PBS 4.2.16-3 documentation (`pbs.proxmox.com/docs/`), live upstream PBS Rust source (`git.proxmox.com/?p=proxmox-backup.git`), official Proxmox APT package indexes (`download.proxmox.com/debian/pbs-client/`), and primary GitHub repositories for Go implementations.

> **Upstream Mirror Note:** The read-only GitHub mirror `github.com/proxmox/proxmox-backup` stopped syncing at commit `4940514b` (`3.2.4-1`, 2024-06-05). All PBS 3.4/4.x protocol, API, permission, and static-packaging claims in this document are verified against the live upstream repository at `https://git.proxmox.com/?p=proxmox-backup.git` (`HEAD`) and the PBS 4.2 documentation at `https://pbs.proxmox.com/docs/`.

---

> **Update, 2026-12-29:** a live check against PBS 4.2 found two defects and missing connection options in `pbs-plus/pxar` v0.45.0. See [ADR 0023](../adr/0023-proxmox-backup-server-destination.md#library-check).
>
> **Update, 2026-12-30:** measured with PBS 4.2.16 for [#1117](https://github.com/tinkerologie/vault/issues/1117): `PUT /dynamic_index` wants the **start** offset of each chunk, while the checksum of `dynamic_close` covers the end offsets; `dynamic_close` refuses an index without chunks; `GET .../namespace?parent=` also confirms a namespace that does not exist; and Go 1.27's `net/http` can speak HTTP/2 on the upgraded connection, so `golang.org/x/net/http2` is not needed. See [Testing against Proxmox Backup Server](../agents/pbs-testing.md#what-pbs-does-not-tell).

## Executive Summary

1. **Wire Protocol (PBS 3.x & 4.x):** The PBS backup and restore protocols (`proxmox-backup-protocol-v1` and `proxmox-backup-reader-protocol-v1`) have remained backwards-compatible across PBS 3.x and 4.x. Management operations (status, snapshots, forget, prune, namespaces, catalog browsing) use standard HTTPS REST endpoints under `/api2/json/admin/datastore/{store}/...`, while data transfer upgrades `GET /api2/json/backup` or `GET /api2/json/reader` via HTTP/1.1 `101 Switching Protocols` to raw HTTP/2 over the same TLS socket.
2. **PBS Web UI Browsability:** Unencrypted file backups are browsable in the PBS Web UI via `GET /api2/json/admin/datastore/{store}/catalog` in two ways:
   - **PXAR v1 (`*.pxar.didx`, all PBS versions):** Requires uploading **`catalog.pcat1.didx`** alongside the archive.
   - **PXAR v2 (`*.mpxar.didx` + `*.ppxar.didx`, PBS 3.2.5+ / 4.x):** PBS reads the `.mpxar.didx` metadata index directly via `pxar::accessor::Accessor`; no separate `catalog.pcat1.didx` is created.
   - **Encrypted backups cannot be browsed in the PBS Web UI** in either format (`cannot decode '{file_name}' - is encrypted`); browsing encrypted snapshots requires a client holding the encryption key over the reader protocol.
3. **Pure-Go Ecosystem Reality:** Only **two** active, pure-Go (`CGO_ENABLED=0`) PBS protocol implementations exist; all other notable Go repos are either CGO wrappers (`elbandi/go-proxmox-backup-client`), server-side proxies (`tizbac/pmoxs3backuproxy`), deprecated (`jochumdev/pback`), or archived (`abbbi/pbsnbd`):
   - **`github.com/pbs-plus/pxar`** (MIT, pure Go, extracted from `pbs-plus/pbs-plus` in April 2026): Implements PXAR v1/v2 encoder/decoder/accessor, exact casync Buzhash + `PayloadChunker`, `catalog.pcat1`, AES-256-GCM + PBKDF2 `_id_key` + Scrypt/PBKDF2 keyfiles, and raw HTTP/2 backup + reader clients. Missing `.fidx` (fixed-index) backup support and REST management APIs (trivial to add). Small standalone bus factor (extracted April 2026, 0 stars standalone, though actively used by `pbs-plus/pbs-plus` at `v0.45.0`).
   - **`github.com/Salvanza/salvanza_client`** (formerly `tizbac/proxmoxbackupclient_go`, GPL-3.0, 512 stars, very active): Mature pure-Go PBS client (files + disk images + restore + encryption), but structured as an application monorepo with local `replace` directives (not cleanly `go get`-able as a library). Note that Vault itself is **AGPL-3.0**, which is license-compatible with GPL-3.0 under GPLv3/AGPLv3 Section 13 (combined work under AGPL-3.0) as well as MIT.
   - **In-house pure-Go implementation** (or adopting/vendoring selective MIT packages from `pbs-plus/pxar` plus a thin Vault-owned REST + H2 + `.fidx` layer) is tractable and aligns cleanly with ADR 0001.
4. **`proxmox-backup-client-static` Binary Reality:** Since June 2025, Proxmox publishes an official statically linked x86*64 Linux build (`proxmox-backup-client-static`, built with `-C target-feature=+crt-static` and `OPENSSL_STATIC=1`, ~33 MiB unpacked) inside a `.deb` package on `download.proxmox.com/debian/pbs-client/` (versions 3.4.x on Bookworm and 4.0–4.2+ on Trixie). It runs on non-Debian Linux (including Slackware-based Unraid) without shared library dependencies, supports non-interactive automation via `PBS*\*`env vars and`--output-format json`, and supports single-file restore without FUSE via `restore --pattern`. Key caveats: it uses a pure-Rust DNS resolver (no NSS/mDNS `.local`), only accepts filesystem paths/block devices (no stdin tar streaming for `.pxar`), auto-loads `~/.config/proxmox-backup/encryption-key.json`if present unless isolated, and adds an external binary lifecycle/distribution surface (AGPL-3.0 — same license as Vault, and invoking a user-installed binary via`exec.Command` avoids linking regardless).

---

## Section A: PBS Wire Protocol & REST/HTTP2 API (PBS 3.x & 4.x)

### A.1 Authentication

Default server port is **`8007`** over HTTPS (`https://<host>:8007`).  
Sources: [Backup Client Usage](https://pbs.proxmox.com/docs/backup-client.html), [User Management](https://pbs.proxmox.com/docs/user-management.html), [`pbs-client/src/http_client.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=pbs-client/src/http_client.rs;hb=HEAD), [`src/server/auth.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=src/server/auth.rs;hb=HEAD).

1. **API Token Authentication (Recommended for Automation):**

   - Token identifier format: `user@realm!tokenname` (e.g., `vault@pbs!unraid`).
   - HTTP header sent by official `pbs-client/src/http_client.rs`:

     ```http
     Authorization: PBSAPIToken <user>@<realm>!<tokenname>:<percent-encoded-secret>
     ```

   - **Important syntax detail (PBS vs PVE):** Unlike Proxmox VE (`PVEAPIToken=user@realm!id=secret`), PBS uses a **colon (`:`)** between token ID and secret. Server-side header parsing accepts **both** a space (`PBSAPIToken <id>:<secret>`) and an equals sign (`PBSAPIToken=<id>:<secret>`) after the scheme name (`v.starts_with("PBSAPIToken ") || v.starts_with("PBSAPIToken=")`), and percent-decodes the secret ([pbs-devel patch](https://lore.proxmox.com/all/65564cb2-c39c-e850-2103-8213388f1dde@proxmox.com/t), [User Management docs](https://pbs.proxmox.com/docs/user-management.html)). Follow `pbs-client` and send `Authorization: PBSAPIToken <id>:<percent-encoded-secret>`.
   - API tokens do **not** require `CSRFPreventionToken` on mutating requests.
   - Effective privileges of an API token are the **intersection** of the parent user's privileges and the token's own ACL entries (tokens start with zero permissions when created).

2. **Username/Password Ticket Flow:**
   - Obtain a ticket via `POST /api2/json/access/ticket` with JSON or form body `{ "username": "user@realm", "password": "..." }`.
   - Response JSON (`data` envelope): `{ "ticket": "PBS:user@realm:...", "CSRFPreventionToken": "...", "username": "user@realm" }`.
   - Subsequent requests pass:
     - `Cookie: PBSAuthCookie=<percent-encoded-ticket>`
     - `CSRFPreventionToken: <token>` on all non-GET (`POST`, `PUT`, `DELETE`) requests.
   - Tickets expire after 2 hours and must be refreshed.

### A.2 Exact PBS Privilege Matrix & Built-In Roles

All ACL paths are hierarchical under `/datastore/{store}` or `/datastore/{store}/{namespace}` (e.g., `/datastore/backups/unraid/app1`).  
Sources: [User Management](https://pbs.proxmox.com/docs/user-management.html), [Backup Storage](https://pbs.proxmox.com/docs/storage.html), [`pbs-api-types/src/acl.rs`](https://raw.githubusercontent.com/proxmox/proxmox-backup/master/pbs-api-types/src/acl.rs), [`src/api2/admin/datastore.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=src/api2/admin/datastore.rs;hb=HEAD), [`src/api2/backup/mod.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=src/api2/backup/mod.rs;hb=HEAD), [`src/api2/reader/mod.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=src/api2/reader/mod.rs;hb=HEAD), [`src/api2/admin/namespace.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=src/api2/admin/namespace.rs;hb=HEAD).

**Ownership Rule:** `Datastore.Backup` implicitly grants read, list, verify, catalog, and restore access **only for backup groups owned by the authenticating user or one of its API tokens** (`check_backup_owner`). Similarly, `Datastore.Prune` allows deleting/pruning **only owned backup groups**.

| Operation                             | Endpoint                                                       | Minimum Privilege (Owned Groups)                                                       | Privilege for Any Group                                         | Notes / Caveats                                                                                                                                                                                                  |
| ------------------------------------- | -------------------------------------------------------------- | -------------------------------------------------------------------------------------- | --------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **List Datastores**                   | `GET /api2/json/admin/datastore`                               | `Datastore.Audit` or `Datastore.Backup` on `/datastore/{store}` (or any NS priv below) | `Datastore.Audit`                                               | Returns accessible datastores.                                                                                                                                                                                   |
| **Test Connection & Capacity/Status** | `GET /api2/json/admin/datastore/{store}/status`                | `Datastore.Audit` or `Datastore.Backup` on `/datastore/{store}`                        | `Datastore.Audit` or `Datastore.Backup` on `/datastore/{store}` | **Gotcha:** If the token only has permissions on a **sub-namespace** (`/datastore/{store}/{ns}`) and NOT on `/datastore/{store}`, `status` succeeds (doesn't 403) but returns **`total: 0, used: 0, avail: 0`**! |
| **Create Backup**                     | `GET /api2/json/backup` (H2 upgrade)                           | `Datastore.Backup` on `/datastore/{store}[/{ns}]`                                      | `Datastore.Backup` (+ group ownership)                          | Creates group owned by caller if new; fails if existing group has different owner.                                                                                                                               |
| **List Groups**                       | `GET /api2/json/admin/datastore/{store}/groups`                | `Datastore.Backup` (owned only)                                                        | `Datastore.Audit`                                               | Optional `ns` query param.                                                                                                                                                                                       |
| **List Snapshots**                    | `GET /api2/json/admin/datastore/{store}/snapshots`             | `Datastore.Backup` (owned only)                                                        | `Datastore.Audit`                                               | Optional `ns`, `backup-type`, `backup-id`.                                                                                                                                                                       |
| **List Snapshot Files**               | `GET /api2/json/admin/datastore/{store}/files`                 | `Datastore.Backup` (owned only)                                                        | `Datastore.Audit` or `Datastore.Read`                           | Returns manifest file list (`filename`, `size`, `crypt-mode`).                                                                                                                                                   |
| **Browse Catalog (REST)**             | `GET /api2/json/admin/datastore/{store}/catalog`               | `Datastore.Backup` (owned only)                                                        | `Datastore.Read`                                                | Fails on encrypted snapshots.                                                                                                                                                                                    |
| **Download Single File (REST)**       | `GET /api2/json/admin/datastore/{store}/pxar-file-download`    | `Datastore.Backup` (owned only)                                                        | `Datastore.Read`                                                | Unencrypted only; can stream single file or directory as `.zip` / `.tar.zst` (`tar=true`).                                                                                                                       |
| **Restore (Reader H2)**               | `GET /api2/json/reader` (H2 upgrade)                           | `Datastore.Backup` (owned only)                                                        | `Datastore.Read`                                                | Required for encrypted restore and full-archive restore.                                                                                                                                                         |
| **Forget Single Snapshot**            | `DELETE /api2/json/admin/datastore/{store}/snapshots`          | `Datastore.Prune` (owned only)                                                         | `Datastore.Modify`                                              | Protected snapshots cannot be deleted until unprotected.                                                                                                                                                         |
| **Delete Entire Group**               | `DELETE /api2/json/admin/datastore/{store}/groups`             | `Datastore.Prune` (owned only)                                                         | `Datastore.Modify`                                              | Deletes all unprotected snapshots in group.                                                                                                                                                                      |
| **Prune Group**                       | `POST /api2/json/admin/datastore/{store}/prune`                | `Datastore.Prune` (owned only)                                                         | `Datastore.Modify`                                              | Supports `dry-run`, `use-task`, and `keep-*` options.                                                                                                                                                            |
| **Prune Datastore / NS**              | `POST /api2/json/admin/datastore/{store}/prune-datastore`      | `Datastore.Prune` on `/datastore/{store}[/{ns}]` (owned only)                          | `Datastore.Modify`                                              | Runs async worker task (returns UPID).                                                                                                                                                                           |
| **List Namespaces**                   | `GET /api2/json/admin/datastore/{store}/namespace`             | Any of `Audit`, `Modify`, `Read`, `Backup`, `Prune`, `Verify` on NS or child           | `Datastore.Audit`                                               | Accepts `parent`, `max-depth`.                                                                                                                                                                                   |
| **Create / Delete Namespace**         | `POST` / `DELETE /api2/json/admin/datastore/{store}/namespace` | `Datastore.Modify` on `/datastore/{store}[/{parent}]`                                  | `Datastore.Modify`                                              | `DatastorePowerUser` does **not** include `Datastore.Modify`, so namespace creation requires admin/modify setup.                                                                                                 |
| **Verify**                            | `POST /api2/json/admin/datastore/{store}/verify`               | `Datastore.Backup` (owned only)                                                        | `Datastore.Verify`                                              | Returns UPID.                                                                                                                                                                                                    |
| **Garbage Collection**                | `POST /api2/json/admin/datastore/{store}/gc`                   | `Datastore.Modify` on `/datastore/{store}`                                             | `Datastore.Modify`                                              | Server-wide datastore operation (not namespace-scoped).                                                                                                                                                          |

**Recommended Built-In Roles for Vault Users/Tokens:**

- **`DatastoreBackup`**: Backup + list/restore/verify owned groups (cannot prune/forget).
- **`DatastorePowerUser`**: Backup + list/restore/verify + **prune/forget** owned groups — ideal least-privilege role for a Vault destination token when Vault owns retention/pruning (note: namespaces must be pre-created or `DatastoreAdmin` used if Vault creates namespaces automatically).
- **`DatastoreAdmin`**: Full control over an existing datastore (including namespace creation/deletion and non-owned group access).

### A.3 Backup Protocol (`proxmox-backup-protocol-v1`)

Sources: [Backup Protocol](https://pbs.proxmox.com/docs/backup-protocol.html), [File Formats](https://pbs.proxmox.com/docs/file-formats.html), [Technical Overview](https://pbs.proxmox.com/docs/technical-overview.html), [`src/api2/backup/mod.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=src/api2/backup/mod.rs;hb=HEAD), [`pbs-client/src/backup_writer.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=pbs-client/src/backup_writer.rs;hb=HEAD), [`pbs-datastore/src/chunker.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=pbs-datastore/src/chunker.rs;hb=HEAD), [`pbs-datastore/src/manifest.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=pbs-datastore/src/manifest.rs;hb=HEAD).

1. **Connection Upgrade:**

   - Client sends an HTTP/1.1 request over TLS:

     ```http
     GET /api2/json/backup?store=<store>&backup-type=<host|vm|ct>&backup-id=<id>&backup-time=<unix-sec>[&ns=<ns>][&benchmark=false][&debug=false] HTTP/1.1
     Host: <host>:<port>
     Authorization: PBSAPIToken <id>:<secret>
     Connection: upgrade
     Upgrade: proxmox-backup-protocol-v1
     ```

   - Server validates privileges, backup group ownership, and checks that `backup-time` is **strictly newer** than the last snapshot in the group (`backup timestamp is older than last backup`) and that the snapshot directory does not already exist.
   - Server responds with `HTTP/1.1 101 Switching Protocols` + `Connection: upgrade` + `Upgrade: proxmox-backup-protocol-v1`.
   - Client immediately speaks **raw HTTP/2 (`h2c`-style over the already-established TLS socket)** starting with the HTTP/2 client connection preface (`PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n`) and `SETTINGS` frame.
   - **Important:** Standard Go `net/http` `http2.Transport` cannot hijack an HTTP/1.1 `101` response and turn it into an HTTP/2 client session; Go clients must either use `golang.org/x/net/http2.Transport.NewClientConn(hijackedConn)` or a custom `http2.Framer` + `hpack` loop (as `pbs-plus/pxar/backupproxy/h2client.go` does).
   - If the connection drops before `POST /finish`, the server automatically **deletes the unfinished snapshot**.

2. **HTTP/2 Backup Session Endpoints (`BACKUP_API_SUBDIRS`):**

   - `GET /previous_backup_time`: Returns Unix timestamp of the previous snapshot in the group (or null).
   - `GET /previous?archive-name=<name>`: Downloads the previous snapshot's archive/index (`.didx`, `.fidx`, or `.blob`). **Critical side-effect:** For `.didx`/`.fidx`, calling `GET /previous` also registers all of the previous snapshot's chunk digests in the server session's `known_chunks` table, allowing the client to skip uploading unchanged chunks and reference them directly in `PUT /dynamic_index` or `PUT /fixed_index`.
   - **Dynamic Index (`.didx` — file archives & catalogs):**
     1. `POST /dynamic_index?archive-name=<name.didx>` → returns integer writer ID `wid`.
     2. `POST /dynamic_chunk?wid=<wid>&digest=<64-hex>&size=<unencoded-bytes>&encoded-size=<blob-bytes>` with `Content-Type: application/octet-stream` and Data Blob body. (Pipelined concurrently over H2 streams; skipped if digest is already in `known_chunks`.)
     3. `PUT /dynamic_index` with JSON body `{ "wid": <wid>, "digest-list": ["<hex>", ...], "offset-list": [<start_offset>, ...] }` (batched, typically up to 1024 entries; **chunks must already exist on server** via prior upload or `known_chunks`).
     4. `POST /dynamic_close` with JSON body `{ "wid": <wid>, "chunk-count": <n>, "size": <total-unencoded-bytes>, "csum": "<sha256-hex>" }` where `csum = SHA256(LE64(offset1) || digest1 || LE64(offset2) || digest2 || ...)`.
   - **Fixed Index (`.fidx` — VM disk images / block devices):**
     1. `POST /fixed_index?archive-name=<name.fidx>&size=<bytes>[&reuse-csum=<prev-csum>]` → returns integer `wid` (chunk size fixed at `FIXED_CHUNK_SIZE` = 4 MiB = 4,194,304 bytes).
     2. `POST /fixed_chunk?wid=<wid>&digest=<64-hex>&size=<bytes>&encoded-size=<bytes>` with Data Blob body.
     3. `PUT /fixed_index` with JSON body `{ "wid": <wid>, "digest-list": [...], "offset-list": [...] }`.
     4. `POST /fixed_close` with JSON body `{ "wid": <wid>, "chunk-count": <n>, "size": <bytes>, "csum": "<sha256-hex>" }` where `csum = SHA256(digest1 || digest2 || ...)`.
   - **Blobs (`.blob` — configs, manifests, small binary files < 16 MiB):**
     - `POST /blob?file-name=<name.blob>&encoded-size=<blob-bytes>` with Data Blob body.
     - Note: Client logs (`client.log.blob`) are uploaded separately after finish via REST `POST /api2/json/admin/datastore/{store}/upload-backup-log` and are **not** listed in the manifest.
   - **Commit:**
     1. Upload `index.json.blob` via `POST /blob?file-name=index.json.blob&encoded-size=<len>`.
     2. Call `POST /finish` — server verifies all files listed in `index.json.blob`, persists the manifest, and closes the backup session.

3. **Rolling Buzhash Chunking Parameters (`pbs-datastore/src/chunker.rs`):**

   - Based on Lennart Poettering's `casync` (`cachunker.h`) cyclic polynomial rolling hash with a fixed 256-entry `BUZHASH_TABLE: [u32; 256]`.
   - Window size: **`CA_CHUNKER_WINDOW_SIZE = 64`** bytes.
   - Target average chunk size (`chunk_size_avg`): must be a power of 2; default **4 MiB (`4,194,304` bytes)**; CLI allows 64 KiB – 4096 KiB (`--chunk-size`).
   - Hard bounds: `chunk_size_min = chunk_size_avg >> 2` (**1 MiB** for 4 MiB avg), `chunk_size_max = chunk_size_avg << 2` (**16 MiB** for 4 MiB avg).
   - Boundary test (fast bitmask, explicitly avoiding hash `0` for all-zero runs):
     - `break_test_mask = (chunk_size_avg * 2 - 1) as u32`
     - `break_test_minimum = break_test_mask - 2`
     - Cut if `chunk_size >= chunk_size_max`, else do not cut if `chunk_size < chunk_size_min`, else cut iff `(h & break_test_mask) >= break_test_minimum`.
   - **PXAR v2 Payload Chunker (`PayloadChunker`):** Accepts suggested file boundaries from the encoder whenever `chunk_size` lies within `[chunk_size_min, chunk_size_max]`, improving chunk alignment and reuse in `metadata` change-detection mode.

4. **Data Blob Wire Format (Chunks & Blobs — `pbs-datastore/src/data_blob.rs`, `file-formats.html`):**

   - Max chunk/blob payload: documented as 16 MiB for standard blobs (`MAX_BLOB_SIZE` in `data_blob.rs` is `128 MiB` internal cap; chunks max out at `chunk_size_max` = 16 MiB).
   - Compression: **zstd** (level 1 in official client; falls back to uncompressed if compressed size ≥ raw size).
   - Magic bytes (`[u8; 8]`):
     - Unencrypted, uncompressed: `[66, 171, 56, 7, 190, 131, 112, 161]` (`0x42ab3807be8370a1`)
     - Unencrypted, compressed: `[49, 185, 88, 66, 111, 182, 163, 127]` (`0x31b958426fb6a37f`)
     - Encrypted, uncompressed: `[123, 103, 133, 190, 34, 45, 76, 240]` (`0x7b6785be222d4cf0`)
     - Encrypted, compressed: `[230, 89, 27, 191, 11, 191, 216, 11]` (`0xe6591bbf0bbfd80b`)
   - **Unencrypted layout:** `MAGIC[8] || CRC32_LE[4] || DATA` (CRC32 IEEE computed over everything after the 12-byte header — i.e., `DATA`).
   - **Encrypted layout:** `MAGIC[8] || CRC32_LE[4] || IV[16] || TAG[16] || CIPHERTEXT` (CRC32 IEEE computed over `IV || TAG || CIPHERTEXT`).
   - **Index binary formats** (4096-byte little-endian header):
     - `.fidx` magic: `[47, 127, 65, 237, 145, 253, 15, 205]`; header has `uuid[16]`, `ctime: i64`, `index_csum[32]`, `size: u64`, `chunk_size: u64`, `reserved[4016]`; followed by 32-byte digests.
     - `.didx` magic: `[28, 145, 78, 165, 25, 186, 179, 205]`; header has `uuid[16]`, `ctime: i64`, `index_csum[32]`, `reserved[4032]`; followed by `(offset: u64 LE, digest: [u8; 32])` pairs where `offset` is the **cumulative end offset** of each chunk.

5. **Manifest (`index.json.blob`) Structure (`pbs-datastore/src/manifest.rs`):**

   - Always uploaded as an **unencrypted** Data Blob (`index.json.blob`) so the PBS server can read and verify it.
   - JSON schema (`kebab-case`):

     ```json
     {
       "backup-type": "host",
       "backup-id": "unraid-appdata",
       "backup-time": 1735450000,
       "files": [
         {
           "filename": "appdata.pxar.didx",
           "crypt-mode": "encrypt",
           "size": 123456789,
           "csum": "<64-char-lowercase-hex-sha256>"
         },
         {
           "filename": "catalog.pcat1.didx",
           "crypt-mode": "encrypt",
           "size": 45678,
           "csum": "<64-char-lowercase-hex-sha256>"
         }
       ],
       "unprotected": {
         "chunk_upload_stats": { ... },
         "notes": "optional multiline string",
         "verify_state": { ... }
       },
       "signature": "<64-char-hex-hmac-sha256-if-signed-or-encrypted>"
     }
     ```

   - **Manifest Signature:** When `crypt-mode` is `encrypt` or `sign-only`, `signature` is `HMAC-SHA256(key=id_key, canonical_json(manifest_without_unprotected_and_signature))` (canonical JSON = sorted keys, compact). The `unprotected` object is excluded from signing so PBS can attach server-side `verify_state` and `notes` without invalidating the signature.

6. **Catalog (`catalog.pcat1.didx`) & PBS Web UI Browsability:**
   - Binary format (`file-formats.html`, `pbs-datastore/src/catalog.rs`): 8-byte magic `[145, 253, 96, 249, 196, 103, 88, 213]`, sequence of bottom-up directory tables (`TABLE_LENGTH: var-u64`, `ENTRY_COUNT: var-u64`, entries with `ENTRY_TYPE: u8` in `{d, f, l, h, b, c, p, s}`, `NAME_LENGTH: var-u64`, `NAME: [u8]`, plus payload: for `d` backward relative offset `var-u64`, for `f` `size: var-u64` + `mtime: var-i64`), ending with a trailing `ROOT_START_OFFSET: u64` (little-endian).
   - **What makes snapshots browsable in PBS Web UI (`src/api2/admin/datastore.rs::catalog`):**
     - For **PXAR v1** (`*.pxar.didx`), PBS Web UI calls `GET /api2/json/admin/datastore/{store}/catalog` without `archive-name`, which opens **`catalog.pcat1.didx`**. Without `catalog.pcat1.didx`, a PXAR v1 snapshot is **not** browsable in the PBS Web UI.
     - For **PXAR v2** (`*.mpxar.didx` + `*.ppxar.didx`, PBS 3.2.5+ / 4.x), PBS Web UI passes `archive-name=<name>.mpxar.didx` to `GET .../catalog`, and PBS reads the `.mpxar.didx` archive directly using `pxar::accessor::Accessor`. **No `catalog.pcat1.didx` is written or required** for PXAR v2.
     - In **both** formats, if `crypt-mode == "encrypt"`, `GET .../catalog` and `GET .../pxar-file-download` refuse with `cannot decode '{file_name}' - is encrypted`.

### A.4 Reader / Restore Protocol (`proxmox-backup-reader-protocol-v1`)

Sources: [Backup Protocol](https://pbs.proxmox.com/docs/backup-protocol.html), [`src/api2/reader/mod.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=src/api2/reader/mod.rs;hb=HEAD), [`pbs-client/src/backup_reader.rs`](https://raw.githubusercontent.com/proxmox/proxmox-backup/master/pbs-client/src/backup_reader.rs).

1. **Connection Upgrade:**

   ```http
   GET /api2/json/reader?store=<store>&backup-type=<type>&backup-id=<id>&backup-time=<unix-sec>[&ns=<ns>][&debug=false] HTTP/1.1
   Connection: upgrade
   Upgrade: proxmox-backup-reader-protocol-v1
   ```

   Requires `Datastore.Read` (any group) or `Datastore.Backup` (owned group). Responds `101 Switching Protocols` and upgrades to raw HTTP/2.

2. **Endpoints (`READER_API_SUBDIRS`):**
   - `GET /download?file-name=<filename>`: Downloads raw `.blob`, `.didx`, or `.fidx` file (e.g., `index.json.blob`, `catalog.pcat1.didx`, `appdata.pxar.didx`, `appdata.mpxar.didx`, `appdata.ppxar.didx`, `disk.img.fidx`). **Critical server-side authorization rule:** Downloading an index file registers its chunk digests in the session's `allowed_chunks` set!
   - `GET /chunk?digest=<64-hex>`: Downloads an encoded Data Blob chunk by SHA-256 digest. Only succeeds for digests previously registered via `GET /download` of an index in this session.
   - `GET /speedtest`: 1 MiB download benchmark.
3. **Whole-Archive vs Single-File Restore:**
   - **Whole archive:** Download `index.json.blob` (verify signature if key configured), download `.didx` (or `.mpxar.didx` + `.ppxar.didx`) / `.fidx`, fetch chunks sequentially or concurrently via `GET /chunk`, decode/decrypt Data Blobs, and stream through PXAR decoder (or write `.fidx` offsets directly).
   - **Single-file restore (without downloading whole archive):** Because PXAR embeds **BST goodbye tables** (SipHash-2-4 keyed directory entry indexes at the end of every directory), a client can use random-access `ReadAt` backed by the `.didx` offset table + LRU chunk cache to jump directly to a target path's metadata and download **only the chunks spanning that file's bytes** (even on encrypted backups!). For unencrypted backups, `GET /api2/json/admin/datastore/{store}/pxar-file-download` also supports server-side single-file or directory (`.zip` / `.tar.zst`) streaming over plain HTTPS.

### A.5 PXAR v1 vs PXAR v2 (`.pxar` vs `.mpxar` + `.ppxar`)

Sources: [Technical Overview](https://pbs.proxmox.com/docs/technical-overview.html), [File Formats](https://pbs.proxmox.com/docs/file-formats.html).

| Aspect                        | PXAR v1 (`<name>.pxar.didx` — `legacy` mode)                                                                                                               | PXAR v2 (`<name>.mpxar.didx` + `<name>.ppxar.didx` — `data` / `metadata` modes)                                                                                                                                     |
| ----------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **PBS Compatibility**         | All PBS versions (1.x – 4.x)                                                                                                                               | Backup/restore works on all PBS (client-side format); **PBS Web UI browsing requires PBS ≥ 3.2.5 / 4.x**                                                                                                            |
| **Catalog Requirement**       | Requires `catalog.pcat1.didx` for Web UI browsing and fast search                                                                                          | No `catalog.pcat1.didx` needed; `.mpxar.didx` serves as metadata catalog                                                                                                                                            |
| **Incremental Re-read**       | Must re-read and re-chunk all files on every backup (though unchanged chunks aren't uploaded)                                                              | `metadata` mode compares `mtime`, `size`, mode, uid/gid, ACLs, xattrs against previous `.mpxar.didx` and reuses unchanged `.ppxar` chunks without reading file bytes (look-ahead cache with ≤10% padding threshold) |
| **Cross-Mode Dedup**          | **Does not deduplicate** well against PXAR v2 archives (different byte layout)                                                                             | **Does not deduplicate** well against PXAR v1 archives                                                                                                                                                              |
| **Metadata Supported**        | Full POSIX: mode, uid/gid, mtime, symlinks, hardlinks (relative path), block/char devices, FIFOs, sockets, xattrs, POSIX ACLs, file capabilities, FS flags | Identical metadata in `.mpxar`; regular file payloads stored separately in `.ppxar` with `PAYLOAD_START_MARKER`, 16-byte `PAYLOAD` headers, optional padding, and `PAYLOAD_TAIL_MARKER`                             |
| **Implementation Complexity** | Moderate (single stream + goodbye table BST + `catalog.pcat1` writer)                                                                                      | Higher (dual synchronized streams, payload offset pointers, `PayloadChunker` boundary hints, look-ahead reuse/padding calculation)                                                                                  |

> **Note:** In PBS 4.2, `legacy` (PXAR v1) is still the default `--change-detection-mode` in `proxmox-backup-client`, while `data` and `metadata` select PXAR v2.

### A.6 Snapshot Identity & Naming Rules

Sources: [Terminology](https://pbs.proxmox.com/docs/terminology.html), [Backup Storage](https://pbs.proxmox.com/docs/storage.html), [`pbs-api-types/src/lib.rs`](https://raw.githubusercontent.com/proxmox/proxmox-backup/master/pbs-api-types/src/lib.rs), [`pbs-api-types/src/datastore.rs`](https://raw.githubusercontent.com/proxmox/proxmox-backup/master/pbs-api-types/src/datastore.rs).

- **Namespace (`ns`):**
  - Hierarchical `/`-delimited path of `PROXMOX_SAFE_ID` segments (e.g., `unraid`, `unraid/docker`).
  - Maximum nesting depth: **`MAX_NAMESPACE_DEPTH = 7`** sub-levels below root (8 total levels including the root namespace `""`).
  - Regex (`BACKUP_NS_RE`): `^(?:<SAFE_ID>/){0,7}<SAFE_ID>$` (empty string = root namespace). On disk stored under `ns/<seg1>/ns/<seg2>/...`.
  - **All namespaces inside a datastore share the single `.chunks/` deduplication pool** while isolating naming and ACLs.
- **Backup Type (`backup-type`):** Strictly one of **`host`**, **`vm`**, or **`ct`** (`BACKUP_TYPE_RE = (?:host|vm|ct)`). For Vault's Unraid backups: `host` is the natural type for appdata/folders/flash/containers (or `vm` if mapping Unraid VMs to `.img.fidx` + `.conf.blob`).
- **Backup ID (`backup-id`):**
  - Validation regex (`BACKUP_ID_RE`): **`^[A-Za-z0-9_][A-Za-z0-9._\-]*$`** (must start with alphanumeric or underscore; may contain alphanumerics, `.`, `_`, `-`; cannot contain `/` or spaces).
  - Note: For `vm` and `ct` types, PBS conventions typically expect numeric VMIDs in PVE, though PBS's `BACKUP_ID_REGEX` allows general IDs for `host` (e.g., `unraid-plex` or `<hostname>`).
- **Backup Time (`backup-time`):** Unix epoch seconds (`i64`) in API parameters; rendered as RFC 3339 UTC `YYYY-MM-DDTHH:MM:SSZ` in snapshot paths (`<type>/<id>/<time>`). Must be strictly greater than the previous snapshot's timestamp in the same group.
- **Archive Naming Conventions (`BACKUP_ARCHIVE_NAME_SCHEMA`):**
  - Must match `PROXMOX_SAFE_ID` and end with `.didx`, `.fidx`, or `.blob`:
    - File archives: `<name>.pxar.didx` (v1) or `<name>.mpxar.didx` + `<name>.ppxar.didx` (v2)
    - Catalog: `catalog.pcat1.didx`
    - Disk/block images: `<name>.img.fidx`
    - Metadata/configs/manifest: `<name>.conf.blob`, `index.json.blob`, `rsa-encrypted.key` (uploaded as `.blob`? Actually `rsa-encrypted.key` is handled specially — see `MANIFEST_BLOB_NAME` / `ENCRYPTED_KEY_BLOB_NAME`), `client.log.blob`.

### A.7 Client-Side Encryption, Keyfiles & Cross-Client Dedup

Sources: [`pbs-tools/src/crypt_config.rs`](https://raw.githubusercontent.com/proxmox/proxmox-backup/master/pbs-tools/src/crypt_config.rs), [`pbs-key-config/src/lib.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=pbs-key-config/src/lib.rs;hb=HEAD), [`pbs-datastore/src/data_blob.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=pbs-datastore/src/data_blob.rs;hb=HEAD), [Backup Client Usage](https://pbs.proxmox.com/docs/backup-client.html).

1. **Key Derivation & Chunk Addressing (`CryptConfig`):**

   - Master symmetric encryption key `enc_key`: 32 random bytes (256-bit).
   - Derived chunk-namespace / signing key `id_key` (32 bytes):

     ```text
     id_key = PBKDF2-HMAC-SHA256(password = enc_key, salt = b"_id_key", iterations = 10, dkLen = 32)
     ```

   - **Encrypted chunk digest** (NOT HMAC-SHA256 — keyed SHA-256 with `id_key` appended to defeat length-extension attacks):

     ```text
     digest = SHA256(plaintext_chunk || id_key)
     ```

     (Unencrypted chunks use `SHA256(plaintext_chunk)`.)

   - **Manifest signature** (`compute_auth_tag`):

     ```text
     signature = HMAC-SHA256(key = id_key, data = canonical_manifest_json)
     ```

   - **Key fingerprint:** `compute_digest(SHA256(b"Proxmox Backup Encryption Key Fingerprint"))` — 32 bytes formatted as colon-separated lowercase hex (`aa:bb:...`).
   - **Cipher:** **`AES-256-GCM`** with a **16-byte random IV/nonce**, 16-byte auth tag, and empty AAD (`b""`).
     - **Critical Go Implementation Gotcha:** Go's `cipher.NewGCM(block)` defaults to a **12-byte** nonce! Pure-Go PBS implementations **must** use **`cipher.NewGCMWithNonceSize(block, 16)`** to match OpenSSL/PBS's 16-byte GCM IV.
   - **`crypt-mode` values:**
     - `none`: Plaintext chunks (`SHA256(plaintext)`), unsigned manifest.
     - `sign-only`: Plaintext chunks, manifest signed with `HMAC-SHA256(id_key, ...)`.
     - `encrypt`: AES-256-GCM chunks (`SHA256(plaintext || id_key)`), signed manifest.

2. **PBS Keyfile JSON Schema (`pbs-key-config/src/lib.rs`):**

   - **Unencrypted (`kdf: null`):**

     ```json
     {
       "kdf": null,
       "created": "2026-12-29T05:00:00Z",
       "modified": "2026-12-29T05:00:00Z",
       "data": "<base64 of 32-byte raw enc_key>",
       "fingerprint": "aa:bb:cc:..."
     }
     ```

   - **Password-protected (`kdf` = `Scrypt` or `PBKDF2`, passphrase min length 5 bytes):**

     ```json
     {
       "kdf": {
         "Scrypt": {
           "n": 65536,
           "r": 8,
           "p": 1,
           "salt": "<base64 of 32-byte salt>"
         }
       },
       "created": "2026-12-29T05:00:00Z",
       "modified": "2026-12-29T05:00:00Z",
       "data": "<base64 of 64 bytes: IV[16] || TAG[16] || AES256GCM(derived_key, IV, raw_enc_key[32])>",
       "fingerprint": "aa:bb:cc:...",
       "hint": "optional password hint"
     }
     ```

     (For `PBKDF2`, `kdf` is `{"PBKDF2": {"iter": 65535, "salt": "<base64 of 32-byte salt>"}}` using HMAC-SHA256.)

   - **RSA Master Key Escrow:** Optional RSA public key (`master-public.pem`, PKCS#1 v1.5 padding) encrypts the serialized `KeyConfig` JSON and uploads it alongside each backup as `rsa-encrypted.key` so an operator with `master-private.pem` can recover the symmetric key from the server.

3. **Impact on Cross-Client Deduplication:**
   - Because encrypted chunk digests are `SHA256(plaintext || id_key)`, **clients sharing the same 32-byte encryption key deduplicate seamlessly** against each other (and across namespaces in the same datastore).
   - **Clients using different encryption keys produce completely disjoint digests** and **do not deduplicate** against each other (preventing confirmation-of-a-file oracle attacks across tenants).
   - Server-side `verify` on encrypted chunks can only verify the **CRC-32** checksum (not the plaintext SHA-256).

### A.8 Retention, Prune, Forget, Status & TLS Verification APIs

Sources: [`src/api2/admin/datastore.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=src/api2/admin/datastore.rs;hb=HEAD), [`pbs-client/src/http_client.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=pbs-client/src/http_client.rs;hb=HEAD).

- **Datastore Status & Capacity:**
  - `GET /api2/json/admin/datastore/{store}/status[?verbose=true]`
  - Returns `{ total, used, avail, backend-type, gc-status?, counts? }`. (Remember: returns `0/0/0` if the caller only has sub-namespace ACLs and lacks `Datastore.Audit`/`Datastore.Backup` on `/datastore/{store}`.)
- **Forget Single Snapshot:**
  - `DELETE /api2/json/admin/datastore/{store}/snapshots?backup-type=<t>&backup-id=<id>&backup-time=<unix>[&ns=<ns>]`
- **Prune Single Backup Group:**
  - `POST /api2/json/admin/datastore/{store}/prune`
  - Params: `backup-type`, `backup-id`, optional `ns`, `dry-run` (bool), `use-task` (bool), and any of `keep-last`, `keep-hourly`, `keep-daily`, `keep-weekly`, `keep-monthly`, `keep-yearly`.
  - Returns an array of `{ backup-type, backup-id, backup-time, keep, protected, ns? }` (or UPID if `use-task=true`).
  - Note: There is **no** `/prune-group` endpoint in PBS; single-group prune is `POST /prune`, and datastore/namespace-wide prune is `POST /prune-datastore`.
- **TLS Certificate Fingerprint (`PBS_FINGERPRINT`) & Custom CA:**
  - PBS generates a self-signed X.509 certificate on installation.
  - Fingerprint format: SHA-256 of the leaf DER certificate, colon-separated hex (32 bytes = 95 chars, e.g., `ab:cd:ef:...`, case-insensitive — `http_client.rs` lowercases both expected and computed fingerprints).
  - Official client behavior: validates against the system CA trust store first; if CA validation fails (e.g., self-signed cert) and `PBS_FINGERPRINT` is provided, verifies the leaf certificate's SHA-256 fingerprint against `PBS_FINGERPRINT`. For Vault, supporting system CA, custom PEM CA bundle, and explicit SHA-256 fingerprint pinning covers all PBS deployments cleanly.

---

## Section B: Pure-Go PBS Implementations Audit

Every candidate below was inspected directly from its primary GitHub repository (`go.mod`, `LICENSE`, directory tree, and source code).

### B.1 Candidate Matrix

| Project / Repo                                                                                                                        | License (Vault AGPL-3.0 Compat?)                            | Last Push / Stars                                                                 | Pure Go (`CGO_ENABLED=0`)?                                                                                              | What It Actually Implements                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     | Verdict for Vault                                                                                                                                                                                                                                            |
| ------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------- | --------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| **[`github.com/pbs-plus/pxar`](https://github.com/pbs-plus/pxar)**                                                                    | **MIT** (Yes)                                               | 2026-09-03 / 0 stars _(extracted from `pbs-plus/pbs-plus`, 106 stars, `v0.45.0`)_ | **Yes** (`klauspost/compress`, `x/net`, `x/sys`, `x/crypto` only)                                                       | PXAR v1 & v2 encoder/decoder/accessor (SipHash24, BST goodbye tables, xattrs, ACLs, fcaps); exact casync Buzhash + `PayloadChunker`; `datastore` blobs/zstd/DIDX/`catalog.pcat1`; `CryptConfig` (AES-256-GCM 16-byte IV, PBKDF2 `_id_key`, HMAC-SHA256, Scrypt/PBKDF2 keyfiles); raw H2 backup writer (`pbs_store.go`, pipelined chunks, `downloadPrevious`, metadata reuse) & H2 reader (`pbs_reader.go`). **Missing:** `.fidx` (fixed index) upload/read, REST management APIs (`status`, `snapshots`, `prune`, `namespace`). | **Strongest library candidate** (or selective package import/vendor) — MIT, zero CGO, Go 1.26+, faithful to PBS 4.x. Caution: young standalone repo with single primary maintainer (`sonroyaalmerol`), so review/pin carefully.                              |
| **[`github.com/Salvanza/salvanza_client`](https://github.com/Salvanza/salvanza_client)** _(formerly `tizbac/proxmoxbackupclient_go`)_ | **GPL-3.0** (Yes, via GPLv3/AGPLv3 §13 into AGPL-3.0 Vault) | 2026-12-05 / 512 stars                                                            | **Yes** (`pbscommon/go.mod` is pure Go: `klauspost/compress`, `x/crypto`, `x/net`, `x/sys`, `dchest/siphash`, `haxmap`) | Full cross-platform PBS client: H2 backup & restore, PXAR, `.fidx` disk images, `catalog.pcat1`, Buzhash, encryption, namespaces, snapshots/prune, Linux + Windows.                                                                                                                                                                                                                                                                                                                                                             | **Not cleanly importable as a Go module** — multi-module app monorepo using local `replace => ../pbscommon` directives (no public library versioning). Great reference implementation; importing would require forking/vendoring + GPL-3.0 license tracking. |
| **[`github.com/elbandi/go-proxmox-backup-client`](https://github.com/elbandi/go-proxmox-backup-client)**                              | **MIT** (Yes)                                               | 2024-09-01 / 2 stars                                                              | **NO — CGO + Rust FFI** (`#cgo LDFLAGS: -lproxmox_backup_qemu`)                                                         | Thin CGo binding to `libproxmox_backup_qemu` (`proxmox-backup-qemu.h`). VM `.fidx` images + config blobs only; no PXAR, no `host` backups, no management APIs.                                                                                                                                                                                                                                                                                                                                                                  | **Disqualified** — violates ADR 0001 (`CGO_ENABLED=0`) and lacks file/PXAR support.                                                                                                                                                                          |
| **[`github.com/tizbac/pmoxs3backuproxy`](https://github.com/tizbac/pmoxs3backuproxy)**                                                | **GPL-3.0**                                                 | 2025-06-12 / 204 stars                                                            | Mixed (pulls `elbandi/go-proxmox-backup-client` indirectly in `go.mod`)                                                 | **Server-side** PBS protocol emulator backed by S3 buckets (not a PBS client).                                                                                                                                                                                                                                                                                                                                                                                                                                                  | **Not applicable** (server emulator, not a client).                                                                                                                                                                                                          |
| **[`github.com/jochumdev/pback`](https://pkg.go.dev/github.com/jochumdev/pback)**                                                     | N/A                                                         | Stale/superseded                                                                  | Pure Go fork of `tizbac/proxmoxbackupclient_go`                                                                         | README explicitly states: _"The Author wishes to migrate this project back into tizbac/proxmoxbackupclient_go."_                                                                                                                                                                                                                                                                                                                                                                                                                | **Disqualified** — superseded by `Salvanza/salvanza_client`.                                                                                                                                                                                                 |
| **[`github.com/rdemsystems/NimbusBackupClient`](https://github.com/rdemsystems/NimbusBackupClient)**                                  | **GPL-3.0**                                                 | 2026-12-28 / 55 stars                                                             | Wails GUI wrapper over `Salvanza/salvanza_client`                                                                       | Windows GUI/service edition of `tizbac/proxmoxbackupclient_go`, now merged upstream into Salvanza.                                                                                                                                                                                                                                                                                                                                                                                                                              | **Not a library** (Windows GUI app).                                                                                                                                                                                                                         |
| **[`github.com/abbbi/pbsnbd`](https://github.com/abbbi/pbsnbd)**                                                                      | **AGPL-3.0**                                                | 2025-03-03 / 4 stars (**Archived**)                                               | CGo nbdkit plugin                                                                                                       | Archived; author rewrote it in C because Go shared libs deadlock on `fork()`.                                                                                                                                                                                                                                                                                                                                                                                                                                                   | **Disqualified** (archived).                                                                                                                                                                                                                                 |
| **[`github.com/pbs-plus/pbs-plus`](https://github.com/pbs-plus/pbs-plus)**                                                            | **MIT**                                                     | 2026-12-09 / 106 stars                                                            | Go server application                                                                                                   | Full PBS extension server; extracts its reusable PBS/PXAR engine into `github.com/pbs-plus/pxar`.                                                                                                                                                                                                                                                                                                                                                                                                                               | Use `pbs-plus/pxar` instead of this app repo.                                                                                                                                                                                                                |

### B.2 Scope & Complexity Estimate: In-House Pure-Go vs Library Adoption

If Vault builds a **pure-Go PBS integration** (preserving [ADR 0001](../adr/0001-pure-go-daemon-and-embedded-ui.md)):

| Component                                                                                                                                   | Pure In-House Estimate (LOC & Risk)                                                                                         | Using `github.com/pbs-plus/pxar` (MIT) + Vault Glue                                                                                |
| ------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------- |
| **REST Management Client** (`status`, `snapshots`, `groups`, `files`, `prune`, `forget`, `namespace`, `ticket`/token auth, TLS fingerprint) | ~400–600 LOC, **Low risk** (standard `net/http` + JSON)                                                                     | ~400–600 LOC (Vault builds directly; clean fit for Vault's `storage.Adapter` / destination contract)                               |
| **HTTP/1.1 → Raw HTTP/2 Upgrade Client** (backup + reader protocols, flow control, pipelining)                                              | ~600–900 LOC, **Medium risk** (subtle H2 flow-control/window-update & reverse-proxy quirks)                                 | Included in `pbs-plus/pxar/backupproxy` (or ~500 LOC using `x/net/http2.Transport.NewClientConn`)                                  |
| **Buzhash Chunker + DataBlob (zstd + AES-256-GCM 16-byte IV) + KeyConfig (Scrypt/PBKDF2) + `.didx`/`.fidx`**                                | ~800–1,200 LOC, **Medium risk** (must be byte-identical to PBS Rust for interop & dedup)                                    | Included in `pbs-plus/pxar/buzhash` + `datastore` (except `.fidx`, which is ~150 LOC)                                              |
| **PXAR v1 Encoder/Decoder/Accessor + `catalog.pcat1`**                                                                                      | ~1,800–2,500 LOC, **High risk** (SipHash24, BST goodbye table permutation, POSIX xattrs/ACLs/hardlinks/symlinks edge cases) | Included in `pbs-plus/pxar` (`pxar`, `format`, `encoder`, `decoder`, `accessor`, `binarytree`, `datastore`) with Rust parity tests |
| **PXAR v2 Split (`.mpxar` + `.ppxar`) + Metadata Change-Detection Reuse**                                                                   | +1,000–1,500 LOC, **High risk** (look-ahead cache, padding threshold, interleaved chunk injection)                          | Included in `pbs-plus/pxar` (`encoder`, `backupproxy/payload_interleave.go`)                                                       |
| **Total New Vault Code**                                                                                                                    | **~3,600–5,200 LOC (v1)** / **~4,600–6,700 LOC (v1+v2)**                                                                    | **~800–1,200 LOC** of Vault-owned REST/adapter/fixed-index glue (plus auditing/pinning `pbs-plus/pxar`)                            |

**Key Architectural Observation for Vault:**

- Vault already has `github.com/klauspost/compress`, `golang.org/x/crypto`, `golang.org/x/net`, `golang.org/x/sys`, and `github.com/hanwen/go-fuse/v2` in `go.mod` on **Go 1.27.5** — `github.com/pbs-plus/pxar` adds **zero** new heavy or CGO dependencies (`go.mod` only requires `klauspost/compress`, `x/net`, `x/sys`, `x/crypto`).
- **Two viable integration paths exist for a pure-Go adapter:**
  1. **Native PBS Snapshots (PXAR + `.fidx`):** Back up Unraid appdata/folders/flash directly as native PBS `.pxar.didx` (or `.mpxar`+`.ppxar`) + `catalog.pcat1.didx` and VMs as `.img.fidx` — fully native, deduplicated in PBS `.chunks/`, verifiable by PBS, and browsable in PBS Web UI (when unencrypted).
  2. **Vault Blob/Archive-over-PBS (NOT recommended as primary):** Uploading Vault's own `.tar.zst` inside a `.blob` hits PBS's 16 MiB blob recommendation (`Terminology`: _"Please do not store all files as BLOBs"_), and stuffing tarballs inside `.img.fidx` breaks PBS file-level browsing and gives poor deduplication compared to PXAR.

---

## Section C: `proxmox-backup-client` Binary Option Audit

### C.1 Official Static Binary Availability & Unraid Compatibility

Sources: [Installation](https://pbs.proxmox.com/docs/installation.html), [Backup Client Usage](https://pbs.proxmox.com/docs/backup-client.html), [`debian/control`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=debian/control;hb=HEAD), [`debian/rules`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=debian/rules;hb=HEAD), [`Makefile`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=Makefile;hb=HEAD), [Trixie `Packages` index](https://download.proxmox.com/debian/pbs-client/dists/trixie/main/binary-amd64/Packages), [Bookworm `Packages` index](http://download.proxmox.com/debian/pbs-client/dists/bookworm/main/binary-amd64/Packages).

1. **Official Distribution:**
   - Proxmox publishes **`proxmox-backup-client-static`** (x86_64 / `amd64` only) inside the official APT repository:
     - PBS 4.x (Debian 13 Trixie): `https://download.proxmox.com/debian/pbs-client/dists/trixie/main/binary-amd64/proxmox-backup-client-static_<ver>_amd64.deb` (~9.3 MiB `.deb`, ~33 MiB installed; contains `/usr/bin/proxmox-backup-client` and `/usr/bin/pxar`).
     - PBS 3.4.x (Debian 12 Bookworm): `https://download.proxmox.com/debian/pbs-client/dists/bookworm/main/binary-amd64/proxmox-backup-client-static_<ver>_amd64.deb` (~8.4 MiB `.deb`, ~28.7 MiB installed).
   - **No standalone tarball or GitHub Release is published** — Proxmox distributes it exclusively as a `.deb` archive (standard `ar` + `data.tar.*`), though official docs explicitly state: _"You can copy this executable to other, e.g. non-Debian based Linux systems."_
2. **How It Is Compiled & Unraid (Slackware) Dependencies:**
   - Compiled in `Makefile` / `debian/rules` with `OPENSSL_STATIC=1` and `RUSTFLAGS="-C target-feature=+crt-static -L .../deps-stubs/"` (with a dummy `libsystemd.a` stub) on `x86_64-unknown-linux-gnu`.
   - `debian/control` declares **no `${shlibs:Depends}`** (only `Depends: qrencode`, which is only invoked by the optional `key paperkey` QR-code helper).
   - **No glibc/OpenSSL/zstd/libacl/libfuse3 shared-library version coupling on Unraid** — the binary runs standalone on Slackware-based Unraid x86_64.
   - **Important Runtime Caveats Documented by Proxmox:**
     - **Pure-Rust DNS resolver:** Because libc NSS (`dlopen`) cannot be used in a statically linked glibc binary, `proxmox-backup-client-static` bypasses NSS (`/etc/nsswitch.conf`). Standard DNS (`/etc/resolv.conf`) and `/etc/hosts` work, but **mDNS (`.local` hostnames via `nss-mdns`) and LDAP/SSSD host lookups do not work**.
     - **FUSE (`mount` subcommand):** `mount` requires kernel `/dev/fuse` and `fusermount3` on the host, **but Vault does NOT need FUSE** for browsing or single-file restore (see C.3).

### C.2 Licensing Implications (AGPL-3.0)

- `proxmox-backup-client` is licensed under **AGPL-3.0-or-later** ([`man1.html`](https://pbs.proxmox.com/docs/proxmox-backup-client/man1.html)).
- **Vault itself is also licensed under AGPL-3.0** ([`LICENSE`](../../LICENSE)).
- Invoking a user-installed or separately downloaded `proxmox-backup-client` binary via Go `exec.Command` (separate OS process, no static/dynamic linking) does not even trigger derivative-work linking concerns under GPL/AGPL — and even if bundled, AGPL-3.0 + AGPL-3.0 is license-compatible (with source offer/attribution obligations if Vault itself redistributed the binary).
- However, bundling a ~33 MiB third-party Rust binary would violate the spirit of [ADR 0001](../adr/0001-pure-go-daemon-and-embedded-ui.md) (single statically built pure-Go daemon), whereas requiring users to manually install a `.deb`-extracted binary on Unraid creates significant UX friction and version-drift support burden.

### C.3 CLI Interface for Non-Interactive Automation

Sources: [Backup Client Usage](https://pbs.proxmox.com/docs/backup-client.html), [`proxmox-backup-client` manpage](https://pbs.proxmox.com/docs/proxmox-backup-client/man1.html).

1. **Environment Variables (and Secret Passing):**

   - `PBS_REPOSITORY`: `[[auth-id@]server[:port]:]datastore` (e.g., `vault@pbs!unraid@pbs.lan:8007:backups`). Or split component vars: `PBS_SERVER`, `PBS_PORT` (default `8007`), `PBS_DATASTORE`, `PBS_AUTH_ID`.
   - `PBS_NAMESPACE`: Default namespace (fallback when `--ns` is omitted).
   - `PBS_PASSWORD` / `PBS_PASSWORD_FD` / `PBS_PASSWORD_FILE` / `PBS_PASSWORD_CMD`: Password or API token secret. (**Prefer `PBS_PASSWORD_FD` or `PBS_PASSWORD_FILE`** over `PBS_PASSWORD` env var when spawning from Go to avoid `/proc/<pid>/environ` exposure; note PBS reads only the first line.)
   - `PBS_ENCRYPTION_PASSWORD` / `PBS_ENCRYPTION_PASSWORD_FD` / `PBS_ENCRYPTION_PASSWORD_FILE` / `PBS_ENCRYPTION_PASSWORD_CMD`: Passphrase for password-protected `--keyfile`.
   - `PBS_FINGERPRINT`: Expected SHA-256 leaf cert fingerprint (used only if system CA verification fails).
   - `PROXMOX_OUTPUT_FORMAT`: `text` | `json` | `json-pretty` (equivalent to `--output-format json`).
   - `ALL_PROXY`: Optional HTTP proxy (`http://[user:pass@]host:port`).
   - **Critical Isolation Gotcha:** `proxmox-backup-client` automatically searches `$XDG_CONFIG_HOME/proxmox-backup/encryption-key.json` (default `~/.config/proxmox-backup/encryption-key.json`) and caches tickets in `$XDG_CACHE_HOME/proxmox-backup/`. A daemon invoking the CLI **must** set an isolated `XDG_CONFIG_HOME` / `XDG_CACHE_HOME` per invocation (or pass `--crypt-mode none` explicitly when unencrypted) so a pre-existing root keyfile on the host doesn't silently encrypt backups or break restores with signature errors! (In PBS 4.2+, when any encryption key is configured, reading unsigned backups fails unless `--ignore-missing-signature` is explicitly passed.)

2. **Core Subcommands & Machine-Readable Output:**

   - **Backup:**

     ```sh
     proxmox-backup-client backup <archive>.pxar:<dir> [<disk>.img:<file-or-blkdev>] \
       --backup-type host --backup-id <id> [--ns <ns>] \
       [--change-detection-mode legacy|data|metadata] \
       [--chunk-size 4096] [--crypt-mode none|encrypt|sign-only] [--keyfile <path> | --keyfd <fd>] \
       [--exclude <pattern>] [--all-file-systems] [--rate <bytes/s>] [--burst <bytes>]
     ```

     - **Input Limitation:** `.pxar` sources **must be a directory on the local filesystem** (cannot stream a tar archive from stdin). `.img` sources must be a seekable regular file or block device. `.conf`/`.log` blobs read small files. (Fits Vault's Unraid paths directly when backing up mounted directories/snapshots/VM disk files, but cannot consume an in-memory Go tar pipe without staging.)

   - **Status / Capacity:** `proxmox-backup-client status --output-format json`
   - **List Snapshots:** `proxmox-backup-client snapshot list [<group>] [--ns <ns>] --output-format json`
   - **List Snapshot Files:** `proxmox-backup-client snapshot files <snapshot> [--ns <ns>] --output-format json`
   - **Browse Catalog (No FUSE Required):**
     - `proxmox-backup-client catalog dump <snapshot> [--ns <ns>] [--keyfile <path>]` (outputs line-oriented entries `d|f|l|h|... "<path>" [size mtime]`; works on both encrypted and unencrypted snapshots if keyfile is supplied).
   - **Whole-Archive or Single-File Restore (No FUSE Required):**

     ```sh
     proxmox-backup-client restore <snapshot> <archive.pxar> <target-dir> \
       [--ns <ns>] [--keyfile <path>] \
       [--pattern <path-or-glob>]... \
       [--allow-existing-dirs] [--overwrite] [--ignore-acls] [--ignore-xattrs] [--ignore-ownership]
     ```

     - Passing `-` as target writes raw non-`.pxar` files (e.g., `index.json`, `*.conf.blob`, `*.img`) to stdout; `.pxar` archives are **not** extracted when target is `-`.
     - `--pattern` (repeatable) restores specific files or subtrees directly to `<target-dir>` **without FUSE and without the interactive `catalog shell`**.

   - **Forget Snapshot:** `proxmox-backup-client snapshot forget <snapshot> [--ns <ns>]`
   - **Prune Group:**

     ```sh
     proxmox-backup-client prune <type>/<id> [--ns <ns>] \
       [--keep-last N] [--keep-hourly N] [--keep-daily N] [--keep-weekly N] [--keep-monthly N] [--keep-yearly N] \
       [--dry-run] --output-format json
     ```

   - **Exit Codes:** Standard Unix convention — `0` on success, non-zero (`1` / error exit from Rust `main()`) on error with human-readable error message on stderr (no fine-grained structured exit code table in `proxmox-backup-client` itself).

---

## Synthesis: Pure-Go vs External `proxmox-backup-client` for Vault

| Criterion                                                                        | Pure-Go Client (Native + `pbs-plus/pxar` MIT or In-House)                                                                                                                                 | Subprocess `proxmox-backup-client-static`                                                                                |
| -------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------ |
| **ADR 0001 Alignment (Single Pure-Go Binary)**                                   | **Full** (`CGO_ENABLED=0`, zero external runtime binaries)                                                                                                                                | **Tension** (requires user install or bundling a ~33 MiB `.deb`-extracted Rust binary)                                   |
| **UX on Unraid**                                                                 | **Zero-config** — works out of the box immediately on install                                                                                                                             | User must install/update static binary (or Vault must download/verify Proxmox `.deb` at runtime)                         |
| **Streaming / Progress / Cancellation**                                          | Native `context.Context`, byte-accurate progress events, in-process streaming from Vault's engines (including tar/virtual files/metadata without disk staging)                            | Must parse unstructured stderr/stdout text for backup progress; cannot stream `.pxar` from stdin                         |
| **DNS / Networking on Unraid**                                                   | Uses Go's resolver (works cleanly with Unraid networking, custom CAs, proxies)                                                                                                            | Static binary uses Rust-only DNS resolver (no NSS/mDNS `.local` resolution)                                              |
| **Protocol Correctness & Maintenance Burden**                                    | Vault owns/tracks PBS protocol compatibility (`pbs-plus/pxar` reduces LOC drastically, ~800–1,200 LOC of Vault glue, but must be audited & integration-tested against real PBS 3.4 & 4.2) | Always 100% protocol-faithful to upstream Proxmox (PXAR v2 metadata mode, RSA master key, all edge cases out of the box) |
| **Metadata & Restore Fidelity**                                                  | High with `pbs-plus/pxar` (supports POSIX perms, uid/gid, xattrs, ACLs, fcaps, symlinks, hardlinks, v1 & v2, random-access single-file restore)                                           | Reference implementation                                                                                                 |
| **REST Management APIs** (`status`, `snapshots`, `prune`, `forget`, `namespace`) | Always better done directly via Go `net/http` (~400 LOC) even if backup/restore used CLI                                                                                                  | CLI spawns a fresh process + TLS handshake per query                                                                     |

**Bottom-Line Technical Takeaway for Design Review:**

- Management/control-plane operations (`Test Connection`, `Status/Capacity`, `List Snapshots`, `Forget`, `Prune`, `Namespaces`) are tiny, clean HTTPS JSON endpoints (~400 LOC in pure Go) and should **unquestionably** be implemented in pure Go regardless of the data-plane choice.
- For the data plane (PXAR + Buzhash + HTTP/2 backup/reader + AES-256-GCM encryption):
  - **Pure-Go via `github.com/pbs-plus/pxar` (MIT) + thin Vault `.fidx`/REST adapter** is now genuinely viable with zero CGO and zero external binary friction on Unraid, provided Vault validates it against a containerized PBS 4.x test harness (and mitigates single-maintainer risk via clean internal adapter interfaces or selective vendoring).
  - **`proxmox-backup-client-static` via `exec.Command`** is technically workable on Unraid (official Proxmox static amd64 build exists since June 2025, supports non-FUSE single-file restore via `--pattern` and JSON output), but trades away ADR 0001's zero-dependency single-binary model, stdin streaming, structured progress, and `.local` mDNS resolution.

---

## Primary Source Index

- Official PBS 4.2 Documentation:
  - [Technical Overview](https://pbs.proxmox.com/docs/technical-overview.html)
  - [Backup Protocol](https://pbs.proxmox.com/docs/backup-protocol.html)
  - [File Formats](https://pbs.proxmox.com/docs/file-formats.html)
  - [Terminology](https://pbs.proxmox.com/docs/terminology.html)
  - [User Management & Privileges](https://pbs.proxmox.com/docs/user-management.html)
  - [Backup Storage & Namespaces](https://pbs.proxmox.com/docs/storage.html)
  - [Backup Client Usage](https://pbs.proxmox.com/docs/backup-client.html)
  - [`proxmox-backup-client` Manual Page](https://pbs.proxmox.com/docs/proxmox-backup-client/man1.html)
  - [Client Installation & Static Build](https://pbs.proxmox.com/docs/installation.html)
- Official PBS Upstream Rust Source (`git.proxmox.com`, PBS 4.x `HEAD`):
  - [`src/api2/backup/mod.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=src/api2/backup/mod.rs;hb=HEAD)
  - [`src/api2/reader/mod.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=src/api2/reader/mod.rs;hb=HEAD)
  - [`src/api2/admin/datastore.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=src/api2/admin/datastore.rs;hb=HEAD)
  - [`src/api2/admin/namespace.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=src/api2/admin/namespace.rs;hb=HEAD)
  - [`src/server/auth.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=src/server/auth.rs;hb=HEAD)
  - [`pbs-client/src/http_client.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=pbs-client/src/http_client.rs;hb=HEAD)
  - [`pbs-client/src/backup_writer.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=pbs-client/src/backup_writer.rs;hb=HEAD)
  - [`pbs-datastore/src/chunker.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=pbs-datastore/src/chunker.rs;hb=HEAD)
  - [`pbs-datastore/src/data_blob.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=pbs-datastore/src/data_blob.rs;hb=HEAD)
  - [`pbs-datastore/src/manifest.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=pbs-datastore/src/manifest.rs;hb=HEAD)
  - [`pbs-datastore/src/catalog.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=pbs-datastore/src/catalog.rs;hb=HEAD)
  - [`pbs-key-config/src/lib.rs`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=pbs-key-config/src/lib.rs;hb=HEAD)
  - [`pbs-tools/src/crypt_config.rs`](https://raw.githubusercontent.com/proxmox/proxmox-backup/master/pbs-tools/src/crypt_config.rs)
  - [`pbs-api-types/src/lib.rs`](https://raw.githubusercontent.com/proxmox/proxmox-backup/master/pbs-api-types/src/lib.rs) & [`pbs-api-types/src/acl.rs`](https://raw.githubusercontent.com/proxmox/proxmox-backup/master/pbs-api-types/src/acl.rs)
  - [`debian/control`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=debian/control;hb=HEAD), [`debian/rules`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=debian/rules;hb=HEAD), [`Makefile`](https://git.proxmox.com/?p=proxmox-backup.git;a=blob_plain;f=Makefile;hb=HEAD)
- Official Proxmox APT Package Indexes:
  - [Trixie (PBS 4.x) `Packages`](https://download.proxmox.com/debian/pbs-client/dists/trixie/main/binary-amd64/Packages)
  - [Bookworm (PBS 3.4.x) `Packages`](http://download.proxmox.com/debian/pbs-client/dists/bookworm/main/binary-amd64/Packages)
- Audited Go Repositories:
  - [`github.com/pbs-plus/pxar`](https://github.com/pbs-plus/pxar) (MIT, pure Go)
  - [`github.com/pbs-plus/pbs-plus`](https://github.com/pbs-plus/pbs-plus) (MIT, Go server)
  - [`github.com/Salvanza/salvanza_client`](https://github.com/Salvanza/salvanza_client) (GPL-3.0, formerly `tizbac/proxmoxbackupclient_go`)
  - [`github.com/elbandi/go-proxmox-backup-client`](https://github.com/elbandi/go-proxmox-backup-client) (MIT, CGO wrapper)
  - [`github.com/tizbac/pmoxs3backuproxy`](https://github.com/tizbac/pmoxs3backuproxy) (GPL-3.0, S3 server proxy)
  - [`github.com/jochumdev/pback`](https://pkg.go.dev/github.com/jochumdev/pback) (superseded)
  - [`github.com/rdemsystems/NimbusBackupClient`](https://github.com/rdemsystems/NimbusBackupClient) (GPL-3.0, Windows GUI merged into Salvanza)
  - [`github.com/abbbi/pbsnbd`](https://github.com/abbbi/pbsnbd) (AGPL-3.0, archived)
