package db

import (
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// modernc.org/sqlite is generated for one exact modernc.org/libc version. Its
// documentation warns against any other, but `go get -u` selects a newer one.
// The check lives here because building this package already fetched both
// modules, so it also works offline.
func TestLibcMatchesTheVersionSQLiteNeeds(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("needs the go command")
	}
	out, err := exec.Command("go", "list", "-m", "-f", "{{.GoMod}}", "modernc.org/sqlite").Output()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			t.Fatalf("go list: %v: %s", err, exit.Stderr)
		}
		t.Fatal(err)
	}
	libcIn := func(file string) string {
		t.Helper()
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return regexp.MustCompile(`modernc\.org/libc v\S+`).FindString(string(data))
	}
	want, got := libcIn(strings.TrimSpace(string(out))), libcIn("../../go.mod")
	if want == "" || got != want {
		t.Errorf("go.mod selects %q, but SQLite needs %q", got, want)
	}
}
