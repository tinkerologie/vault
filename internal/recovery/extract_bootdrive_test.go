package recovery

import (
	"context"
	"runtime"
	"strings"
	"testing"
)

// skipOffUnraidPaths skips on Windows. /boot (the live Unraid boot drive) and
// /proc, /sys and /dev are paths of the Linux host; on Windows "/" names a
// drive root such as C:\, where neither rule applies, so these tests would
// reach item extraction instead of a refusal.
func skipOffUnraidPaths(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the boot drive and kernel pseudo-filesystems are Linux host paths")
	}
}

// TestExtractRefusesEachItemFolderOnTheBootDrive is review finding 2: --to /
// passes the destination check, but an item named "boot" would land in
// /boot itself, so each item's folder is checked too.
func TestExtractRefusesEachItemFolderOnTheBootDrive(t *testing.T) {
	skipOffUnraidPaths(t)
	s := &Session{}
	p := Point{StoragePath: "p", Items: []Item{{Name: "boot", Type: "folder"}}}
	rep, err := s.Extract(context.Background(), p, ExtractOptions{Dest: "/"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Items) != 1 || !strings.Contains(rep.Items[0].Error, "live boot drive") {
		t.Fatalf("item boot under / = %+v, want a boot-drive refusal", rep.Items)
	}
}

// TestExtractRefusesPseudoFilesystems is review finding 6: /proc (whose
// magic links lead into other mount namespaces), /sys and /dev are never a
// recovery destination.
func TestExtractRefusesPseudoFilesystems(t *testing.T) {
	skipOffUnraidPaths(t)
	s := &Session{}
	for _, dest := range []string{"/proc/1/root/flash/config", "/proc", "/sys/kernel/x", "/dev/shm/x", "/mnt/../proc/self/cwd"} {
		_, err := s.Extract(context.Background(), Point{}, ExtractOptions{Dest: dest})
		if err == nil || !strings.Contains(err.Error(), "system folder") {
			t.Errorf("--to %s = %v, want a system-folder refusal", dest, err)
		}
	}
}
