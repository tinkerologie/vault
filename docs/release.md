# Release and Deployment

Read this before you release, tag or deploy Vault. For the rules that apply to
every change, read [AGENTS.md](https://github.com/tinkerologie/vault/blob/main/AGENTS.md).

## Ansible lifecycle

Build without changing the Unraid host:

```bash
make build
```

After explicit user approval and confirmation of the intended deployment
configuration:

```bash
make deploy
make verify
```

Only for an explicitly requested clean reinstall:

```bash
make redeploy
```

- `make build` runs the Ansible build path, including lint, tests, web build,
  and Linux/amd64 compilation.
- `make deploy` changes the configured Unraid host and restarts Vault.
- `make verify` runs read-only live health, API, WebSocket, and MCP checks. It
  prints the deployed commit and warns when it is not the local commit.
- `make redeploy` includes uninstall and can remove configured plugin state.

**Never run `make deploy`, `make verify`, or `make redeploy` without explicit
user approval and confirmed local deployment configuration.** Prefer
`make build deploy verify` for an approved routine release iteration.
Use `make redeploy` only when the user explicitly wants a clean reinstall.

To test on the live host, read [Live testing on Unraid](agents/live-testing.md).

## Validation and release gate

For ordinary implementation work:

1. Run targeted tests for the changed behavior.
2. Run applicable Go and web lint/tests/builds.
3. Run `make pre-commit-run` before committing.

For release-facing binary or UI changes, after user approval:

1. `make build`
2. `make deploy`
3. `make verify`
4. Verify affected UI flows with Playwright or browser tooling.
5. Update `CHANGELOG.md` last.

Do not claim deployment, live verification, or UI verification unless that step
actually completed. Documentation-only changes do not require the live release
gate.

## Promote the changelog

At release time, promote the `## [Unreleased]` section of `CHANGELOG.md` to
`## [v<contents-of-VERSION>] - YYYY-MM-DD` before pushing the matching
`v<contents-of-VERSION>` tag. For example, `VERSION` value `2026.07.10` uses
heading `## [v2026.07.10] - 2026-07-24` and tag `v2026.07.10`.

Before tagging, keep `plugin/vault.plg` on the previous published release.
After the new bundle is available, the release workflow publishes its version,
checksum, and generated `<CHANGES>` together. Missing or empty changelog notes
fail the release before publication. Let the workflow update these manifest
fields.

## Versioning

`VERSION` is the release version source and uses `YYYY.MM.PATCH`. Build
metadata is injected with linker flags defined in the `Makefile`.

## Deployment paths

- Binary: `/usr/local/sbin/vault`
- Database: `/boot/config/plugins/vault/vault.db`
- Configuration: `/boot/config/plugins/vault/vault.cfg`
- Plugin UI/assets: `/usr/local/emhttp/plugins/vault`
- Service script: `/etc/rc.d/rc.vault`
- Default API port: `24085`

Never commit `ansible/inventory.yml`, credentials, real hostnames, or private
network addresses.
