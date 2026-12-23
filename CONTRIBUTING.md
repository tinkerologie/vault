# Contributing to Vault

Thank you for your interest in contributing to Vault. This project welcomes contributions from human developers and autonomous AI coding agents alike.

Go backup and replication daemon with Svelte web UI for Unraid servers.

To maintain code quality, protect maintainer capacity, and prevent maintainer burnout, all contributors must follow the standardized development and governance workflow outlined below.

---

## Code of Conduct and Standards

- Be respectful, constructive, and collaborative.
- Zero secrets policy: Never commit passwords, tokens, API keys, private certificates, or personal data.
- Code review: check each change against [CODING_STANDARDS.md](CODING_STANDARDS.md).
- Anti-burnout principle: Perform full due diligence locally before opening pull requests or requesting review.

---

## Documentation style

Use [ASD-STE100 Simplified Technical English, Issue 9](https://www.asd-ste100.org/STE_downloads.html) for new or revised technical prose.

- Use the approved dictionary meanings and parts of speech. Use the same technical term for each item.
- Use active voice. Use the imperative for instructions.
- Use a maximum of 20 words for each instruction and 25 words for each descriptive sentence.
- Put one instruction in each sentence unless the actions occur at the same time.
- Put a condition before the command if the reader must know the condition first.
- Keep exact commands, identifiers, and interface labels. Check the prose that explains them.

Review both the writing rules and the dictionary before you submit a documentation change.

## Development Workflow

All contributions—whether submitted by humans or AI agents—must adhere to this step-by-step workflow:

### 1. Open a GitHub Issue First

- Every bug fix, feature, or enhancement must start with an issue.
- Use the appropriate GitHub Issue Form:
  - Bug Report (`01-bug-report.yml`)
  - Enhancement Request (`02-enhancement-request.yml`)
- Blank or unstructured issues are disabled. Pull requests without a corresponding issue will be closed.

### 2. Create a Dedicated Branch

- Create a feature or bugfix branch off `main`:
  - Features: `git checkout -b feat/<issue-number>-<short-description>`
  - Fixes: `git checkout -b fix/<issue-number>-<short-description>`
  - Documentation: `git checkout -b docs/<issue-number>-<short-description>`
- Never commit directly to the default branch (`main`).

### 3. Implementation and Local Validation

- Implement changes following project conventions and the approved plan.
- Update `CHANGELOG.md` under `## [Unreleased]` describing what changed and why.
  On release, these entries become the Unraid plugin's Release Notes dialog content.
- Run all required local validation checks (tests with coverage, linters, type checkers, and formatters). Ensure all checks pass with zero errors and zero warnings.

### 4. Follow the Pull Request Template

- Open a Pull Request using `.github/pull_request_template.md`.
- Complete all sections in the template:
  - Summary of changes
  - Linked issue keywords (`Fixes #<issue>`, `Closes #<issue>`, `Addresses #<issue>`)
  - Verification steps and pasted terminal output
  - Mandatory Pre-Submission Governance checklist (every box must be checked)

### 5. Open PR as DRAFT First

- Open each pull request in Draft mode (`gh pr create --draft`, or select "Create draft pull request" in GitHub).
- Use the draft to complete the template and to read your own diff.

### 6. Mark Ready for Review

- Mark the pull request ready when all local checks pass and the template is complete.
- Do not wait for CI on the draft. When you mark a pull request ready, CI starts again and cancels a run in progress.
- Greptile reviews only pull requests that are ready.
- Maintainers can convert a pull request with an incomplete template or unverified changes back to draft.

### 7. Automated Quality Gates and Merge Criteria

Before a merge, a pull request must satisfy these gates:

- Status checks: All checks must pass, including CI Gate, Coverage Gate, and PR Governance.
- Codecov: `codecov/patch` must pass. Run `make coverage-patch` before a push for a close estimate.
- Reviews: Resolve every review thread. Copilot and Greptile reviews are optional services. If a quota stops one, a local review is sufficient.

Put all fixes for one review round in one push. Each push runs CI and the reviews again.

---

## Local Development and Verification

### Prerequisites and Setup

- Go, at the version in `go.mod` or later
- Node.js (v20+) and npm (for Svelte UI in `web/`)
- Pre-commit (`make pre-commit-install`)

### Validation Commands

```bash
# Go dependencies and local build
make deps
make build-local

# Run Go unit and integration tests
make test

# Run one whole Go package the way CI does
make test-pkg PKG=./internal/runner

# Run Go linter and security audit
make lint
make security-check

# Check the coverage of your changed lines, as codecov/patch does
make coverage-patch

# Build and test web frontend
cd web && npm ci && npm run build && npm run lint && npm test && cd ..

# Run all pre-commit hooks
make pre-commit-run
```

`make pre-commit-install` installs two Git hooks. Formatting and file checks run on each commit. Vet, build, lint, and the security scan run on each push.

The `Makefile` pins the version of each Go tool and installs it in `.tools/`. To change a version, edit only the `Makefile`.

`make coverage-patch` runs the full Go and web test suites. For a faster estimate, name the packages: `make coverage-patch COVERAGE_PKGS=./internal/db`. That estimate can leave out changed files in other packages. On macOS and Windows, the command cannot measure Linux-only files. It lists each changed file that it did not measure.

### Choosing a Web Test Layer

The web UI has three test layers. Pick the cheapest one that can observe the behaviour you are changing.

| Layer      | Files                                                                               | Environment                        | Use it for                                                                                                             |
| ---------- | ----------------------------------------------------------------------------------- | ---------------------------------- | ---------------------------------------------------------------------------------------------------------------------- |
| Pure logic | `web/src/**/*.test.js`                                                              | Vitest, Node                       | Functions and rune stores in `web/src/lib`. Move logic out of a component into `lib/` when you can test it there.      |
| Component  | `web/src/pages/**/*.component.test.js`, `web/src/components/**/*.component.test.js` | Vitest, jsdom, Testing Library     | A page's or component's wiring: guards, effects, lifecycle, failed fetches, and scroll handling with stubbed geometry. |
| End-to-end | `tests/*.spec.ts`                                                                   | Playwright, real browser, mock API | Real layout, smooth scrolling, pixel anchoring, and flows across pages.                                                |

Component tests drive the rendered page through events and store or API updates. Do not export private handlers or add test-only props to reach a branch. Test a failed fetch through the real store with a mocked `api.js`, because that is the contract production relies on. jsdom has no layout, so `web/src/test-support/scroll-box.js` stubs `scrollHeight`, `clientHeight` and `scrollTop` for scroll containers.

`npm --prefix web test` runs both Vitest projects. To iterate on one:

```bash
cd web
npx vitest run --project unit
npx vitest run --project component
```

### Keeping the Mock API in Step with the Daemon

The end-to-end layer runs against `tests/mocks/vault-api.ts`, not a real daemon, so its defaults must use the daemon's response shapes. `tests/contracts/daemon-shapes.json` pins the shapes of the History trend, Storage capacity and Health summary responses. `TestDaemonShapeContract` (`internal/api/handlers/contract_shapes_test.go`) fails when a handler's shape stops matching the file, and `tests/mock-contract.spec.ts` fails when the mock's defaults do. After an intentional API change, update the mock defaults, then regenerate the file:

```bash
go test ./internal/api/handlers -run TestDaemonShapeContract -update-contracts
```

Two more generated contracts keep the mock and the Web UI 1:1 with the daemon:

- `tests/contracts/daemon-routes.json` lists every route, walked from the Chi router by `TestDaemonRouteContract` (`internal/api/contract_routes_test.go`). `tests/route-contract.spec.ts` fails when the Web UI calls a route the daemon doesn't serve, when the mock declares one, or when the Web UI calls a route the mock leaves unserved without a reason in that spec. The mock answers only the routes listed in `tests/mocks/mock-routes.ts`.
- `tests/contracts/daemon-endpoints.json` records the status and shape of every response the Web UI reads, served through the real router from a seeded database by `TestDaemonEndpointContract` (`internal/api/contract_endpoints_test.go`). A stand-in host (`Server.SetHost`) answers discovery and the stale-item scan, and Docker is unreachable, so the file is the same on Linux, macOS and Windows. Each list's shape merges all of its elements, so seed an optional (omitempty) field on any element to record its shape; the mock may send it only once it is recorded. `tests/endpoint-contract.spec.ts` replays each request against the mock and checks every element of every list.

Mock records go out through the helpers in `tests/mocks/daemon-records.ts`, which send exactly the daemon's fields. After adding a route or changing a response, update the mock, then regenerate both files:

```bash
go test ./internal/api -run 'TestDaemon(Route|Endpoint)Contract' -update-contracts
```

Serve a malformed payload, for example to test UI hardening, from a `page.route()` override or a mock option in that spec, never from the mock's defaults.

### Adding a Storage Backend

1. Implement the `Adapter` interface in `internal/storage/` and register the backend in `internal/storage/factory.go`.
2. Classify every JSON config field of the backend in `internal/drkit/destination.go` under `publicFields`, `secretFields`, or `ignoredFields`.
3. Run `go test ./internal/drkit/...` to verify the classification.

The guard test `TestStorageAdapterFieldsClassified` inspects `internal/storage/factory.go` and every adapter config struct. It fails if any backend or JSON field is unclassified for the Disaster Recovery Kit.

---

## Commit Message Guidelines

We follow Conventional Commits:

- `feat(<scope>): <description>` — New feature
- `fix(<scope>): <description>` — Bug fix
- `docs(<scope>): <description>` — Documentation changes
- `test(<scope>): <description>` — Adding or updating tests
- `refactor(<scope>): <description>` — Code restructuring without functional change
- `chore(<scope>): <description>` — Tooling, dependencies, or repository maintenance

---

## Pull Request Governance Summary

- No spam or back-to-back PRs: Batch related changes into a single PR.
- AI-assisted PRs require human verification and local testing before submission.
- All template checkboxes must be confirmed.
- PRs must remain in Draft until the local checks pass.

## Issue and Pull Request Governance

These rules apply to every contributor, including AI coding agents. The full org-wide rules are in
[GOVERNANCE.md](https://github.com/tinkerologie/.github/blob/main/GOVERNANCE.md).

1. **Issue first.** Open an issue with the bug or enhancement template before opening a pull
   request. Keep the title prefix `[Bug]:` or `[Enhancement]:`, followed by a space and the title.
   Automation applies the `bug` or `enhancement` label when it can tell the type. The labeler skips issues labeled
   `question`, `duplicate`, `invalid`, `wontfix`, or `no-type`, and never re-adds a type label that
   a maintainer removed.
2. **Link the issue.** In **Related Issues**, use `Closes #<number>`, `Fixes #<number>`, or `Resolves #<number>` if the pull request completes the issue. These keywords close the issue when the pull request merges.
   For partial work, use `Part of #<number>` or `Related to #<number>`. The issue must exist. You can link a public issue in another repository (`owner/repo#123`).
   Only maintainers with write access or higher can use `None` for housekeeping. Examples include documentation, CI, and dependency changes.
3. **One change at a time.** Contributors without write access can have at most 2 open, non-draft
   pull requests here. GitHub enforces this limit, and draft pull requests do not count toward it.
   Do not open PRs that edit the same files as another open PR, such as `CHANGELOG.md`,
   translations, `README.md`, or generated bundles. Wait for the first to merge, rebase, then
   continue.
4. **Act on the Tinkerologie-Bot report.** When PR governance fails, Tinkerologie-Bot posts one comment
   listing every problem as a numbered item. Fix each item by editing the PR description or pushing
   the missing change. The check runs again and updates the comment.
5. **Rebase before review.** Rebase on `main` before marking a PR ready for review.
6. **Resolve conflicts first.** If a pull request has the `conflicts` label, rebase on `main`. Resolve the conflicts. Keep every `CHANGELOG.md` entry under `[Unreleased]`. Run the tests again. Then force-push before you continue.
7. **Coverage.** `codecov/patch` must pass: at least 90% of added or changed lines must be
   covered by tests. Add tests for uncovered lines in the Codecov comment. In the pull request description, explain each line you leave uncovered. Do not lower coverage targets or add rules to ignore uncovered lines.
8. **Stale items.** Issues and PRs with no activity for 14 days are labeled `stale` and closed 30
   days later unless there is new activity. These labels are exempt:
   - Stale exemptions follow the [organisation's protected-label policy](https://github.com/tinkerologie/.github/blob/main/GOVERNANCE.md#5-stale-items), including Matt Pocock workflow states. Repository-specific exemptions are in `.github/workflows/stale.yml`.
