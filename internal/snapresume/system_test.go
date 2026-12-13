package snapresume

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunCommandRefusesUnlistedBinaries(t *testing.T) {
	if _, err := runCommand(context.Background(), "sh", "-c", "true"); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("runCommand(sh) = %v, want refusal", err)
	}
}

func TestRunCommandReportsFailureAsCommandError(t *testing.T) {
	// zfs is either absent (exec fails) or rejects the flag; both are a
	// *CommandError and nothing is changed.
	_, err := runCommand(context.Background(), "zfs", "--vault-test-invalid-flag")
	var ce *CommandError
	if !errors.As(err, &ce) || ce.Name != "zfs" {
		t.Fatalf("err = %v, want *CommandError", err)
	}
	if !strings.Contains(ce.Error(), "zfs --vault-test-invalid-flag") || errors.Unwrap(ce) == nil {
		t.Fatalf("CommandError text/unwrap = %q", ce.Error())
	}
}

func TestCommandErrorText(t *testing.T) {
	e := &CommandError{Name: "zfs", Args: []string{"destroy", "a@b"}, Err: errors.New("exit status 1")}
	if got := e.Error(); got != "zfs destroy a@b: exit status 1" {
		t.Fatalf("Error() = %q", got)
	}
	e.Stderr = "dataset is busy\n"
	if got := e.Error(); got != "zfs destroy a@b: exit status 1: dataset is busy" {
		t.Fatalf("Error() = %q", got)
	}
	if (&IneligibleError{Reason: "x"}).Error() != "snapshot-and-resume not possible: x" {
		t.Fatal("IneligibleError text")
	}
}

func TestLimitedBufferDropsOverflow(t *testing.T) {
	b := limitedBuffer{limit: 4}
	if n, _ := b.Write([]byte("abc")); n != 3 {
		t.Fatal("short write count")
	}
	if n, _ := b.Write([]byte("defg")); n != 4 {
		t.Fatal("overflow must report full length")
	}
	b.Write([]byte("h"))
	if b.String() != "abcd" {
		t.Fatalf("buffer = %q", b.String())
	}
}

func TestOSCommonFileCalls(t *testing.T) {
	dir := t.TempDir()
	var c osCommon
	p := filepath.Join(dir, "a", "b")
	if err := c.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
	if real, err := c.EvalSymlinks(p); err != nil || filepath.Base(real) != "b" {
		t.Fatalf("EvalSymlinks = %q, %v", real, err)
	}
	if err := c.Remove(p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("Remove left the directory")
	}
	if _, err := c.Run(context.Background(), "sh"); err == nil {
		t.Fatal("Run must refuse sh")
	}
}

func TestDefaultSystemOnThisPlatform(t *testing.T) {
	sys := DefaultSystem()
	dir := t.TempDir()
	if _, err := sys.Stat(dir); err != nil && !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Stat: %v", err)
	}
	if _, err := sys.FSMagic(dir); err != nil && !errors.Is(err, ErrUnsupported) {
		t.Fatalf("FSMagic: %v", err)
	}
	if _, err := sys.Getxattr(dir, "user.vault-test-absent"); err == nil {
		t.Fatal("Getxattr of an absent attribute must fail")
	}
	if _, err := sys.Stat(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("Stat of a missing path must fail")
	}
	if _, err := sys.FSMagic(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("FSMagic of a missing path must fail")
	}
	mounts, err := sys.MountInfo()
	if err != nil && !errors.Is(err, ErrUnsupported) {
		t.Fatalf("MountInfo: %v", err)
	}
	if err == nil && len(mounts) == 0 {
		t.Fatal("MountInfo returned no mounts on Linux")
	}
}
