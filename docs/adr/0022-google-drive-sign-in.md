---
status: accepted
---

# Google Drive sign-in with a device code

Vault runs on a server in a home network, usually over plain HTTP and under a local name. Google redirects a browser only to an HTTPS address on a public domain or to localhost, so an ordinary "Sign in with Google" button cannot return to Vault. A service account has no storage of its own in a personal Drive. An earlier Google Drive adapter asked every user for a token made elsewhere, and was removed (#59).

## Decision

- Sign-in uses Google's flow for limited-input devices: Vault shows a code, and the user enters it at Google on any device. It needs no redirect and no server of ours.
- Vault asks for the `drive.file` scope only. It gives access to files that this OAuth client created, and Google classes it as non-sensitive.
- A release build can hold an OAuth client of the Vault project, so that a user needs no Google Cloud project. The build reads it from the environment (`VAULT_GDRIVE_CLIENT_ID`, `VAULT_GDRIVE_CLIENT_SECRET`), and it is never committed. Anyone can extract it from the binary. Google's documentation expects that of installed apps, and it opens no user's Drive without that user's refresh token.
- A Destination can name its own client instead. A build without a client requires one.
- The adapter calls the REST API over `net/http`. It needs few calls, and Google's Go client would add many dependencies.

## Consequences

- All users of the built-in client share its Google quota. rclone had to give up its shared client in 2026 for this reason. That is why a client of the user stays supported.
- The built-in client must not be replaced lightly. `drive.file` hides the backups made with one client from every other client.
- With the refresh token, Vault stores a secret that reaches only its own files. It is sealed like other Destination secrets ([ADR 0005](0005-host-trust-and-secret-ownership.md)) and is left out of the Disaster Recovery Kit; recovery signs in again.
- Permanently deleting a Drive folder also deletes files that `drive.file` hides from Vault. The adapter therefore moves empty folders to the trash and deletes only files for good.

Sources: [internal/storage/gdrive.go](../../internal/storage/gdrive.go), [internal/storage/gdrive_api.go](../../internal/storage/gdrive_api.go), [issue #1091](https://github.com/tinkerologie/vault/issues/1091).
