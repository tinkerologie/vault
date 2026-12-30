# Testing against Proxmox Backup Server

`internal/pbs` is the only package that talks to Proxmox Backup Server (PBS).
Its tests have two layers:

- **Offline:** `go test ./internal/pbs/` uses the fake server in
  `internal/pbs/pbstest`. This is the normal test run. Tests of other packages
  can start the same fake with `pbstest.New(t)`.
- **Live:** the `TestLive…` tests need a real PBS 4.2 and are skipped without
  one. `TestLiveContract` runs the same tests as the offline `TestContract`. When
  the two disagree, correct the fake.

Run the live tests after a change to `internal/pbs`, `internal/pbs/pbstest` or
`third_party/pxar`.

## Start a server

You need Docker on an amd64 host. Proxmox publishes no arm64 packages. Follow
[Live testing on Unraid](live-testing.md) when you use the Unraid host.

```bash
docker run -d --name zz-pbs --tmpfs /run debian:trixie-slim sleep infinity
docker cp scripts/pbs-test-server.sh zz-pbs:/setup.sh
docker exec zz-pbs /setup.sh
```

The script installs PBS and the official client, creates one datastore and three
API tokens, and writes the test settings to `/root/pbs-test.env` in the
container. That file holds secrets: do not print it. After `docker restart
zz-pbs`, run the script again to start PBS.

## Run the live tests

Run them as root inside the container. Only root can check owners, and only
there can the tests use the official client and the PBS verification.

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -o /tmp/pbs.test ./internal/pbs/
docker cp /tmp/pbs.test zz-pbs:/pbs.test
docker exec zz-pbs bash -c '. /root/pbs-test.env; /pbs.test -test.v -test.run TestLive'
docker rm -f zz-pbs
```

`internal/pbsdest` (`TestLive`) and `internal/api` (`TestLivePBSDestination`) test
the Destination itself with the same variables. They write nothing to PBS, so you
can run them from any machine that reaches the server.

`TestLivePBSBackupThroughTheAPI` and `TestLiveRestoreRequestForPBS` in `internal/api`, and some of the `TestPBS…` and `TestVaultManaged…` tests in
`internal/runner`, back up, restore, protect and prune a small folder. The runner tests use the live
server when `ADDR` is set, and the fake one without it. They delete their
snapshots at the end.

The run takes about half a minute and needs about 200 MB. PBS delays its answer
to a wrong login, which takes half of that time. Set `VAULT_PBS_TEST_IDLE=10m` to
also test a session that is idle for ten minutes before each use.

| Variable (`VAULT_PBS_TEST_…`) | Meaning                                                 |
| ----------------------------- | ------------------------------------------------------- |
| `ADDR`                        | Host and port. The live tests are skipped without it    |
| `DATASTORE`                   | A datastore for the tests only                          |
| `TOKEN`, `SECRET`             | A token with the role `DatastorePowerUser`              |
| `OTHER_TOKEN`, `OTHER_SECRET` | A token with `DatastoreBackup` that owns no snapshots   |
| `NONE_TOKEN`, `NONE_SECRET`   | A token without any right                               |
| `FINGERPRINT`                 | The SHA-256 fingerprint of the certificate              |
| `IDLE`                        | How long `TestLiveIdle` waits. It is skipped without it |

The tests of keyfiles let the official client make them, which needs `script` on
the server. `pbstest.Keyfile` makes them for the other tests.

## What PBS does not tell

These answers of PBS 4.2 are easy to misread. The live tests check them.

- **An empty snapshot list with HTTP 200 is not proof that nothing is there.** A
  token with `DatastoreBackup` or `DatastorePowerUser` sees only its own groups.
  PBS leaves out the groups of other logins without a message.
- **A snapshot is listed while its backup runs**, without `index.json.blob`. PBS
  refuses to delete it (`unable to acquire snapshot lock`).
- **A group is gone after its last snapshot was deleted.** The list is then empty,
  as for a token that does not see the group.
- **A token without any right gets HTTP 403**, for the status, the list and both
  sessions.
- **A datastore that does not exist also gets HTTP 403**, unless the token has
  rights on every datastore. The client cannot tell the two causes apart.
- **The namespace call confirms namespaces that do not exist.** The client lists
  the groups of a namespace instead, which fails when the namespace is missing.
- **An index without chunks cannot be closed, and an open index blocks the
  commit.** The client adds one small chunk to the index of an item that failed
  before its first chunk.
