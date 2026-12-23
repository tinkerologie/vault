package main

import (
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Release and CI trust boundaries (#537, #560). The workflows cannot run
// locally, so these checks pin the properties that must survive later edits.

// workflowJob returns the text of one job from a workflow file.
func workflowJob(t *testing.T, workflow, job string) string {
	t.Helper()
	_, jobs, found := strings.Cut(workflow, "\njobs:\n")
	if !found {
		t.Fatal("workflow has no jobs section")
	}
	_, rest, found := strings.Cut("\n"+jobs, "\n  "+job+":\n")
	if !found {
		t.Fatalf("workflow has no %q job", job)
	}
	if loc := regexp.MustCompile(`(?m)^  [a-zA-Z0-9_-]+:$`).FindStringIndex(rest); loc != nil {
		return rest[:loc[0]]
	}
	return rest
}

func assertOrder(t *testing.T, text string, earlier, later string) {
	t.Helper()
	first, second := strings.Index(text, earlier), strings.Index(text, later)
	if first < 0 || second < 0 || first > second {
		t.Errorf("%q must appear before %q", earlier, later)
	}
}

func TestReleaseValidatesTagBeforeRunningItsCode(t *testing.T) {
	workflow := readRepoFile(t, ".github/workflows/release.yml")
	validate := workflowJob(t, workflow, "validate-ref")
	for _, want := range []string{"ref: main", "persist-credentials: false", "merge-base --is-ancestor", "refs/tags/"} {
		if !strings.Contains(validate, want) {
			t.Errorf("validate-ref job is missing %q", want)
		}
	}
	for _, gone := range []string{"make ", "npm ", "go build", "go test", "secrets."} {
		if strings.Contains(validate, gone) {
			t.Errorf("validate-ref job must not contain %q", gone)
		}
	}

	build := workflowJob(t, workflow, "release")
	if !strings.Contains(build, "needs: validate-ref") {
		t.Error("release job must need validate-ref")
	}
	if !strings.Contains(build, "ref: ${{ needs.validate-ref.outputs.sha }}") {
		t.Error("release job must check out the validated commit, not a movable name")
	}
}

func TestReleaseTokenNeverMeetsReleaseRefCode(t *testing.T) {
	workflow := readRepoFile(t, ".github/workflows/release.yml")
	if strings.Contains(workflow, "x-access-token") {
		t.Error("release workflow must not put a token in a git URL")
	}

	build := workflowJob(t, workflow, "release")
	for _, gone := range []string{"TINKER_RELEASE", "create-github-app-token", "PLG_PUSH_TOKEN"} {
		if strings.Contains(build, gone) {
			t.Errorf("job that runs release-ref code must not contain %q", gone)
		}
	}

	publish := workflowJob(t, workflow, "publish-plg")
	if !strings.Contains(publish, "ref: main") {
		t.Error("publish-plg must check out main")
	}
	if !strings.Contains(publish, "persist-credentials: false") {
		t.Error("publish-plg must not persist checkout credentials")
	}
	if !strings.Contains(publish, "environment: release") {
		t.Error("publish-plg must run in the release environment")
	}
	for _, gone := range []string{"build/plgnotes", "make ", "npm ", "go test", "needs.validate-ref.outputs.sha"} {
		if strings.Contains(publish, gone) {
			t.Errorf("publish-plg must not contain %q", gone)
		}
	}
	// The token exists only after the last code from the checkout has run.
	assertOrder(t, publish, "go build", "create-github-app-token")
	assertOrder(t, publish, `"$RUNNER_TEMP/plgnotes" update-plg`, "create-github-app-token")
	assertOrder(t, publish, "create-github-app-token", "gh auth setup-git")
	if got := strings.Count(publish, "steps.release-token.outputs.token"); got != 1 {
		t.Errorf("the token must reach exactly one step, found %d references", got)
	}
}

// A PR merging while publish-plg runs must not lose the release's PLG update.
// A retry regenerates it on the new main; its published-version guard rejects
// downgrades instead of pairing another version with this release's hash.
// Nothing fetched is run, and the regeneration never sees the token.
func TestPLGPushRegeneratesOnNewMainWithoutRunningFetchedCode(t *testing.T) {
	publish := workflowJob(t, readRepoFile(t, ".github/workflows/release.yml"), "publish-plg")
	beforeMint, afterMint, found := strings.Cut(publish, "create-github-app-token")
	if !found {
		t.Fatal("publish-plg does not mint a token")
	}
	const regenerate = `env -u GH_TOKEN bash "$RUNNER_TEMP/update-plg.sh"`
	if !strings.Contains(beforeMint, `> "$RUNNER_TEMP/update-plg.sh"`) {
		t.Error("the update script must be written outside the checkout before the token exists")
	}
	assertOrder(t, afterMint, "git push origin main", "git reset --hard FETCH_HEAD")
	assertOrder(t, afterMint, "git reset --hard FETCH_HEAD", regenerate)
	if strings.Contains(afterMint, "git pull") || strings.Contains(afterMint, "git rebase") {
		t.Error("a replayed commit can pair a new manifest version with this release's hash")
	}
	for _, gone := range []string{"go build", "go run", "make ", "npm ", "python3", "./"} {
		if strings.Contains(afterMint, gone) {
			t.Errorf("steps holding the token must not run %q", gone)
		}
	}
}

// Two gosec versions once gave two answers for the same commit. Only the
// Makefile may name a tool version, and every caller goes through it (#992).
func TestGoToolsArePinnedOnlyInTheMakefile(t *testing.T) {
	makefile := readRepoFile(t, "Makefile")
	for _, tool := range []string{"GOLANGCI_LINT", "GOSEC", "GOVULNCHECK", "GOIMPORTS"} {
		if !regexp.MustCompile(`(?m)^` + tool + `_VERSION := v\d+\.\d+\.\d+$`).MatchString(makefile) {
			t.Errorf("the Makefile must pin an exact %s_VERSION", tool)
		}
	}
	callers := map[string][]string{
		".github/workflows/ci.yml":           {"run: make lint\n", "run: make lint GOOS=windows ", "run: make security-check\n"},
		".pre-commit-config.yaml":            {"entry: make lint\n", "entry: make -j3 security-check\n", "make -s goimports-path"},
		"ansible/roles/build/tasks/main.yml": {"cmd: make lint\n"},
		"scripts/setup-pre-commit.sh":        {"make tools "},
	}
	direct := regexp.MustCompile(`cmd/(golangci-lint|gosec|govulncheck|goimports)@|golangci-lint-action@|golangci-lint run|\bgosec -|\bgovulncheck \./`)
	for file, commands := range callers {
		text := readRepoFile(t, file)
		for _, want := range commands {
			if !strings.Contains(text, want) {
				t.Errorf("%s must run %q", file, want)
			}
		}
		if found := direct.FindString(text); found != "" {
			t.Errorf("%s bypasses the pinned tools with %q", file, found)
		}
	}
	if !strings.Contains(workflowJob(t, readRepoFile(t, ".github/workflows/ci.yml"), "ci-gate"), "'security'") {
		t.Error("CI Gate must require the security job")
	}
}

// The release workflow once built with a Go version that had known
// vulnerabilities, after the Docker image had moved on (#999).
func TestEveryBuildUsesTheGoVersionInGoMod(t *testing.T) {
	version := regexp.MustCompile(`(?m)^go (\d+\.\d+\.\d+)$`).FindStringSubmatch(readRepoFile(t, "go.mod"))
	if version == nil {
		t.Fatal("go.mod must name an exact Go version")
	}
	setup := regexp.MustCompile(`(?m)^\s+go-version: (.*)$`)
	for _, name := range []string{"ci", "codeql", "docs", "release"} {
		file := ".github/workflows/" + name + ".yml"
		found := setup.FindAllStringSubmatch(readRepoFile(t, file), -1)
		if len(found) == 0 {
			t.Errorf("%s sets no go-version", file)
		}
		for _, m := range found {
			if m[1] != version[1] {
				t.Errorf("%s uses Go %s, go.mod %s", file, m[1], version[1])
			}
		}
	}
	for file, want := range map[string]string{
		"Dockerfile":               "FROM golang:" + version[1] + "-alpine",
		"third_party/dnssd/go.mod": "\ngo " + version[1] + "\n",
	} {
		if !strings.Contains(readRepoFile(t, file), want) {
			t.Errorf("%s must contain %q", file, want)
		}
	}
}

// modernc.org/sqlite is generated for one exact modernc.org/libc version. Its
// documentation warns against any other, but `go get -u` selects a newer one.
func TestLibcMatchesTheVersionSQLiteNeeds(t *testing.T) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.GoMod}}", "modernc.org/sqlite").Output()
	if err != nil {
		t.Fatal(err)
	}
	sqlite, err := os.ReadFile(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	libc := regexp.MustCompile(`modernc\.org/libc v\S+`)
	want, got := libc.FindString(string(sqlite)), libc.FindString(readRepoFile(t, "go.mod"))
	if want == "" || got != want {
		t.Errorf("go.mod selects %q, but SQLite needs %q", got, want)
	}
}

// On macOS the scanners skip Linux-only files unless the target is explicit.
func TestScannersTargetTheShippedPlatform(t *testing.T) {
	makefile := readRepoFile(t, "Makefile")
	for _, tool := range []string{"GOLANGCI_LINT", "GOSEC", "GOVULNCHECK"} {
		runs := regexp.MustCompile(`(?m)^\t.*\$\(`+tool+`\) (run|-fmt|\./).*$`).FindAllString(makefile, -1)
		if len(runs) == 0 {
			t.Errorf("no recipe runs $(%s)", tool)
		}
		for _, run := range runs {
			if !strings.Contains(run, "GOOS=$(GOOS) GOARCH=$(GOARCH) $("+tool+")") {
				t.Errorf("missing target platform: %s", strings.TrimSpace(run))
			}
		}
	}
}

// Commits stay fast enough to keep the hooks installed; the push runs the rest
// (#996).
func TestSlowHooksRunOnPush(t *testing.T) {
	config := readRepoFile(t, ".pre-commit-config.yaml")
	for _, want := range []string{"default_install_hook_types: [pre-commit, pre-push]\n", "default_stages: [pre-commit]\n"} {
		if !strings.Contains(config, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, id := range []string{"go-vet", "go-build", "golangci-lint", "security-check"} {
		_, hook, found := strings.Cut(config, "- id: "+id+"\n")
		if !found {
			t.Errorf("no %s hook", id)
			continue
		}
		hook, _, _ = strings.Cut(hook, "- id: ")
		if !strings.Contains(hook, "stages: [pre-push]\n") {
			t.Errorf("the %s hook must run on push", id)
		}
	}
	// These set stages in their own manifest, which overrides default_stages.
	for _, id := range []string{"trailing-whitespace", "end-of-file-fixer", "check-added-large-files"} {
		if !strings.Contains(config, "- id: "+id+"\n        stages: [pre-commit]\n") {
			t.Errorf("the %s hook must run on commit only", id)
		}
	}
	if !strings.Contains(readRepoFile(t, "Makefile"), "pre-commit run --all-files --hook-stage pre-push\n") {
		t.Error("make pre-commit-run must include the push hooks")
	}
}

// A timeout panic in a slow package must come from Go, which names the test
// that hung, and not from the job limit. make test-pkg promises the same limit
// as CI (#986).
func TestGoTestTimeoutIsExplicitAndShared(t *testing.T) {
	job := workflowJob(t, readRepoFile(t, ".github/workflows/ci.yml"), "test")
	step := regexp.MustCompile(`go test \./internal/\.\.\. \./cmd/\.\.\. .*-timeout (\d+)m`).FindStringSubmatch(job)
	limit := regexp.MustCompile(`(?m)^    timeout-minutes: (\d+)$`).FindStringSubmatch(job)
	local := regexp.MustCompile(`(?m)^GO_TEST_TIMEOUT := (\d+)m$`).FindStringSubmatch(readRepoFile(t, "Makefile"))
	if step == nil || limit == nil || local == nil {
		t.Fatalf("missing a timeout: CI step %v, CI job %v, Makefile %v", step, limit, local)
	}
	for file, want := range map[string]string{
		"Makefile":                           "./scripts/... -v -timeout $(GO_TEST_TIMEOUT)",
		"ansible/roles/build/tasks/main.yml": "go test ./... -v -timeout " + local[1] + "m",
	} {
		if !strings.Contains(readRepoFile(t, file), want) {
			t.Errorf("%s does not run the full suite with %q", file, want)
		}
	}
	if step[1] != local[1] {
		t.Errorf("CI allows %sm per package, the Makefile %sm", step[1], local[1])
	}
	stepMinutes, _ := strconv.Atoi(step[1])
	jobMinutes, _ := strconv.Atoi(limit[1])
	if stepMinutes >= jobMinutes {
		t.Errorf("test timeout %dm must be below the job's %dm", stepMinutes, jobMinutes)
	}
}

func TestCIOIDCIsIsolatedFromRepositoryCode(t *testing.T) {
	workflow := readRepoFile(t, ".github/workflows/ci.yml")
	if strings.Contains(workflowJob(t, workflow, "test"), "id-token") {
		t.Error("the job that runs repository code must not request id-token")
	}
	upload := workflowJob(t, workflow, "coverage-upload")
	if !strings.Contains(upload, "id-token: write") {
		t.Error("coverage-upload must hold the Codecov OIDC permission")
	}
	if regexp.MustCompile(`(?m)^\s+(- )?run:`).MatchString(upload) {
		t.Error("coverage-upload must not run shell steps")
	}
	if got := strings.Count(workflow, "codecov/codecov-action@"); got != strings.Count(upload, "codecov/codecov-action@") {
		t.Error("every Codecov upload must live in coverage-upload")
	}
}
