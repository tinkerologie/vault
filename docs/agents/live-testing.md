# Live testing on Unraid

Read this before you test Vault on a live Unraid host.

This file must not contain hostnames, addresses, key names, credentials or Job
IDs. Keep those in your local notes.

## Get approval first

AGENTS.md applies: do not run `make deploy`, `make verify` or `make redeploy`
without explicit user approval. Ask the maintainer which Jobs on the host are
disposable test Jobs.

## Safety rules

- Create only throwaway resources. Give each one a name that starts with `zz`,
  for example `zz-989-dest`. This applies to containers, Jobs, Destinations,
  folders, shares, networks and volumes.
- Run backups, restores and drills only on `zz` resources or on disposable test
  Jobs. Do not run, change or delete a production Job.
- Never restore in place over a live container, VM, folder or flash drive.
  Restore to a `zz` folder instead.
- To test Restore Point deletion, create a `zz` Job. The disposable test Jobs
  must keep their history.
- Before you delete something, list it and check its name.
- Do not copy live data, names or addresses into fixtures, issues or pull
  requests.
- Give each reproduction loop a time limit, on the host and on your computer.
  Make it stop when one attempt hangs.

## Access

`scripts/unraid-ssh` reads the host, user and key from `ansible/inventory.yml`.
It never prints them.

```bash
scripts/unraid-ssh 'uptime'    # run one command
scripts/unraid-ssh --tunnel    # open the API tunnel and print its URL
scripts/unraid-ssh --close     # close the connection and the tunnel
```

- All commands share one connection (an SSH ControlMaster socket). Do not call
  `ssh` in a loop: Unraid refuses new logins after too many attempts.
- ssh joins the arguments into one remote command line. Put a command that has
  spaces, pipes or quotes in single quotes.
- The API needs no key through the tunnel, because the daemon sees a local
  client. Treat the tunnel as administrator access.
- Set `VAULT_TUNNEL_PORT` if the local port is in use. Set `VAULT_INVENTORY` to
  read another inventory, for example from a worktree.
- The Unraid host has no Python. Use `scripts/unraid-ssh` or the Ansible `raw`
  module.

## Proxmox Backup Server

[Testing against Proxmox Backup Server](pbs-testing.md) tells how to start a
throwaway server and run the live tests of `internal/pbs`.

## Deploy from a worktree

1. Copy `ansible/inventory.yml` from the main checkout into the worktree.
2. Commit your changes, so that the deployed commit identifies the build.
3. After approval, run `make build deploy verify` in the worktree.
4. Check that `make verify` reports the commit you expect.
5. Delete the copied inventory from the worktree.

After the test, deploy `main` again if the host must not keep the test build.

## Clean up

Remove everything the test created, on the host and on your computer. Check each
item:

- [ ] `zz` containers and their networks
- [ ] `zz` Jobs, then `zz` Destinations
- [ ] `zz` folders and shares, including restored files
- [ ] NFS exports and mounts that the test added
- [ ] Images that the test pulled, and dangling images
- [ ] Anonymous volumes that no container uses
- [ ] Test binaries and temporary files on the host
- [ ] The shared connection (`scripts/unraid-ssh --close`)
- [ ] The copied `ansible/inventory.yml`
- [ ] Local background processes that you started. List them (`pgrep -fl <name>`)
      and stop them before you report that cleanup is complete.
- [ ] Local temporary files

Keep images, named volumes and build cache that the test did not create. An
image is unused only when no container, running or stopped, uses it.
