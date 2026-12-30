# Vault patches to pbs-plus/pxar

This directory holds parts of `github.com/pbs-plus/pxar` **v0.45.0**, copied
from the module cache (MIT licence, see `LICENSE`), plus the Vault patches
listed below. Vault maintains this copy itself
([ADR 0023](../../docs/adr/0023-proxmox-backup-server-destination.md)). The
root `go.mod` selects it with:

```text
replace github.com/pbs-plus/pxar => ./third_party/pxar
```

Only `internal/pbs` may import it. Do not reformat or lint-fix the upstream
files. `.pre-commit-config.yaml`, `gosec` (Makefile) and CodeQL skip
`third_party/`, so that the upstream code stays easy to diff and re-sync.

## What is copied

- The archive format: the root package without `vfs.go`, and `format`,
  `encoder`, `decoder`, `accessor` and `binarytree`.
- `buzhash`: the chunk boundaries of the official client.
- From `datastore`: `blob.go`, `crypt.go`, `dynamic_index.go`, `format.go`,
  `index.go` and `manifest.go`, with their tests.

`accessor` reads single entries of an archive. Only the upstream tests need it.
Vault lists an archive with one pass of `decoder` (#1120), because `accessor`
reads the metadata of a whole folder to find one entry in it: 56 chunk downloads
for one of a million files, against 26 for the list of all of them.

## What is left out, and why

- `backupproxy` and `transfer`, the PBS connections and sessions.
  `internal/pbs` has its own, on Go's HTTP/2 client. The upstream client has no
  context support, one failed archive ends the whole session, it holds a whole
  split payload in memory, it can give two concurrent requests the same stream
  number, it knows only API tokens and the system CA, and it loads the previous
  index only for the first archive of a session.
- `fusefs`, `vfs`, `cmd`, `scripts`, `internal`, `README.md`, and the
  catalogue, chunk store, fixed index and restorer parts of `datastore`: Vault
  does not use them.

To add a package later, copy it from the same version and list it here.

## Patch 1: no top-level `crypt-mode` in the manifest

- **Vault issue:** tinkerologie/vault#1117 (needed by #1126)
- **Files:** `datastore/manifest.go`; `datastore/crypt_test.go` no longer sets
  the field
- **Test:** `datastore/vault_patches_test.go`
  (`TestManifestHasNoTopLevelCryptMode`)

PBS does not know this field. It becomes part of the signed text, so the
official client refused an encrypted snapshot with `wrong signature in
manifest`.

## Patch 2: a limit for decompressed blobs

- **Vault issue:** tinkerologie/vault#1117
- **File:** `datastore/blob.go`
- **Test:** `datastore/vault_patches_test.go`
  (`TestDecodeBlobRefusesExpansionPastTheLimit`)

A damaged or hostile server could send a small blob that expands to many
gigabytes. The decoder now stops at the largest legal blob, 128 MiB.

## Patch 3: a limit for the metadata of one entry

- **Vault issue:** tinkerologie/vault#1120
- **File:** `decoder/decoder.go`
- **Tests:** `decoder/vault_patches_test.go` (`TestEntryContentIsLimited`,
  `TestTinyAttributesAreLimited`)

An archive can give one entry attributes without end, or announce a prelude of
any size, and the decoder keeps both in memory. It now stops at 64 MiB for one
entry. Each attribute counts 64 bytes more than its content, because an attribute
of one byte takes about 40 bytes of memory.

## Patch 4: signature of the downloaded manifest

- **Vault issue:** tinkerologie/vault#1126
- **File:** `datastore/crypt.go`
- **Test:** `datastore/vault_patches_test.go` (`TestVerifyManifest`)

`VerifyManifestSignature` put the correct signature of a changed manifest in its
error, so a log could help to forge one. It also compared in variable time. Both
are fixed. The new `VerifyManifest` checks the text as it was downloaded, as the
official client does. A signed field that this version does not know therefore
does not break the check, and the result holds nothing that was not signed.

`GenerateKeyFile`, `LoadKeyFile` and `LoadKeyFileNoPassword` have no limit for the
work that a keyfile asks for. Vault does not call them: `internal/pbs/key.go` opens
keyfiles.

## Patch 5: the size of a chunk is known

- **Vault issue:** tinkerologie/vault#1093
- **File:** `datastore/blob.go` (`DecodeSizedBlob`)
- **Test:** `datastore/vault_patches_test.go` (`TestDecodeSizedBlob`)

The index says how many bytes a chunk holds. `DecodeSizedBlob` allocates exactly
that, and refuses a chunk that expands to more or holds less. `DecodeBlob` allows
128 MiB for each. `DecodeBlobMax` is for a blob of unknown size that comes from
another server: it stops at the limit of the caller, and uses memory only for
what the blob holds.

## Patch 6: a cut archive is not a clean end

- **Vault issue:** tinkerologie/vault#1093
- **File:** `decoder/decoder.go` (`handleFilename`)
- **Test:** `decoder/vault_patches_test.go` (`TestCutArchiveIsNoCleanEnd`)

A stream that ended after the name of an entry gave a plain `io.EOF`, as the end
of the root folder does. A caller took it for a complete archive.

## Go and dependency baseline (not a code patch)

`go.mod` declares the Go version of the root module and the dependency versions
that the root module selects. Dependabot and `make security-check` cover this
module directly. A dependency bump here can change the root `go.mod` and
`go.sum`: run `go mod tidy` in the root and commit the result in the same pull
request.

## Adding a patch or updating

Keep each patch small, mark it with a `Vault patch` comment, add a test in a
new `*_test.go` file rather than editing upstream tests, and list it here.

After an update, run `make test-third-party` and the live tests in
[docs/agents/pbs-testing.md](../../docs/agents/pbs-testing.md). The live tests
include a restore with the official client.
