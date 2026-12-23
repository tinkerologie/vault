# AGENTS.md — Vault Agent Instructions

## Mandatory Development Workflow

1. **Issue first.** Open a GitHub Issue from the Bug report or Enhancement
   request form before you write code.
2. **Branch.** Work on `feat/<issue-id>-<description>` or
   `fix/<issue-id>-<description>`. NEVER commit directly to `main`.
3. **Changelog.** Update `CHANGELOG.md` for user-facing or architectural changes.
4. **Local checks.** Run the tests and `make pre-commit-run`. When Go or web
   source changed, also run `make coverage-patch`; when `web/` changed, also run
   `make lint-web`. All must pass with zero errors and zero warnings.
5. **Rebase, then open a DRAFT PR** (`gh pr create --draft`). Complete every
   field and governance box of `.github/pull_request_template.md` with real
   terminal output. Write `Closes #<id>` when the PR fully resolves the issue,
   or `Part of #<id>` for partial work.
6. **Mark it ready** (`gh pr ready`) when the local checks pass and the PR text
   is complete. Do not wait for CI on the draft: marking the PR ready restarts
   CI, and Greptile reviews only ready PRs.
7. **Clear the gates before merge.** Every status check passes, including
   `codecov/patch`, and every review thread is resolved. Cover new lines with
   tests; never lower a coverage target or add an ignore rule. Batch fixes into
   one push, because each push repeats CI and the reviews.

Read [Issue and Pull Request Governance](CONTRIBUTING.md#issue-and-pull-request-governance)
before you open a PR, and when a PR gets a Tinkerologie-Bot report, a `conflicts`
label, or a `stale` label.

This is the repository-wide source of truth for AI coding assistants. Keep it
short, durable, and aligned with the current source. Path-specific rules live
in `.github/instructions/`; optional GitHub Copilot profiles live in
`.github/agents/`.

When documentation and source disagree, verify the source and update the
documentation in the same change.

## Project

- **Product:** Vault, a third-party Unraid backup and restore plugin
- **Runtime:** Go daemon on Linux/amd64, built with `CGO_ENABLED=0`
- **UI:** Svelte 5 single-page application embedded in the Go binary
- **API:** Chi v5 REST API, WebSocket events, and MCP endpoint
- **Database:** SQLite via `modernc.org/sqlite`
- **Repository:** `github.com/tinkerologie/vault`

Vault runs with privileged access to Docker, libvirt, filesystems, and storage
credentials. Treat restore, deletion, deployment, database replacement, and
path remapping as sensitive operations.

## Read Before Editing

Read the source that owns the contract you are changing:

| Area                      | Authoritative source                                         |
| ------------------------- | ------------------------------------------------------------ |
| API routes and middleware | `internal/api/routes.go`, `internal/api/middleware.go`       |
| Handler response helpers  | `internal/api/handlers/respond.go`                           |
| Database open/schema      | `internal/db/db.go`, `internal/db/migrations.go`             |
| Engine contracts          | `internal/engine/types.go`                                   |
| Storage contracts/factory | `internal/storage/adapter.go`, `internal/storage/factory.go` |
| Backup execution          | `internal/runner/`                                           |
| Scheduling                | `internal/scheduler/`                                        |
| Web UI                    | `web/src/`, `web/package.json`                               |
| Build and packaging       | `Makefile`, `ansible/`, `plugin/vault.plg`                   |
| Release automation        | `.github/workflows/`, `VERSION`, `CHANGELOG.md`              |

Do not copy interface signatures, endpoint lists, dependency versions, or
schema inventories from this file without checking those sources.

## Architecture

```text
Cobra CLI
  └─ API server (Chi + WebSocket + MCP)
      ├─ handlers
      ├─ scheduler
      ├─ runner
      │   ├─ engine handlers
      │   └─ storage adapters
      └─ SQLite repositories
```

Follow existing wiring. Do not introduce a second router, bypass the storage
factory, duplicate runner behavior in handlers, or add speculative
abstractions. [`docs/architecture.md`](docs/architecture.md) lists the main packages.

## Core Constraints

- Use idiomatic Go, `gofmt`, and `goimports`.
- Wrap errors with useful context using `%w`.
- Propagate `context.Context` through cancellable work.
- Keep the binary pure Go; do not introduce CGO dependencies.
- Put Linux-only implementations behind build tags and keep non-Linux builds
  working with an appropriate stub.
- Keep SQLite in WAL mode with DSN pragmas applied to every connection.
- Validate input at API, filesystem, storage, and restore trust boundaries.
- Never log credentials, API keys, passphrases, cookies, private keys, or
  sensitive configuration blobs.
- Never commit `ansible/inventory.yml`, credentials, real hostnames, or private
  network addresses.
- Reuse `internal/safepath` for untrusted or storage-relative paths.
- Preserve unrelated working-tree changes.

## Search

Use `rg` for ordinary source and text searches. Use `ast-grep` only when the
query genuinely depends on syntax. `ast-grep` does not parse Svelte files;
use `rg` or Svelte-aware tooling there.

Before changing a shared function or interface, find every caller. Fix a bug
at the common root when possible and add the smallest regression check that
would fail without the fix.

## Build and Test

The `Makefile` and `web/package.json` list every target. Use targeted tests while
iterating, then run the checks proportional to the change. `make test-pkg
PKG=./internal/runner` runs one whole Go package the way CI does. Run
`make pre-commit-run` before every push. See `CONTRIBUTING.md` for the layer a
web test belongs in.

## Release and Deployment

Releasing, tagging, deploying, or finishing a release-facing binary or UI change:
read [`docs/release.md`](docs/release.md).

**Never run `make deploy`, `make verify`, or `make redeploy` without explicit
user approval and confirmed local deployment configuration.** Use
`make redeploy` only when the user explicitly wants a clean reinstall: it can
remove configured plugin state.

Do not claim deployment, live or UI verification unless that step completed.

## Changelog

`CHANGELOG.md` is consumed by the application and release workflow. Add a
concise entry under `## [Unreleased]` for user-visible or release-facing
changes. Use only the headings Added, Changed, Fixed, Removed and Security at
`###` level. Start each bullet with a dash and a space at column zero.

## Git

- Use Conventional Commits.
- Stage only the files required by the task.
- Do not discard, overwrite, or reformat unrelated user changes.
- Inspect branch and remote divergence before merge or push operations.
- Do not commit, push, merge, tag, release, or open a pull request unless the
  user requests it.

## Agent skills

Before using engineering skills, read the [Agent skills section in
CLAUDE.md](CLAUDE.md#agent-skills) for issue tracker, triage label, and domain
documentation configuration.
