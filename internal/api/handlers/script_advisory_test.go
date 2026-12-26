package handlers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

func TestScriptAdvisories(t *testing.T) {
	dir := t.TempDir()
	good, plain := filepath.Join(dir, "good.sh"), filepath.Join(dir, "plain.sh")
	if err := os.WriteFile(good, []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // a script must be executable
		t.Fatal(err)
	}
	if err := os.WriteFile(plain, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := scriptAdvisories(db.Job{PreScript: good}); len(got) != 0 {
		t.Errorf("usable script: %+v", got)
	}
	got := scriptAdvisories(db.Job{PreScript: filepath.Join(dir, "missing.sh"), PostScript: plain})
	if len(got) != 2 {
		t.Fatalf("advisories = %+v, want 2", got)
	}
	for n, want := range []string{"script not found", "not executable"} {
		if got[n].Code != advisoryScriptUnusable || !strings.Contains(got[n].Message, want) {
			t.Errorf("advisory %d = %+v, want %q", n, got[n], want)
		}
	}
}
