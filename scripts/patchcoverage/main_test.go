package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestChangedLinesReadsAddedLinesOnly(t *testing.T) {
	diff := `diff --git a/internal/a.go b/internal/a.go
--- a/internal/a.go
+++ b/internal/a.go
@@ -3 +3,2 @@ func a() {
-old
+++ not a header
+new
@@ -9,2 +10,0 @@
-gone
-gone
diff --git a/internal/gone.go b/internal/gone.go
--- a/internal/gone.go
+++ /dev/null
@@ -1 +0,0 @@
-package gone
`
	got, err := changedLines(strings.NewReader(diff))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]int{"internal/a.go": {3, 4}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("changedLines = %v, want %v", got, want)
	}
}

// With -coverpkg each test binary reports every block, so one block occurs many
// times. It is covered when any of them ran it.
func TestGoProfileMergesRepeatedBlocks(t *testing.T) {
	profile := `mode: atomic
github.com/tinkerologie/vault/internal/a.go:3.1,4.10 2 0
github.com/tinkerologie/vault/internal/a.go:3.1,4.10 2 5
github.com/tinkerologie/vault/internal/a.go:4.10,6.3 1 0
`
	got, err := goProfile(strings.NewReader(profile))
	if err != nil {
		t.Fatal(err)
	}
	// Line 4 holds the end of a covered block and the start of an uncovered one.
	want := map[string]map[int]bool{"internal/a.go": {3: true, 4: false, 5: false, 6: false}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("goProfile = %v, want %v", got, want)
	}
}

func TestLCOVCountsAPartlyTakenBranchAsUncovered(t *testing.T) {
	lcov := `TN:
SF:src/lib/a.js
DA:1,4
DA:2,0
DA:3,1
BRDA:1,0,0,2
BRDA:3,1,0,1
BRDA:3,1,1,0
end_of_record
`
	got, err := lcovReport(strings.NewReader(lcov))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[int]bool{"web/src/lib/a.js": {1: true, 2: false, 3: false}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("lcovReport = %v, want %v", got, want)
	}
}

func TestMalformedReportsAreErrors(t *testing.T) {
	if _, err := goProfile(strings.NewReader("mode: atomic\nnonsense\n")); err == nil {
		t.Error("goProfile accepted a malformed line")
	}
	if _, err := lcovReport(strings.NewReader("SF:src/a.js\nDA:x,1\n")); err == nil {
		t.Error("lcovReport accepted a malformed line")
	}
	if _, err := changedLines(strings.NewReader("+++ b/a.go\n@@ nonsense @@\n")); err == nil {
		t.Error("changedLines accepted a malformed hunk")
	}
}

func TestEvaluateSkipsLinesWithoutCode(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "internal"), 0o755); err != nil {
		t.Fatal(err)
	}
	source := "run()\n\n// note\n}\nfail()\n"
	if err := os.WriteFile(filepath.Join(root, "internal/a.go"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	changed := map[string][]int{
		"internal/a.go":          {1, 2, 3, 4, 5, 6},
		"internal/a_test.go":     {1},
		"internal/linux_only.go": {1},
	}
	covered := map[string]map[int]bool{"internal/a.go": {1: true, 2: false, 3: false, 4: false, 5: false}}

	got, err := evaluate(root, changed, covered)
	if err != nil {
		t.Fatal(err)
	}
	want := result{
		hit: 1, total: 2,
		missed:     map[string][]int{"internal/a.go": {5}},
		unmeasured: []string{"internal/linux_only.go"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("evaluate = %+v, want %+v", got, want)
	}
	var out strings.Builder
	got.print(&out, 50)
	if !strings.HasSuffix(out.String(), "target 50%: pass (1 changed files not measured)\n") {
		t.Errorf("a pass must say that files were left out:\n%s", out.String())
	}
	if got.passes(51) || !got.passes(50) {
		t.Error("50% must pass a 50% target and fail a 51% target")
	}
	if !(result{}).passes(90) {
		t.Error("a change without measured lines must pass")
	}
}

func TestPatchTargetComesFromTheCodecovConfig(t *testing.T) {
	config, err := os.ReadFile("../../codecov.yml")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := patchTarget(config); err != nil || got != 90 {
		t.Errorf("patchTarget = %v, %v; want 90", got, err)
	}
	if _, err := patchTarget([]byte("coverage: {}")); err == nil {
		t.Error("patchTarget accepted a config without a patch target")
	}
}

func TestFormatLinesJoinsRanges(t *testing.T) {
	if got := formatLines([]int{1, 2, 3, 7, 9, 10}); got != "1-3, 7, 9-10" {
		t.Errorf("formatLines = %q", got)
	}
}

// Committed, uncommitted and untracked changes all count.
func TestRunComparesTheWorkingTreeWithTheMergeBase(t *testing.T) {
	t.Chdir(t.TempDir())
	write := func(name, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		t.Helper()
		args = append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	write("codecov.yml", "coverage:\n  status:\n    patch:\n      default:\n        target: 60%\n")
	write("internal/a.go", "one()\n")
	write("internal/near.go", "a()\nkept()\nb()\n")
	git("init", "-q", "-b", "main")
	// Joins nearby hunks, which would count the unchanged line between them.
	git("config", "diff.interHunkContext", "3")
	git("add", ".")
	git("commit", "-qm", "base")
	git("checkout", "-qb", "work")
	write("internal/a.go", "one()\ntwo()\n")
	git("commit", "-qam", "change")
	write("internal/a.go", "one()\ntwo()\nthree()\n")
	write("internal/near.go", "a2()\nkept()\nb2()\n")
	write("internal/new.go", "four()\n")
	write("c.out", "mode: atomic\n"+
		modulePrefix+"internal/a.go:1.1,2.6 2 1\n"+
		modulePrefix+"internal/a.go:3.1,3.8 1 0\n"+
		modulePrefix+"internal/near.go:1.1,1.5 1 1\n"+
		modulePrefix+"internal/near.go:2.1,2.7 1 0\n"+
		modulePrefix+"internal/near.go:3.1,3.5 1 1\n"+
		modulePrefix+"internal/new.go:1.1,1.7 1 1\n")
	write("lcov.info", "")

	var out strings.Builder
	ok, err := run(&out, "main", "c.out", "lcov.info")
	if err != nil {
		t.Fatal(err)
	}
	want := "not covered: internal/a.go:3\npatch coverage: 80.00% (4 of 5 changed lines), target 60%: pass\n"
	if !ok || out.String() != want {
		t.Errorf("run = %v\n%s\nwant\n%s", ok, out.String(), want)
	}
}
