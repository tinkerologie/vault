package testutil_test

import (
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/testutil"
)

type recordingTB struct {
	testing.TB
	helperCalls int
	fatals      []string
}

func (r *recordingTB) Helper() { r.helperCalls++ }
func (r *recordingTB) Fatalf(format string, args ...any) {
	r.fatals = append(r.fatals, fmt.Sprintf(format, args...))
}

func TestEventuallyImmediateAndDefaultTimeout(t *testing.T) {
	t.Parallel()
	tb := &recordingTB{TB: t}
	testutil.Eventually(tb, func() bool { return true }, 0)
	if tb.helperCalls == 0 {
		t.Fatal("Eventually must call t.Helper()")
	}
	if len(tb.fatals) != 0 {
		t.Fatalf("unexpected fatals: %v", tb.fatals)
	}
}

func TestEventuallySucceedsAfterPolling(t *testing.T) {
	t.Parallel()
	tb := &recordingTB{TB: t}
	var checks atomic.Int32
	testutil.Eventually(tb, func() bool {
		return checks.Add(1) >= 3
	}, time.Second)
	if len(tb.fatals) != 0 {
		t.Fatalf("unexpected fatals: %v", tb.fatals)
	}
	if got := checks.Load(); got < 3 {
		t.Fatalf("checks = %d, want >= 3", got)
	}
}

func TestEventuallyFailsOnTimeout(t *testing.T) {
	t.Parallel()
	tb := &recordingTB{TB: t}
	timeout := 15 * time.Millisecond
	testutil.Eventually(tb, func() bool { return false }, timeout)
	if tb.helperCalls == 0 {
		t.Fatal("Eventually must call t.Helper()")
	}
	if len(tb.fatals) != 1 || !strings.Contains(tb.fatals[0], timeout.String()) {
		t.Fatalf("fatals = %v, want one timeout message naming %s", tb.fatals, timeout)
	}
}

func TestNotImportedByProductionCode(t *testing.T) {
	t.Parallel()
	repoRoot := filepath.Join("..", "..")
	fset := token.NewFileSet()
	const forbidden = "github.com/tinkerologie/vault/internal/testutil"
	for _, dir := range []string{"cmd", "internal"} {
		root := filepath.Join(repoRoot, dir)
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testutil" || strings.HasSuffix(d.Name(), "test") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			file, parseErr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if parseErr != nil {
				return parseErr
			}
			for _, imp := range file.Imports {
				unquoted, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					continue
				}
				if unquoted == forbidden {
					t.Errorf("non-test file %s must not import %s", path, forbidden)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
}
