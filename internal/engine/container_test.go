package engine

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	imagetypes "github.com/moby/moby/api/types/image"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/vault/internal/dedup"
)

func TestTarDirectory(t *testing.T) {
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "file1.txt"), []byte("hello"), 0644)
	os.MkdirAll(filepath.Join(src, "subdir"), 0755)
	os.WriteFile(filepath.Join(src, "subdir", "file2.txt"), []byte("world"), 0644)

	dst := filepath.Join(t.TempDir(), "test.tar.gz")
	if err := tarDirectory(context.Background(), src, dst, nil, CompressionGzip); err != nil {
		t.Fatalf("tarDirectory() error = %v", err)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatalf("tar file not created: %v", err)
	}
	if info.Size() == 0 {
		t.Error("tar file is empty")
	}
}

func TestTarAndUntarRoundtrip(t *testing.T) {
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "data.txt"), []byte("vault backup"), 0644)

	tarPath := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := tarDirectory(context.Background(), src, tarPath, nil, CompressionGzip); err != nil {
		t.Fatalf("tarDirectory() error = %v", err)
	}

	restored := t.TempDir()
	if err := untarDirectory(context.Background(), tarPath, restored); err != nil {
		t.Fatalf("untarDirectory() error = %v", err)
	}

	data, err := os.ReadFile(filepath.Join(restored, "data.txt"))
	if err != nil {
		t.Fatalf("restored file not found: %v", err)
	}
	if string(data) != "vault backup" {
		t.Errorf("data = %q, want %q", string(data), "vault backup")
	}
}

func TestUntarDirectoryRejectsTraversal(t *testing.T) {
	t.Parallel()

	archivePath := filepath.Join(t.TempDir(), "bad.tar.gz")
	file, err := os.Create(archivePath)
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	defer file.Close()

	gzw := gzip.NewWriter(file)
	tw := tar.NewWriter(gzw)
	if err := tw.WriteHeader(&tar.Header{Name: "../evil.txt", Mode: 0o644, Size: int64(len("oops"))}); err != nil {
		t.Fatalf("WriteHeader() error = %v", err)
	}
	if _, err := io.WriteString(tw, "oops"); err != nil {
		t.Fatalf("WriteString() error = %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close error = %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("gzip close error = %v", err)
	}

	if err := untarDirectory(context.Background(), archivePath, t.TempDir()); err == nil {
		t.Fatal("untarDirectory() should reject traversal archive entries")
	}
}

// shouldSkipVolume reports (skip bool, reason string, overridable bool) for an
// Unraid bind mount or named volume source, using default appdata prefixes and
// appdata-only filtering.
func shouldSkipVolume(source string) (bool, string, bool) {
	return shouldSkipVolumeFiltered(source, "", true, appdataPrefixes)
}

func TestShouldSkipVolume(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		source          string
		wantSkip        bool
		wantReason      string
		wantOverridable bool
	}{
		// Appdata — always backed up.
		{"appdata cache", "/mnt/cache/appdata/plex", false, "", false},
		{"appdata user share", "/mnt/user/appdata/radarr", false, "", false},
		{"boot config", "/boot/config/plugins/vault", false, "", false},

		// Shared data — skipped by default, but user-overridable (issue #307).
		{"media movies", "/mnt/user/media/movies", true, "shared data volume (/mnt/user/media)", true},
		{"media tv", "/mnt/user/media/tv", true, "shared data volume (/mnt/user/media)", true},
		{"downloads", "/mnt/user/downloads/complete", true, "shared data volume (/mnt/user/downloads)", true},
		{"isos", "/mnt/user/isos", true, "shared data volume (/mnt/user/isos)", true},
		{"domains", "/mnt/user/domains/win10", true, "shared data volume (/mnt/user/domains)", true},
		{"backups", "/mnt/user/backups/vault", true, "shared data volume (/mnt/user/backups)", true},
		{"remotes", "/mnt/remotes/nas", true, "shared data volume (/mnt/remotes)", true},

		// Direct disk access — skipped, non-overridable.
		{"disk1", "/mnt/disk1/share", true, "direct disk volume", false},
		{"disk12", "/mnt/disk12/data", true, "direct disk volume", false},

		// Unassigned Devices (/mnt/disks/, plural) — non-appdata by default unless configured.
		{"unassigned devices appdata default", "/mnt/disks/SSD-Device/appdata/Jellyfin", true, "non-appdata path", true},
		{"unassigned devices share", "/mnt/disks/SSD-Device/data", true, "non-appdata path", true},

		// Root / and /mnt — skipped, non-overridable.
		{"root slash", "/", true, "root / mount", false},
		{"root mnt", "/mnt", true, "root /mnt mount", false},

		// Device and virtual filesystem paths — skipped, non-overridable.
		{"dev rtc", "/dev/rtc", true, "device/virtual path (/dev)", false},
		{"dev dri", "/dev/dri", true, "device/virtual path (/dev)", false},
		{"proc", "/proc/self/fd", true, "device/virtual path (/proc)", false},
		{"sys", "/sys/class/net", true, "device/virtual path (/sys)", false},
		{"run", "/run/udev", true, "device/virtual path (/run)", false},

		// Named volumes — included by default.
		{"named volume default", "/var/lib/docker/volumes/foo/_data", false, "", false},

		// Other system paths — non-appdata paths soft-skipped by default (issue #317).
		{"tmp", "/tmp/something", true, "non-appdata path", true},
		{"custom", "/opt/myapp/config", true, "non-appdata path", true},

		// Host system files — outside the backup locations, skipped and
		// non-overridable so they can never fail the run (issue #742).
		{"etc localtime", "/etc/localtime", true, systemPathSkipReason, false},
		{"etc timezone", "/etc/timezone", true, systemPathSkipReason, false},
		{"docker socket", "/var/run/docker.sock", true, systemPathSkipReason, false},
		{"usr share", "/usr/share/zoneinfo", true, systemPathSkipReason, false},
		{"docker image store", "/var/lib/docker/image", true, systemPathSkipReason, false},
		{"var log", "/var/log/nginx", true, systemPathSkipReason, false},
		{"usr local", "/usr/local/emhttp", true, systemPathSkipReason, false},
		{"var ancestor", "/var", true, systemPathSkipReason, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gotSkip, gotReason, gotOverridable := shouldSkipVolume(tt.source)
			if gotSkip != tt.wantSkip {
				t.Errorf("shouldSkipVolume(%q) skip = %v, want %v", tt.source, gotSkip, tt.wantSkip)
			}
			if gotReason != tt.wantReason {
				t.Errorf("shouldSkipVolume(%q) reason = %q, want %q", tt.source, gotReason, tt.wantReason)
			}
			if gotOverridable != tt.wantOverridable {
				t.Errorf("shouldSkipVolume(%q) overridable = %v, want %v", tt.source, gotOverridable, tt.wantOverridable)
			}
		})
	}
}

func TestShouldSkipVolume_CustomAppdataPath(t *testing.T) {
	t.Parallel()

	prefixes := effectiveAppdataPrefixes("/mnt/disks/SSD-Device/appdata")
	// Custom path should be included.
	gotSkip, gotReason, gotOverridable := shouldSkipVolumeFiltered("/mnt/disks/SSD-Device/appdata/Jellyfin", "", true, prefixes)
	if gotSkip || gotReason != "" || gotOverridable {
		t.Errorf("expected custom appdata path to be included, got skip=%v, reason=%q, overridable=%v", gotSkip, gotReason, gotOverridable)
	}

	// Non-appdata path under /mnt/disks is still soft-skipped.
	gotSkip, gotReason, gotOverridable = shouldSkipVolumeFiltered("/mnt/disks/SSD-Device/data", "", true, prefixes)
	if !gotSkip || gotReason != "non-appdata path" || !gotOverridable {
		t.Errorf("expected non-appdata path to be soft-skipped, got skip=%v, reason=%q, overridable=%v", gotSkip, gotReason, gotOverridable)
	}
}

func TestShouldSkipVolume_Legacy(t *testing.T) {
	t.Parallel()

	// In legacy mode (appdataOnly = false), non-appdata paths outside skipPrefixes are included.
	gotSkip, gotReason, gotOverridable := shouldSkipVolumeFiltered("/tmp/something", "", false, appdataPrefixes)
	if gotSkip || gotReason != "" || gotOverridable {
		t.Errorf("expected /tmp/something to be included in legacy mode, got skip=%v, reason=%q, overridable=%v", gotSkip, gotReason, gotOverridable)
	}

	// Host system files stay skipped in legacy mode: the backup may not read
	// them, so including them would fail the whole container (issue #742).
	gotSkip, gotReason, gotOverridable = shouldSkipVolumeFiltered("/etc/timezone", "bind", false, appdataPrefixes)
	if !gotSkip || gotReason != systemPathSkipReason || gotOverridable {
		t.Errorf("expected /etc/timezone to be skipped non-overridably in legacy mode, got skip=%v, reason=%q, overridable=%v", gotSkip, gotReason, gotOverridable)
	}

	// Shared data paths are still soft-skipped in legacy mode.
	gotSkip, gotReason, gotOverridable = shouldSkipVolumeFiltered("/mnt/user/media/movies", "", false, appdataPrefixes)
	if !gotSkip || !gotOverridable {
		t.Errorf("expected shared data to be skipped in legacy mode, got skip=%v, overridable=%v", gotSkip, gotOverridable)
	}
}

func TestShouldSkipVolume_NamedVolume(t *testing.T) {
	t.Parallel()

	// A named volume stays included even when its driver keeps the data
	// under a protected tree: the system-path skip runs after this check.
	gotSkip, gotReason, gotOverridable := shouldSkipVolumeFiltered("/var/lib/docker/plugins/abc/propagated-mount/vol", "volume", true, appdataPrefixes)
	if gotSkip || gotReason != "" || gotOverridable {
		t.Errorf("expected plugin-backed named volume to be included, got skip=%v, reason=%q, overridable=%v", gotSkip, gotReason, gotOverridable)
	}

	// Type "volume" is included by default even if path is not under appdata
	gotSkip, gotReason, gotOverridable = shouldSkipVolumeFiltered("/var/custom/storage", "volume", true, appdataPrefixes)
	if gotSkip || gotReason != "" || gotOverridable {
		t.Errorf("expected named volume to be included, got skip=%v, reason=%q, overridable=%v", gotSkip, gotReason, gotOverridable)
	}
}

func TestTarFileAndUntarFileRoundtrip(t *testing.T) {
	t.Parallel()

	// Create a source file to archive.
	srcDir := t.TempDir()
	srcFile := filepath.Join(srcDir, "hook_file")
	content := []byte("tailscale container hook content")
	if err := os.WriteFile(srcFile, content, 0644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	// Archive the single file.
	tarPath := filepath.Join(t.TempDir(), "volume.tar.gz")
	if err := tarFile(context.Background(), srcFile, tarPath, CompressionGzip); err != nil {
		t.Fatalf("tarFile() error = %v", err)
	}

	info, err := os.Stat(tarPath)
	if err != nil {
		t.Fatalf("tar file not created: %v", err)
	}
	if info.Size() == 0 {
		t.Error("tar file is empty")
	}

	// Verify the archive contains exactly one file with the correct name.
	f, err := os.Open(tarPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip.NewReader() error = %v", err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	header, err := tr.Next()
	if err != nil {
		t.Fatalf("tar.Next() error = %v", err)
	}
	if header.Name != "hook_file" {
		t.Errorf("tar entry name = %q, want %q", header.Name, "hook_file")
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Error("expected exactly one entry in tar archive")
	}

	// Restore the file.
	restorePath := filepath.Join(t.TempDir(), "restored_hook")
	if err := untarFile(context.Background(), tarPath, restorePath); err != nil {
		t.Fatalf("untarFile() error = %v", err)
	}

	restored, err := os.ReadFile(restorePath)
	if err != nil {
		t.Fatalf("restored file not found: %v", err)
	}
	if string(restored) != string(content) {
		t.Errorf("restored content = %q, want %q", string(restored), string(content))
	}
}

func TestShouldExcludePath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		relPath    string
		exclusions []string
		want       bool
	}{
		// Prefix matching.
		{"exact dir match", "Cache", []string{"Cache"}, true},
		{"nested under excluded dir", "Cache/Transcode/file.mp4", []string{"Cache"}, true},
		{"no match", "config/settings.xml", []string{"Cache"}, false},
		{"empty exclusions", "anything", nil, false},
		{"empty exclusions slice", "anything", []string{}, false},

		// Leading slash normalization.
		{"exclusion with leading slash", "Cache/foo", []string{"/Cache"}, true},
		{"exclusion without leading slash", "Cache/foo", []string{"Cache"}, true},

		// Glob matching.
		{"glob star-dot-log matches file", "app.log", []string{"*.log"}, true},
		{"glob star-dot-log matches nested", "subdir/debug.log", []string{"*.log"}, true},
		{"glob no match", "app.txt", []string{"*.log"}, false},
		{"glob question mark", "file1.tmp", []string{"file?.tmp"}, true},

		// Mixed prefix and glob.
		{"prefix and glob combined", "logs/app.log", []string{"Cache", "*.log"}, true},
		{"prefix match in mixed", "Cache/data", []string{"Cache", "*.log"}, true},
		{"no match in mixed", "config/app.conf", []string{"Cache", "*.log"}, false},

		// Edge cases.
		{"root path dot", ".", []string{"Cache"}, false},
		{"empty relpath", "", []string{"Cache"}, false},
		{"trailing slash on exclusion", "Cache/foo", []string{"Cache/"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := shouldExcludePath(tt.relPath, tt.exclusions)
			if got != tt.want {
				t.Errorf("shouldExcludePath(%q, %v) = %v, want %v", tt.relPath, tt.exclusions, got, tt.want)
			}
		})
	}
}

func TestTarFilePreservesPermissions(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	srcFile := filepath.Join(srcDir, "executable")
	if err := os.WriteFile(srcFile, []byte("#!/bin/sh"), 0755); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	tarPath := filepath.Join(t.TempDir(), "exec.tar.gz")
	if err := tarFile(context.Background(), srcFile, tarPath, CompressionGzip); err != nil {
		t.Fatalf("tarFile() error = %v", err)
	}

	restorePath := filepath.Join(t.TempDir(), "restored_exec")
	if err := untarFile(context.Background(), tarPath, restorePath); err != nil {
		t.Fatalf("untarFile() error = %v", err)
	}

	info, err := os.Stat(restorePath)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if info.Mode().Perm()&0111 == 0 {
		t.Errorf("expected executable permission bits, got %v", info.Mode().Perm())
	}
}

func TestMapExclusionsToVolume(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		exclusions       []string
		mountDestination string
		want             []string
	}{
		{
			"matching prefix stripped",
			[]string{"/config/Cache", "/config/Logs"},
			"/config",
			[]string{"Cache", "Logs"},
		},
		{
			"non-matching prefix dropped",
			[]string{"/data/stuff"},
			"/config",
			nil,
		},
		{
			"glob patterns pass through",
			[]string{"*.log", "/config/Cache"},
			"/config",
			[]string{"*.log", "Cache"},
		},
		{
			"mixed match and non-match",
			[]string{"/config/Cache", "/data/stuff", "*.tmp"},
			"/config",
			[]string{"Cache", "*.tmp"},
		},
		{
			"empty exclusions",
			nil,
			"/config",
			nil,
		},
		{
			"root mount",
			[]string{"/config/Cache"},
			"/",
			[]string{"config/Cache"},
		},
		{
			"exact mount match excluded",
			[]string{"/config"},
			"/config",
			[]string{"."},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := mapExclusionsToVolume(tt.exclusions, tt.mountDestination)
			if len(got) != len(tt.want) {
				t.Fatalf("mapExclusionsToVolume() = %v (len %d), want %v (len %d)", got, len(got), tt.want, len(tt.want))
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("mapExclusionsToVolume()[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestTarDirectoryWithExclusions(t *testing.T) {
	t.Parallel()

	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "keep.txt"), []byte("keep"), 0644)
	os.MkdirAll(filepath.Join(src, "Cache"), 0755)
	os.WriteFile(filepath.Join(src, "Cache", "temp.dat"), []byte("temp"), 0644)
	os.MkdirAll(filepath.Join(src, "logs"), 0755)
	os.WriteFile(filepath.Join(src, "logs", "app.log"), []byte("log"), 0644)
	os.WriteFile(filepath.Join(src, "debug.log"), []byte("debug"), 0644)

	dst := filepath.Join(t.TempDir(), "test.tar.gz")
	if err := tarDirectory(context.Background(), src, dst, []string{"Cache", "*.log"}, CompressionGzip); err != nil {
		t.Fatalf("tarDirectory() error = %v", err)
	}

	names := tarEntryNames(t, dst)

	if !containsEntry(names, "keep.txt") {
		t.Error("expected keep.txt in archive")
	}
	if !containsEntry(names, "logs") {
		t.Error("expected logs/ directory in archive")
	}
	for _, name := range names {
		if strings.HasPrefix(name, "Cache") {
			t.Errorf("unexpected Cache entry in archive: %s", name)
		}
	}
	for _, name := range names {
		if strings.HasSuffix(name, ".log") {
			t.Errorf("unexpected .log file in archive: %s", name)
		}
	}
}

func TestTarDirectoryNilExclusions(t *testing.T) {
	t.Parallel()

	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "file.txt"), []byte("data"), 0644)

	dst := filepath.Join(t.TempDir(), "test.tar.gz")
	if err := tarDirectory(context.Background(), src, dst, nil, CompressionGzip); err != nil {
		t.Fatalf("tarDirectory() with nil exclusions error = %v", err)
	}

	names := tarEntryNames(t, dst)
	if !containsEntry(names, "file.txt") {
		t.Error("expected file.txt in archive with nil exclusions")
	}
}

func tarEntryNames(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip.NewReader() error = %v", err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	var names []string
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next() error = %v", err)
		}
		names = append(names, header.Name)
	}
	return names
}

func containsEntry(names []string, target string) bool {
	for _, n := range names {
		if n == target || strings.TrimSuffix(n, "/") == target {
			return true
		}
	}
	return false
}

// TestShouldExcludeMount covers the exclusion semantics for bind mounts
// (issue #70). The original report identified six pattern variants that all
// failed silently when applied to /var/run/docker.sock; the follow-up report
// identified that directory mounts (e.g. recursive `/` -> `/rootfs`) were
// also not honoured. This table exercises each form for both single-file
// and directory destinations.
func TestShouldExcludeMount(t *testing.T) {
	tests := []struct {
		name        string
		exclusions  []string
		destination string
		want        bool
	}{
		{"no exclusions", nil, "/var/run/docker.sock", false},
		{"empty destination", []string{"/var/run/docker.sock"}, "", false},
		{"exact absolute path", []string{"/var/run/docker.sock"}, "/var/run/docker.sock", true},
		{"absolute path + glob", []string{"/var/run/*"}, "/var/run/docker.sock", true},
		{"absolute directory path", []string{"/var/run"}, "/var/run/docker.sock", true},
		{"basename only", []string{"docker.sock"}, "/var/run/docker.sock", true},
		{"pure wildcard glob", []string{"*docker.sock*"}, "/var/run/docker.sock", true},
		{"basename glob", []string{"*.sock"}, "/var/run/docker.sock", true},
		{"non-matching pattern", []string{"/etc/passwd"}, "/var/run/docker.sock", false},
		{"non-matching glob", []string{"*.log"}, "/var/run/docker.sock", false},
		{"empty pattern entries skipped", []string{"", "/var/run/docker.sock"}, "/var/run/docker.sock", true},
		{"trailing slash on parent", []string{"/var/run/"}, "/var/run/docker.sock", true},
		{"sibling not excluded by parent prefix string", []string{"/var/runtime"}, "/var/run/docker.sock", false},
		// Directory-mount cases (issue #70 follow-up): containers like
		// Telegraf bind-mount `/` -> `/rootfs` and the user expects an
		// exclusion of `/rootfs` to skip the whole volume.
		{"directory mount exact match", []string{"/rootfs"}, "/rootfs", true},
		{"directory mount with trailing slash", []string{"/rootfs/"}, "/rootfs", true},
		{"directory mount basename", []string{"rootfs"}, "/rootfs", true},
		{"directory mount glob", []string{"/rootfs*"}, "/rootfs", true},
		{"unrelated directory not excluded", []string{"/rootfs"}, "/config", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := shouldExcludeMount(tt.exclusions, tt.destination)
			if got != tt.want {
				t.Errorf("shouldExcludeMount(%v, %q) = %v, want %v",
					tt.exclusions, tt.destination, got, tt.want)
			}
		})
	}
}

// mockDockerClient is a stub dockerClient that returns canned responses for
// the methods exercised by BackupChunked tests. Methods not invoked by the
// test return zero values + a sentinel error so accidental call sites fail
// loudly. To extend the mock for restore-side coverage, supply a real
// ImagePull / ContainerCreate / ContainerStart implementation in the
// respective fields below.
type mockDockerClient struct {
	inspectResp client.ContainerInspectResult
	inspectErr  error
	imageResp   client.ImageInspectResult

	stopCalled  bool
	startCalled bool
	stopErr     error
	// imageSaveErr makes ImageSave fail; when nil ImageSave succeeds with a
	// synthetic tar body so tests can drive the full classic Backup pipeline
	// (the milestone-pinning test) without a real daemon.
	imageSaveErr error
	// createOK opts a test into a successful ContainerCreate so the restore
	// path can be driven past the recreate step. Off by default: every other
	// test wants an unexpected create call to be loud.
	createOK bool
}

func (m *mockDockerClient) ContainerInspect(ctx context.Context, _ string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	return m.inspectResp, m.inspectErr
}
func (m *mockDockerClient) ImageInspect(ctx context.Context, _ string, _ ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	return m.imageResp, nil
}

// Exec: the database-dump path. Unused unless a test opts a container into
// dumping, so these return a sentinel error to make an unexpected call obvious.
func (m *mockDockerClient) ExecCreate(context.Context, string, client.ExecCreateOptions) (client.ExecCreateResult, error) {
	return client.ExecCreateResult{}, errors.New("mockDockerClient: exec not implemented")
}
func (m *mockDockerClient) ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error) {
	return client.ExecAttachResult{}, errors.New("mockDockerClient: exec not implemented")
}
func (m *mockDockerClient) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	return client.ExecInspectResult{}, errors.New("mockDockerClient: exec not implemented")
}

// The remaining methods are unreachable for BackupChunked; they return
// canned zero-value + sentinel errors so any unexpected call surfaces in
// the test output.
func (m *mockDockerClient) ContainerList(ctx context.Context, _ client.ContainerListOptions) (client.ContainerListResult, error) {
	return client.ContainerListResult{}, errors.New("mockDockerClient: ContainerList not implemented")
}
func (m *mockDockerClient) ContainerCreate(ctx context.Context, _ client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	if m.createOK {
		return client.ContainerCreateResult{ID: "created-id"}, nil
	}
	return client.ContainerCreateResult{}, errors.New("mockDockerClient: ContainerCreate not implemented")
}
func (m *mockDockerClient) ContainerStatPath(context.Context, string, client.ContainerStatPathOptions) (client.ContainerStatPathResult, error) {
	return client.ContainerStatPathResult{}, errors.New("mockDockerClient: ContainerStatPath not implemented")
}
func (m *mockDockerClient) CopyToContainer(context.Context, string, client.CopyToContainerOptions) (client.CopyToContainerResult, error) {
	return client.CopyToContainerResult{}, errors.New("mockDockerClient: CopyToContainer not implemented")
}
func (m *mockDockerClient) ContainerStart(ctx context.Context, _ string, _ client.ContainerStartOptions) (client.ContainerStartResult, error) {
	m.startCalled = true
	return client.ContainerStartResult{}, nil
}
func (m *mockDockerClient) ContainerStop(ctx context.Context, _ string, _ client.ContainerStopOptions) (client.ContainerStopResult, error) {
	m.stopCalled = true
	return client.ContainerStopResult{}, m.stopErr
}
func (m *mockDockerClient) ContainerRemove(ctx context.Context, _ string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	return client.ContainerRemoveResult{}, errors.New("mockDockerClient: ContainerRemove not implemented")
}
func (m *mockDockerClient) ContainerStats(ctx context.Context, _ string, _ client.ContainerStatsOptions) (client.ContainerStatsResult, error) {
	return client.ContainerStatsResult{}, errors.New("mockDockerClient: ContainerStats not implemented")
}
func (m *mockDockerClient) ContainerLogs(context.Context, string, client.ContainerLogsOptions) (client.ContainerLogsResult, error) {
	return nil, errors.New("mockDockerClient: ContainerLogs not implemented")
}
func (m *mockDockerClient) ImageSave(ctx context.Context, _ []string, _ ...client.ImageSaveOption) (client.ImageSaveResult, error) {
	if m.imageSaveErr != nil {
		return nil, m.imageSaveErr
	}
	return io.NopCloser(strings.NewReader("mock image tar\n")), nil
}
func (m *mockDockerClient) ImageLoad(ctx context.Context, _ io.Reader, _ ...client.ImageLoadOption) (client.ImageLoadResult, error) {
	return nil, errors.New("mockDockerClient: ImageLoad not implemented")
}
func (m *mockDockerClient) ImageTag(_ context.Context, _ client.ImageTagOptions) (client.ImageTagResult, error) {
	return client.ImageTagResult{}, nil
}

func (m *mockDockerClient) ImagePull(ctx context.Context, _ string, _ client.ImagePullOptions) (client.ImagePullResponse, error) {
	return nil, errors.New("mockDockerClient: ImagePull not implemented")
}

// Compile-time guard so a missed method on dockerClient breaks the test
// build rather than triggering at runtime.
func (m *mockDockerClient) NetworkConnect(context.Context, string, client.NetworkConnectOptions) (client.NetworkConnectResult, error) {
	return client.NetworkConnectResult{}, errors.New("mockDockerClient: NetworkConnect not implemented")
}
func (m *mockDockerClient) NetworkList(context.Context, client.NetworkListOptions) (client.NetworkListResult, error) {
	return client.NetworkListResult{}, errors.New("mockDockerClient: NetworkList not implemented")
}
func (m *mockDockerClient) NetworkDisconnect(context.Context, string, client.NetworkDisconnectOptions) (client.NetworkDisconnectResult, error) {
	return client.NetworkDisconnectResult{}, errors.New("mockDockerClient: NetworkDisconnect not implemented")
}

var _ dockerClient = (*mockDockerClient)(nil)

// TestContainerChunkedBackupCapturesVolumesAndMeta exercises BackupChunked
// against a mock docker client with one synthetic bind mount and verifies
// the resulting manifest carries the expected __inspect / __image_meta /
// __vol__* entries. Restore round-trip is deferred to Task 16's end-to-end
// smoke because the mock can't easily satisfy ImagePull's complex
// ImagePullResponse interface (iter.Seq2 over jsonstream.Message).
func TestContainerChunkedBackupCapturesVolumesAndMeta(t *testing.T) {
	// Synthetic bind-mount source — populated with a couple of small files
	// so FolderHandler.BackupChunked has real bytes to chunk.
	volSrc := t.TempDir()
	if err := os.WriteFile(filepath.Join(volSrc, "config.yml"), []byte("foo: bar\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(volSrc, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(volSrc, "data", "blob.bin"), []byte("payload bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	mock := &mockDockerClient{
		inspectResp: client.ContainerInspectResult{
			Container: containertypes.InspectResponse{
				ID:   "deadbeef",
				Name: "/test-container",
				Config: &containertypes.Config{
					Image: "nginx:latest",
				},
				State: &containertypes.State{Running: false},
				Mounts: []containertypes.MountPoint{
					{
						Type:        mounttypes.TypeBind,
						Source:      volSrc,
						Destination: "/etc/myapp",
					},
				},
			},
		},
		imageResp: client.ImageInspectResult{
			InspectResponse: imagetypes.InspectResponse{
				RepoDigests: []string{"nginx@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
			},
		},
	}

	r, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()

	h := &ContainerHandler{cli: mock}
	item := BackupItem{
		Name:     "test-container",
		Type:     "container",
		Settings: map[string]any{"appdata_only": false, "id": "deadbeef"},
	}

	manifestID, err := h.BackupChunked(context.Background(), item, r, nil, nil)
	if err != nil {
		t.Fatalf("BackupChunked() error = %v", err)
	}
	if err := r.Flush(); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}

	m, err := r.GetManifest(manifestID)
	if err != nil {
		t.Fatalf("GetManifest() error = %v", err)
	}

	// Required: __inspect entry must always be present.
	inspectEntry, ok := m.Files[containerInspectKey]
	if !ok {
		t.Fatalf("manifest missing %s entry", containerInspectKey)
	}
	if len(inspectEntry.Chunks) != 1 {
		t.Errorf("__inspect entry chunks = %d, want 1", len(inspectEntry.Chunks))
	}

	// __image_meta entry should be present because mock.imageResp has a
	// non-empty RepoDigests slice → buildImageMeta returns a non-empty
	// meta blob that we always persist.
	if _, ok := m.Files[containerImageMetaKey]; !ok {
		t.Errorf("manifest missing %s entry", containerImageMetaKey)
	}

	// At least one __vol__* entry; the one we synthesised should point at
	// /etc/myapp and carry a single sub-manifest chunk ID.
	volKey := containerVolPrefix + "/etc/myapp"
	volEntry, ok := m.Files[volKey]
	if !ok {
		t.Fatalf("manifest missing %s entry", volKey)
	}
	if len(volEntry.Chunks) != 1 {
		t.Errorf("%s entry chunks = %d, want 1 (sub-manifest ID)", volKey, len(volEntry.Chunks))
	}

	// Spot-check the sub-manifest decodes and lists the files we created.
	subManifest, err := r.GetManifest(volEntry.Chunks[0])
	if err != nil {
		t.Fatalf("GetManifest(sub) error = %v", err)
	}
	if _, ok := subManifest.Files["config.yml"]; !ok {
		t.Errorf("sub-manifest missing config.yml (have keys: %v)", manifestKeys(subManifest))
	}
	if _, ok := subManifest.Files["data/blob.bin"]; !ok {
		t.Errorf("sub-manifest missing data/blob.bin (have keys: %v)", manifestKeys(subManifest))
	}

	// Count the __vol__* entries — defensive, the test only synthesised
	// one bind mount but make the assertion explicit for future-proofing.
	volCount := 0
	for k := range m.Files {
		if strings.HasPrefix(k, containerVolPrefix) {
			volCount++
		}
	}
	if volCount == 0 {
		t.Errorf("manifest has no %s* entries", containerVolPrefix)
	}
}

// TestContainerChunkedBackupSkipsNonBindMounts verifies the volumes-only
// scope rule: anonymous / named volumes (mount.Type != "bind") and tmpfs
// mounts are silently excluded from the manifest, matching the classic
// Backup's bind-only logic. Without this guard the runner would attempt to
// chunk arbitrary Docker volume paths under /var/lib/docker/volumes/
// (often shared between containers) and silently bloat the repo.
// TestContainerChunkedBackupIncludesVolumesSkipsTmpfs verifies the dedup
// container path backs up both bind mounts AND named volumes (a volume's Source
// is a real host path), while non-data mounts like tmpfs are skipped
// (issue #204 follow-up: named volumes were previously excluded entirely).
func TestContainerChunkedBackupIncludesVolumesSkipsTmpfs(t *testing.T) {
	bindSrc := t.TempDir()
	if err := os.WriteFile(filepath.Join(bindSrc, "a.txt"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	volSrc := t.TempDir() // stands in for /var/lib/docker/volumes/<name>/_data
	if err := os.WriteFile(filepath.Join(volSrc, "b.txt"), []byte("vol"), 0o644); err != nil {
		t.Fatal(err)
	}
	mock := &mockDockerClient{
		inspectResp: client.ContainerInspectResult{
			Container: containertypes.InspectResponse{
				ID:     "deadbeef",
				Name:   "/svc",
				Config: &containertypes.Config{Image: "redis:7"},
				State:  &containertypes.State{Running: false},
				Mounts: []containertypes.MountPoint{
					{Type: mounttypes.TypeBind, Source: bindSrc, Destination: "/data"},
					{Type: mounttypes.TypeVolume, Name: "cachevol", Source: volSrc, Destination: "/cache"},
					{Type: mounttypes.TypeTmpfs, Source: "", Destination: "/tmp"},
				},
			},
		},
	}
	r, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	h := &ContainerHandler{cli: mock}
	item := BackupItem{Name: "svc", Type: "container", Settings: map[string]any{"appdata_only": false, "id": "deadbeef"}}
	mID, err := h.BackupChunked(context.Background(), item, r, nil, nil)
	if err != nil {
		t.Fatalf("BackupChunked() error = %v", err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	m, err := r.GetManifest(mID)
	if err != nil {
		t.Fatal(err)
	}
	// The bind mount AND the named volume are backed up; tmpfs is not.
	if _, ok := m.Files[containerVolPrefix+"/data"]; !ok {
		t.Errorf("manifest missing expected bind volume %s/data", containerVolPrefix)
	}
	if _, ok := m.Files[containerVolPrefix+"/cache"]; !ok {
		t.Errorf("manifest missing expected named volume %s/cache", containerVolPrefix)
	}
	if _, ok := m.Files[containerVolPrefix+"/tmp"]; ok {
		t.Errorf("manifest unexpectedly contains tmpfs mount %s/tmp", containerVolPrefix)
	}
}

// TestContainerChunkedHonoursExclusions verifies the dedup container backup
// path applies user exclude_paths the same way the classic tar Backup does:
//   - a whole bind mount whose destination matches an exclusion (e.g.
//     "/rootfs" for host-monitoring containers like Glances/Telegraf) is
//     recorded as skipped and NOT chunked (shouldExcludeMount, issue #70);
//   - glob exclusions (e.g. "*.log") are mapped into kept volumes and applied
//     during the chunked walk (mapExclusionsToVolume → FolderHandler).
//
// Regression test: previously BackupChunked ignored exclude_paths entirely, so
// a "/rootfs" bind mount caused the entire host filesystem to be chunked.
func TestContainerChunkedHonoursExclusions(t *testing.T) {
	// Mount #1: simulated host root, must be skipped wholesale.
	rootfsSrc := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootfsSrc, "huge.bin"), []byte("host filesystem content"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Mount #2: kept volume containing one file to keep and one to glob-exclude.
	keepSrc := t.TempDir()
	if err := os.WriteFile(filepath.Join(keepSrc, "config.yml"), []byte("foo: bar\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keepSrc, "app.log"), []byte("noisy log"), 0o644); err != nil {
		t.Fatal(err)
	}

	mock := &mockDockerClient{
		inspectResp: client.ContainerInspectResult{
			Container: containertypes.InspectResponse{
				ID:     "deadbeef",
				Name:   "/glances",
				Config: &containertypes.Config{Image: "nicolargo/glances:latest"},
				State:  &containertypes.State{Running: false},
				Mounts: []containertypes.MountPoint{
					{Type: mounttypes.TypeBind, Source: rootfsSrc, Destination: "/rootfs"},
					{Type: mounttypes.TypeBind, Source: keepSrc, Destination: "/etc/glances"},
				},
			},
		},
	}

	r, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()

	h := &ContainerHandler{cli: mock}
	item := BackupItem{
		Name: "glances",
		Type: "container",
		Settings: map[string]any{
			"appdata_only":  false,
			"id":            "deadbeef",
			"exclude_paths": []string{"/rootfs", "*.log"},
		},
	}

	mID, err := h.BackupChunked(context.Background(), item, r, nil, nil)
	if err != nil {
		t.Fatalf("BackupChunked() error = %v", err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	m, err := r.GetManifest(mID)
	if err != nil {
		t.Fatal(err)
	}

	// /rootfs must be recorded as skipped (sentinel size, no chunks).
	rootEntry, ok := m.Files[containerVolPrefix+"/rootfs"]
	if !ok {
		t.Fatalf("manifest missing %s/rootfs entry", containerVolPrefix)
	}
	if rootEntry.Size != volumeSkippedSize {
		t.Errorf("/rootfs Size = %d, want sentinel %d (excluded mount must not be chunked)", rootEntry.Size, volumeSkippedSize)
	}
	if len(rootEntry.Chunks) != 0 {
		t.Errorf("/rootfs has %d chunks, want 0 (excluded mount must not be chunked)", len(rootEntry.Chunks))
	}

	// /etc/glances must be backed up, but its sub-manifest must honour *.log.
	keepEntry, ok := m.Files[containerVolPrefix+"/etc/glances"]
	if !ok {
		t.Fatalf("manifest missing %s/etc/glances entry", containerVolPrefix)
	}
	if len(keepEntry.Chunks) != 1 {
		t.Fatalf("/etc/glances chunks = %d, want 1 (sub-manifest ID)", len(keepEntry.Chunks))
	}
	sub, err := r.GetManifest(keepEntry.Chunks[0])
	if err != nil {
		t.Fatalf("GetManifest(sub) error = %v", err)
	}
	if _, ok := sub.Files["config.yml"]; !ok {
		t.Errorf("sub-manifest missing config.yml (have %v)", manifestKeys(sub))
	}
	if _, ok := sub.Files["app.log"]; ok {
		t.Errorf("sub-manifest unexpectedly contains glob-excluded app.log")
	}
}

// TestContainerChunkedAutoSkipAndIncludedMounts tests that shared data mounts are
// auto-skipped by default, non-overridable mounts stay skipped even if included,
// and explicit exclusions override force-includes (issue #307).
func TestContainerChunkedAutoSkipAndIncludedMounts(t *testing.T) {
	appdataSrc := t.TempDir()
	if err := os.WriteFile(filepath.Join(appdataSrc, "config.yml"), []byte("foo: bar\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mock := &mockDockerClient{
		inspectResp: client.ContainerInspectResult{
			Container: containertypes.InspectResponse{
				ID:     "deadbeef",
				Name:   "/sonarr",
				Config: &containertypes.Config{Image: "sonarr:latest"},
				State:  &containertypes.State{Running: false},
				Mounts: []containertypes.MountPoint{
					{Type: mounttypes.TypeBind, Source: appdataSrc, Destination: "/config"},
					{Type: mounttypes.TypeBind, Source: "/mnt/user/media/tv", Destination: "/tv"},
					{Type: mounttypes.TypeBind, Source: "/dev/rtc", Destination: "/dev/rtc"},
				},
			},
		},
	}

	r, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	h := &ContainerHandler{cli: mock}

	// 1. Without included_mounts: /tv and /dev/rtc are skipped automatically.
	itemDefault := BackupItem{
		Name: "sonarr",
		Type: "container",
		Settings: map[string]any{
			"appdata_only": false,
			"id":           "deadbeef",
		},
	}
	mID, err := h.BackupChunked(context.Background(), itemDefault, r, nil, nil)
	if err != nil {
		t.Fatalf("BackupChunked() default error = %v", err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	m, err := r.GetManifest(mID)
	if err != nil {
		t.Fatal(err)
	}

	if tvEntry, ok := m.Files[containerVolPrefix+"/tv"]; !ok || tvEntry.Size != volumeSkippedSize {
		t.Errorf("default /tv = %+v, want size %d (skipped)", tvEntry, volumeSkippedSize)
	}
	if rtcEntry, ok := m.Files[containerVolPrefix+"/dev/rtc"]; !ok || rtcEntry.Size != volumeSkippedSize {
		t.Errorf("default /dev/rtc = %+v, want size %d (skipped)", rtcEntry, volumeSkippedSize)
	}

	// 2. Non-overridable mount force-included: /dev/rtc cannot be overridden, still skipped.
	itemNonOverridable := BackupItem{
		Name: "sonarr",
		Type: "container",
		Settings: map[string]any{
			"appdata_only":    false,
			"id":              "deadbeef",
			"included_mounts": []string{"/dev/rtc"},
		},
	}
	mIDNon, err := h.BackupChunked(context.Background(), itemNonOverridable, r, nil, nil)
	if err != nil {
		t.Fatalf("BackupChunked() non-overridable error = %v", err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	mNon, err := r.GetManifest(mIDNon)
	if err != nil {
		t.Fatal(err)
	}
	if rtcEntry, ok := mNon.Files[containerVolPrefix+"/dev/rtc"]; !ok || rtcEntry.Size != volumeSkippedSize {
		t.Errorf("force-included /dev/rtc = %+v, want size %d (must remain skipped)", rtcEntry, volumeSkippedSize)
	}

	// 3. Explicitly excluded mount overrides force-include.
	itemExplicitExclude := BackupItem{
		Name: "sonarr",
		Type: "container",
		Settings: map[string]any{
			"appdata_only":    false,
			"id":              "deadbeef",
			"included_mounts": []string{"/tv"},
			"excluded_mounts": []string{"/tv"},
		},
	}
	mIDEx, err := h.BackupChunked(context.Background(), itemExplicitExclude, r, nil, nil)
	if err != nil {
		t.Fatalf("BackupChunked() explicit exclusion error = %v", err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	mEx, err := r.GetManifest(mIDEx)
	if err != nil {
		t.Fatal(err)
	}
	if tvEntry, ok := mEx.Files[containerVolPrefix+"/tv"]; !ok || tvEntry.Size != volumeSkippedSize {
		t.Errorf("explicitly excluded /tv with force-include = %+v, want size %d (skipped)", tvEntry, volumeSkippedSize)
	}
}

func manifestKeys(m dedup.Manifest) []string {
	keys := make([]string, 0, len(m.Files))
	for k := range m.Files {
		keys = append(keys, k)
	}
	return keys
}

// TestContainerChunkedGCKeepsNestedVolumeData is an INVESTIGATION test: it
// confirms whether GC, given only the top-level container manifest as "live"
// (which is what runner.collectLiveManifestIDs returns), preserves the data
// chunks that live one level down inside each volume's sub-manifest. A
// container manifest's __vol__ entries reference a sub-manifest ID, and that
// sub-manifest references the actual file-data chunks. If GC's mark phase
// doesn't recurse into sub-manifests, those data chunks are swept → silent
// data loss on the next container dedup restore.
func TestContainerChunkedGCKeepsNestedVolumeData(t *testing.T) {
	volSrc := t.TempDir()
	// Incompressible, large payload so the volume's data chunks span MANY
	// 24 MiB packs. Packs that contain only data chunks (no manifest chunk)
	// are the ones a non-recursive GC mark phase would sweep.
	payload := make([]byte, 80<<20) // 80 MiB
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(volSrc, "data.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	mock := &mockDockerClient{
		inspectResp: client.ContainerInspectResult{
			Container: containertypes.InspectResponse{
				ID:     "deadbeef",
				Name:   "/svc",
				Config: &containertypes.Config{Image: "redis:7"},
				State:  &containertypes.State{Running: false},
				Mounts: []containertypes.MountPoint{
					{Type: mounttypes.TypeBind, Source: volSrc, Destination: "/data"},
				},
			},
		},
	}
	r, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()
	h := &ContainerHandler{cli: mock}
	item := BackupItem{Name: "svc", Type: "container", Settings: map[string]any{"appdata_only": false, "id": "deadbeef"}}
	topID, err := h.BackupChunked(context.Background(), item, r, nil, nil)
	if err != nil {
		t.Fatalf("BackupChunked() error = %v", err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}

	// Walk top manifest → volume sub-manifest → collect leaf data chunk IDs.
	top, err := r.GetManifest(topID)
	if err != nil {
		t.Fatal(err)
	}
	volEntry, ok := top.Files[containerVolPrefix+"/data"]
	if !ok || len(volEntry.Chunks) != 1 {
		t.Fatalf("expected one __vol__/data sub-manifest chunk, got %+v", volEntry)
	}
	sub, err := r.GetManifest(volEntry.Chunks[0])
	if err != nil {
		t.Fatalf("sub-manifest unreadable: %v", err)
	}
	var dataChunks []dedup.ID
	for _, e := range sub.Files {
		dataChunks = append(dataChunks, e.Chunks...)
	}
	if len(dataChunks) == 0 {
		t.Fatal("sub-manifest had no data chunks — test setup wrong")
	}
	// Sanity: data chunks are present before GC.
	for _, c := range dataChunks {
		if _, err := r.Get(c); err != nil {
			t.Fatalf("data chunk %x unreadable before GC: %v", c[:8], err)
		}
	}

	// The fix: expand the live set through sub-manifests before GC, exactly
	// as runner.collectLiveManifestIDs now does. Without this expansion GC
	// sweeps the data-only packs (the bug this test was written to catch).
	liveManifests, _, err := WalkManifestClosure(r, []dedup.ID{topID})
	if err != nil {
		t.Fatalf("WalkManifestClosure error = %v", err)
	}
	if _, err := dedup.RunGC(r, liveManifests, dedup.GCOptions{}); err != nil {
		t.Fatalf("RunGC error = %v", err)
	}

	// THE ASSERTION: every leaf data chunk must survive GC.
	for _, c := range dataChunks {
		if _, err := r.Get(c); err != nil {
			t.Fatalf("DATA LOSS: volume data chunk %x was swept by GC: %v", c[:8], err)
		}
	}
}

func TestAnyVolumeChangedSince(t *testing.T) {
	reference := time.Now().Add(-1 * time.Hour)
	old := time.Now().Add(-2 * time.Hour)
	recent := time.Now()

	// mkVolume creates a temp dir with one file whose mtime (and the dir's
	// own mtime) is pinned to modTime, so pathChangedSince sees a stable
	// changed/unchanged answer regardless of when the test runs.
	mkVolume := func(t *testing.T, modTime time.Time) string {
		t.Helper()
		dir := t.TempDir()
		file := filepath.Join(dir, "data.txt")
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{file, dir} {
			if err := os.Chtimes(p, modTime, modTime); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	bind := func(src, dest string) containertypes.MountPoint {
		return containertypes.MountPoint{Type: mounttypes.TypeBind, Source: src, Destination: dest}
	}

	type volCase struct {
		name           string
		mounts         []containertypes.MountPoint
		exclusions     []string
		includedMounts []string
		appdataOnly    bool
		prefixes       []string
		prevBySource   map[string]map[string]struct{}
		ctx            context.Context // defaults to context.Background() when nil
		wantChanged    bool
		wantErr        bool
	}

	cases := []volCase{
		{
			name:        "no mounts returns false",
			mounts:      nil,
			wantChanged: false,
		},
		{
			name: "all volumes unchanged returns false",
			mounts: []containertypes.MountPoint{
				bind(mkVolume(t, old), "/data"),
				bind(mkVolume(t, old), "/config"),
			},
			wantChanged: false,
		},
		{
			name: "one changed volume returns true",
			mounts: []containertypes.MountPoint{
				bind(mkVolume(t, old), "/data"),
				bind(mkVolume(t, recent), "/config"),
			},
			wantChanged: true,
		},
		{
			name: "changed but excluded mount is ignored",
			mounts: []containertypes.MountPoint{
				bind(mkVolume(t, recent), "/rootfs"),
			},
			exclusions:  []string{"/rootfs"},
			wantChanged: false,
		},
		{
			name: "auto-skipped shared-data mount is ignored by default",
			mounts: []containertypes.MountPoint{
				bind("/mnt/user/media/movies", "/movies"),
			},
			wantChanged: false,
		},
		{
			name: "auto-skipped shared-data mount with force-include is not skipped",
			mounts: []containertypes.MountPoint{
				bind(filepath.Join("/mnt/user/media", "nonexistent-test-mount-"+t.Name()), "/movies"),
			},
			includedMounts: []string{"/movies"},
			// Not skipped -> attempts to walk non-existent path -> errors
			wantErr: true,
		},
		{
			name: "auto-skipped shared-data mount with force-include but explicit exclusion is ignored",
			mounts: []containertypes.MountPoint{
				bind("/mnt/user/media/movies", "/movies"),
			},
			includedMounts: []string{"/movies"},
			exclusions:     []string{"/movies"},
			wantChanged:    false,
		},
		{
			name: "non-overridable auto-skipped mount is ignored even if force-included",
			mounts: []containertypes.MountPoint{
				bind("/dev/rtc", "/dev/rtc"),
			},
			includedMounts: []string{"/dev/rtc"},
			wantChanged:    false,
		},
		{
			name: "non-backupable mount type is ignored",
			mounts: []containertypes.MountPoint{
				{Type: mounttypes.TypeTmpfs, Source: "", Destination: "/tmp"},
			},
			wantChanged: false,
		},
		{
			name: "missing source returns error",
			mounts: []containertypes.MountPoint{
				bind(filepath.Join(t.TempDir(), "nosuchdir"), "/data"),
			},
			wantErr: true,
		},
		{
			name: "cancelled context returns error",
			mounts: []containertypes.MountPoint{
				bind(mkVolume(t, recent), "/data"),
			},
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			}(),
			wantErr: true,
		},
	}

	// A NEW file with a stale mtime that is absent from the parent listing
	// (parent listed only data.txt) must flip an otherwise-unchanged volume
	// to changed. prevBySource must be keyed by the volume's actual Source,
	// so the fixture is built here rather than inside the table literal.
	staleSrc := mkVolume(t, old)
	if err := os.WriteFile(filepath.Join(staleSrc, "new.txt"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(staleSrc, "new.txt"), old, old); err != nil {
		t.Fatal(err)
	}
	// Writing new.txt bumped the volume dir's mtime to now; re-pin it so the
	// dir-mtime check in pathChangedSinceWithPrev does not fire and the
	// prev-listing check is the ONLY change signal (mirrors
	// TestBackupChunkedStopDecisionPrevAware).
	if err := os.Chtimes(staleSrc, old, old); err != nil {
		t.Fatal(err)
	}
	cases = append(cases, volCase{
		name: "new file with stale mtime flips unchanged volume to changed",
		mounts: []containertypes.MountPoint{
			bind(staleSrc, "/data"),
		},
		prevBySource: map[string]map[string]struct{}{
			staleSrc: {"data.txt": {}},
		},
		wantChanged: true,
	})
	cases = append(cases, volCase{
		name: "appdata_only true ignores changed non-appdata mount by default",
		mounts: []containertypes.MountPoint{
			bind(mkVolume(t, recent), "/data"),
		},
		appdataOnly: true,
		wantChanged: false,
	})
	cases = append(cases, volCase{
		name: "appdata_only true with force-included non-appdata mount detects change",
		mounts: []containertypes.MountPoint{
			bind(mkVolume(t, recent), "/data"),
		},
		includedMounts: []string{"/data"},
		appdataOnly:    true,
		wantChanged:    true,
	})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			volChanges, anyChanged, err := anyVolumeChangedSince(ctx, tc.mounts, tc.exclusions, tc.includedMounts, tc.appdataOnly, tc.prefixes, volumeSince(nil, reference), tc.prevBySource, nil, nil)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if anyChanged != tc.wantChanged {
				t.Errorf("anyChanged = %v, want %v", anyChanged, tc.wantChanged)
			}
			// Verify per-volume map is consistent with the aggregate.
			for _, mnt := range tc.mounts {
				if cached, ok := volChanges[mnt.Source]; ok {
					if cached && !tc.wantChanged {
						t.Errorf("volChanges[%s] = true but wantChanged = false", mnt.Source)
					}
				}
			}
		})
	}
}

// newClassicMock builds a mockDockerClient for classic Backup tests: one
// bind mount at volSrc and a container whose Created timestamp is supplied
// by the caller. createdAt must be RFC3339Nano-parseable and older than the
// test's changed_since reference so the image save is skipped — the mock's
// ImageSave intentionally returns an error, and the image-save block is the
// only classic-path caller of it.
func newClassicMock(t *testing.T, running bool, volSrc, createdAt string) *mockDockerClient {
	t.Helper()
	return &mockDockerClient{
		inspectResp: client.ContainerInspectResult{
			Container: containertypes.InspectResponse{
				ID:      "abc123",
				Name:    "/test",
				Created: createdAt,
				Config:  &containertypes.Config{Image: "nginx:latest"},
				State:   &containertypes.State{Running: running},
				Mounts: []containertypes.MountPoint{
					{Type: mounttypes.TypeBind, Source: volSrc, Destination: "/data"},
				},
			},
		},
		imageResp: client.ImageInspectResult{
			InspectResponse: imagetypes.InspectResponse{
				RepoDigests: []string{"nginx@sha256:0000000000000000000000000000000000000000000000000000000000000000"},
			},
		},
	}
}

// TestBackupDifferentialStopBehaviour consolidates the differential
// pre-check tests for the classic Backup path into a single table-driven
// test. Each case varies whether the volume's files are older or newer
// than the changed_since reference, then asserts whether ContainerStop
// and ContainerStart were called.
func TestBackupDifferentialStopBehaviour(t *testing.T) {
	reference := time.Now().Add(-1 * time.Hour)
	old := time.Now().Add(-2 * time.Hour)

	cases := []struct {
		name          string
		volMtime      time.Time // mtime applied to the volume's file and dir
		wantStopCall  bool
		wantStartCall bool
	}{
		{
			name:          "no_changes_skips_stop",
			volMtime:      old,
			wantStopCall:  false,
			wantStartCall: false,
		},
		{
			name:          "volume_changed_stops_and_restarts",
			volMtime:      time.Now(), // fresh — after the reference
			wantStopCall:  true,
			wantStartCall: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			volSrc := t.TempDir()
			file := filepath.Join(volSrc, "data.txt")
			if err := os.WriteFile(file, []byte("hello"), 0o644); err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{file, volSrc} {
				if err := os.Chtimes(p, tc.volMtime, tc.volMtime); err != nil {
					t.Fatal(err)
				}
			}

			mock := newClassicMock(t, true, volSrc, time.Now().Add(-48*time.Hour).UTC().Format(time.RFC3339Nano))
			h := &ContainerHandler{cli: mock}
			item := BackupItem{
				Name: "test",
				Type: "container",
				Settings: map[string]any{
					"appdata_only":  false,
					"id":            "abc123",
					"changed_since": reference.UTC().Format(time.RFC3339),

					"prev_volume_listing_paths": listedNow(t, volSrc),
				},
			}

			result, err := h.Backup(context.Background(), item, t.TempDir(), noopProgress)
			if err != nil {
				t.Fatalf("Backup() error = %v", err)
			}
			if !result.Success {
				t.Error("expected result.Success")
			}
			if mock.stopCalled != tc.wantStopCall {
				t.Errorf("stopCalled = %v, want %v", mock.stopCalled, tc.wantStopCall)
			}
			if mock.startCalled != tc.wantStartCall {
				t.Errorf("startCalled = %v, want %v", mock.startCalled, tc.wantStartCall)
			}
		})
	}
}

// TestContainerBackupDifferentialIncludesNewFileWithStaleMtime is the classic
// container regression test for issue #320. After a full backup, a NEW file
// added with a stale mtime must be present in the differential archive. It
// exercises BOTH stacked bugs: the volume gate (running=true pre-scan would
// otherwise skip the whole volume) and the file filter (tarDirectoryFiltered
// would otherwise drop the file). running=false also covers the no-stop path
// where the loop gate runs directly.
func TestContainerBackupDifferentialIncludesNewFileWithStaleMtime(t *testing.T) {
	t.Parallel()

	changedSince := time.Now().Add(-1 * time.Hour)
	stale := time.Now().Add(-3 * time.Hour)

	cases := []struct {
		name          string
		running       bool
		wantStopCall  bool
		wantStartCall bool
	}{
		{name: "not running (loop gate + filter)", running: false, wantStopCall: false, wantStartCall: false},
		{name: "running (pre-scan gate + filter)", running: true, wantStopCall: true, wantStartCall: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			volSrc := t.TempDir()
			writeStale := func(rel string) {
				p := filepath.Join(volSrc, rel)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(rel), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(p, stale, stale); err != nil {
					t.Fatal(err)
				}
			}
			writeStale("old.txt")

			// Full backup: only old.txt present (no changed_since).
			fullMock := newClassicMock(t, false, volSrc, time.Now().Add(-48*time.Hour).UTC().Format(time.RFC3339Nano))
			fullItem := BackupItem{
				Name: "test", Type: "container",
				Settings:    map[string]any{"appdata_only": false, "id": "abc123"},
				Compression: CompressionNone,
			}
			fullDest := t.TempDir()
			if _, err := (&ContainerHandler{cli: fullMock}).Backup(context.Background(), fullItem, fullDest, noopProgress); err != nil {
				t.Fatalf("full Backup: %v", err)
			}
			// Archives are named by the mount's stable key, not its index
			// (issue #352).
			volBase := volumeArchiveBase(volSrc)
			if _, err := os.Stat(filepath.Join(fullDest, volBase)); err != nil {
				t.Fatalf("full backup missing volume archive: %v", err)
			}
			if _, err := os.Stat(filepath.Join(fullDest, volBase+ListingSuffix)); err != nil {
				t.Fatalf("full backup missing volume listing sidecar: %v", err)
			}

			// Add a NEW file with a stale mtime after the full backup.
			writeStale("added.txt")

			// Differential backup: changed_since + per-volume parent listing.
			mock := newClassicMock(t, tc.running, volSrc, time.Now().Add(-48*time.Hour).UTC().Format(time.RFC3339Nano))
			diffItem := BackupItem{
				Name: "test", Type: "container",
				Settings: map[string]any{
					"appdata_only":  false,
					"id":            "abc123",
					"changed_since": changedSince.UTC().Format(time.RFC3339),
					"prev_volume_listing_paths": map[string][]string{
						volSrc: {"old.txt"},
					},
				},
				Compression: CompressionNone,
			}
			diffDest := t.TempDir()
			result, err := (&ContainerHandler{cli: mock}).Backup(context.Background(), diffItem, diffDest, noopProgress)
			if err != nil {
				t.Fatalf("differential Backup: %v", err)
			}
			if !result.Success {
				t.Error("expected result.Success")
			}
			if mock.stopCalled != tc.wantStopCall {
				t.Errorf("stopCalled = %v, want %v", mock.stopCalled, tc.wantStopCall)
			}
			if mock.startCalled != tc.wantStartCall {
				t.Errorf("startCalled = %v, want %v", mock.startCalled, tc.wantStartCall)
			}

			// The volume must NOT have been skipped: archive + listing exist.
			archive := filepath.Join(diffDest, volBase)
			if _, err := os.Stat(archive); err != nil {
				t.Fatalf("differential volume was skipped (archive missing): %v", err)
			}
			if _, err := os.Stat(archive + ListingSuffix); err != nil {
				t.Fatalf("differential listing sidecar missing: %v", err)
			}

			names := listTarEntries(t, archive)
			if !containsName(names, "added.txt") {
				t.Errorf("differential archive missing added.txt (new file with stale mtime): %v", names)
			}
			if containsName(names, "old.txt") {
				t.Errorf("differential archive should skip unchanged old.txt: %v", names)
			}
		})
	}
}

func TestBackup_AppdataOnly_MixedMounts(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	appdataDir := filepath.Join(tmp, "appdata")
	nonAppdataDir := filepath.Join(tmp, "other")
	downloadsDir := filepath.Join(tmp, "downloads")
	for _, d := range []string{appdataDir, nonAppdataDir, downloadsDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "file.txt"), []byte("hello"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	mock := &mockDockerClient{
		inspectResp: client.ContainerInspectResult{
			Container: containertypes.InspectResponse{
				ID:      "abc123",
				Name:    "/test-app",
				Created: time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339Nano),
				Config:  &containertypes.Config{Image: "nginx:latest"},
				State:   &containertypes.State{Running: false},
				Mounts: []containertypes.MountPoint{
					{Type: mounttypes.TypeBind, Source: appdataDir, Destination: "/config"},
					{Type: mounttypes.TypeBind, Source: nonAppdataDir, Destination: "/other"},
					{Type: mounttypes.TypeBind, Source: downloadsDir, Destination: "/downloads"},
				},
			},
		},
		imageResp: client.ImageInspectResult{
			InspectResponse: imagetypes.InspectResponse{
				RepoDigests: []string{"nginx@sha256:0000000000000000000000000000000000000000000000000000000000000000"},
			},
		},
	}
	h := &ContainerHandler{cli: mock}

	destDir := t.TempDir()
	item := BackupItem{
		Name: "test-app",
		Type: "container",
		Settings: map[string]any{
			"id":              "abc123",
			"appdata_only":    true,
			"appdata_path":    appdataDir,
			"included_mounts": []string{"/downloads"},
		},
	}

	result, err := h.Backup(context.Background(), item, destDir, func(string, int, string) {})
	if err != nil {
		t.Fatalf("Backup() error = %v", err)
	}
	if !result.Success {
		t.Fatalf("Backup() result.Success = false")
	}

	// Read volumes.json manifest
	manifestEntries, present, err := readVolumeManifest(destDir)
	if err != nil || !present {
		t.Fatalf("readVolumeManifest error = %v, present = %v", err, present)
	}
	if len(manifestEntries) != 3 {
		t.Fatalf("expected 3 entries in volumes.json, got %d", len(manifestEntries))
	}

	byDest := make(map[string]VolumeManifestEntry)
	for _, e := range manifestEntries {
		byDest[e.Destination] = e
	}

	// /config (appdata): backed up
	if !byDest["/config"].BackedUp {
		t.Errorf("expected /config to be backed up, got %#v", byDest["/config"])
	}
	// /other (non-appdata): skipped
	if byDest["/other"].BackedUp || byDest["/other"].SkipReason != "non-appdata path" {
		t.Errorf("expected /other to be skipped with non-appdata path, got %#v", byDest["/other"])
	}
	// /downloads (non-appdata, but force-included): backed up
	if !byDest["/downloads"].BackedUp {
		t.Errorf("expected /downloads to be force-included and backed up, got %#v", byDest["/downloads"])
	}
}

func TestBackup_AppdataOnly_AllMountsExcludedSucceedsWithMetadata(t *testing.T) {
	t.Parallel()

	mock := &mockDockerClient{
		inspectResp: client.ContainerInspectResult{
			Container: containertypes.InspectResponse{
				ID:      "abc123",
				Name:    "/test-app",
				Created: time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339Nano),
				Config:  &containertypes.Config{Image: "nginx:latest"},
				State:   &containertypes.State{Running: false},
				Mounts: []containertypes.MountPoint{
					{Type: mounttypes.TypeBind, Source: "/mnt/user/media", Destination: "/media"},
				},
			},
		},
		imageResp: client.ImageInspectResult{
			InspectResponse: imagetypes.InspectResponse{
				RepoDigests: []string{"nginx@sha256:0000000000000000000000000000000000000000000000000000000000000000"},
			},
		},
	}
	h := &ContainerHandler{cli: mock}

	destDir := t.TempDir()
	item := BackupItem{
		Name: "test-app",
		Type: "container",
		Settings: map[string]any{
			"id":           "abc123",
			"appdata_only": true,
		},
	}

	// Should not return an error even though all mounts are excluded
	result, err := h.Backup(context.Background(), item, destDir, func(string, int, string) {})
	if err != nil {
		t.Fatalf("expected Backup() to succeed with metadata only, got error = %v", err)
	}
	if !result.Success {
		t.Fatalf("expected result.Success = true")
	}

	// config.json must be written
	if _, err := os.Stat(filepath.Join(destDir, "config.json")); err != nil {
		t.Errorf("expected config.json to exist: %v", err)
	}
}

func TestBackup_AllMountsExplicitlyExcluded_Fails(t *testing.T) {
	t.Parallel()

	mock := &mockDockerClient{
		inspectResp: client.ContainerInspectResult{
			Container: containertypes.InspectResponse{
				ID:      "abc123",
				Name:    "/test-app",
				Created: time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339Nano),
				Config:  &containertypes.Config{Image: "nginx:latest"},
				State:   &containertypes.State{Running: false},
				Mounts: []containertypes.MountPoint{
					{Type: mounttypes.TypeBind, Source: "/mnt/user/appdata/test-app", Destination: "/config"},
				},
			},
		},
		imageResp: client.ImageInspectResult{
			InspectResponse: imagetypes.InspectResponse{
				RepoDigests: []string{"nginx@sha256:0000000000000000000000000000000000000000000000000000000000000000"},
			},
		},
	}
	h := &ContainerHandler{cli: mock}

	destDir := t.TempDir()
	item := BackupItem{
		Name: "test-app",
		Type: "container",
		Settings: map[string]any{
			"appdata_only":    false,
			"id":              "abc123",
			"excluded_mounts": []string{"/config"},
		},
	}

	_, err := h.Backup(context.Background(), item, destDir, func(string, int, string) {})
	if err == nil {
		t.Fatalf("expected Backup() to fail when all eligible mounts are explicitly excluded")
	}
	if !strings.Contains(err.Error(), "every backup-eligible mount of container test-app is excluded") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestEffectiveAppdataPrefixes(t *testing.T) {
	t.Parallel()

	// Empty path returns defaults.
	def := effectiveAppdataPrefixes("")
	if len(def) != 2 || def[0] != "/mnt/cache/appdata" || def[1] != "/mnt/user/appdata" {
		t.Fatalf("unexpected defaults: %v", def)
	}

	// Already default path matches found=true
	p1 := effectiveAppdataPrefixes("/mnt/user/appdata")
	if len(p1) != 2 {
		t.Fatalf("expected 2 prefixes, got %v", p1)
	}

	// Custom under /mnt/user adds cache variant
	p2 := effectiveAppdataPrefixes("/mnt/user/custom-appdata")
	hasCustomUser := false
	hasCustomCache := false
	for _, p := range p2 {
		if p == "/mnt/user/custom-appdata" {
			hasCustomUser = true
		}
		if p == "/mnt/cache/custom-appdata" {
			hasCustomCache = true
		}
	}
	if !hasCustomUser || !hasCustomCache {
		t.Fatalf("expected custom user and cache variant, got %v", p2)
	}

	// Calling with cache variant directly
	p3 := effectiveAppdataPrefixes("/mnt/cache/pool-appdata")
	hasPoolUser := false
	hasPoolCache := false
	for _, p := range p3 {
		if p == "/mnt/user/pool-appdata" {
			hasPoolUser = true
		}
		if p == "/mnt/cache/pool-appdata" {
			hasPoolCache = true
		}
	}
	if !hasPoolUser || !hasPoolCache {
		t.Fatalf("expected pool user and cache variant, got %v", p3)
	}

	// Custom path with existing variant
	p4 := effectiveAppdataPrefixes("/mnt/disks/nvme/appdata")
	hasDisk := false
	for _, p := range p4 {
		if p == "/mnt/disks/nvme/appdata" {
			hasDisk = true
		}
	}
	if !hasDisk {
		t.Fatalf("expected nvme appdata prefix, got %v", p4)
	}
	hasDefaultUser := false
	hasDefaultCache := false
	for _, p := range p4 {
		if p == "/mnt/user/appdata" {
			hasDefaultUser = true
		}
		if p == "/mnt/cache/appdata" {
			hasDefaultCache = true
		}
	}
	if !hasDefaultCache {
		t.Errorf("expected custom path to retain /mnt/cache/appdata fallback, got %v", p4)
	}
	if !hasDefaultUser {
		t.Errorf("expected custom path to retain /mnt/user/appdata fallback, got %v", p4)
	}
}

func TestExtractAppdataOnlyAndPath(t *testing.T) {
	t.Parallel()

	// Absent or unrecognised means appdata-only, the default the job wizard
	// shows; only an explicit falsy value opts out (issue #742).
	for _, settings := range []map[string]any{
		nil,
		{},
		{"appdata_only": nil},
		{"appdata_only": true},
		{"appdata_only": "true"},
		{"appdata_only": "TRUE"},
		{"appdata_only": "1"},
		{"appdata_only": 123},
	} {
		if !extractAppdataOnly(settings) {
			t.Errorf("extractAppdataOnly(%v) = false, want true", settings)
		}
	}
	for _, settings := range []map[string]any{
		{"appdata_only": false},
		{"appdata_only": "false"},
		{"appdata_only": "False"},
		{"appdata_only": "0"},
	} {
		if extractAppdataOnly(settings) {
			t.Errorf("extractAppdataOnly(%v) = true, want false", settings)
		}
	}

	if extractAppdataPath(nil) != "" {
		t.Error("expected nil settings to return empty string")
	}
	if extractAppdataPath(map[string]any{}) != "" {
		t.Error("expected empty settings to return empty string")
	}
	if extractAppdataPath(map[string]any{"appdata_path": nil}) != "" {
		t.Error("expected nil appdata_path to return empty string")
	}
	if extractAppdataPath(map[string]any{"appdata_path": 123}) != "" {
		t.Error("expected int appdata_path to return empty string")
	}
	if got := extractAppdataPath(map[string]any{"appdata_path": "/mnt/user/appdata"}); got != "/mnt/user/appdata" {
		t.Errorf("got %q, want /mnt/user/appdata", got)
	}
}

func TestBackup_AppdataOnly_NonAppdataMountAutoSkipped(t *testing.T) {
	t.Parallel()

	mock := &mockDockerClient{
		inspectResp: client.ContainerInspectResult{
			Container: containertypes.InspectResponse{
				ID:      "abc123",
				Name:    "/test-app",
				Created: time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339Nano),
				Config:  &containertypes.Config{Image: "nginx:latest"},
				State:   &containertypes.State{Running: false},
				Mounts: []containertypes.MountPoint{
					{Type: mounttypes.TypeBind, Source: "/mnt/user/media", Destination: "/media"},
				},
			},
		},
		imageResp: client.ImageInspectResult{
			InspectResponse: imagetypes.InspectResponse{
				RepoDigests: []string{"nginx@sha256:0000000000000000000000000000000000000000000000000000000000000000"},
			},
		},
	}
	h := &ContainerHandler{cli: mock}

	destDir := t.TempDir()
	item := BackupItem{
		Name: "test-app",
		Type: "container",
		Settings: map[string]any{
			"id":           "abc123",
			"appdata_only": true,
		},
	}

	// Should succeed: non-appdata mount is auto-skipped and metadata backup succeeds
	result, err := h.Backup(context.Background(), item, destDir, func(string, int, string) {})
	if err != nil {
		t.Fatalf("expected Backup() to succeed with metadata only, got error = %v", err)
	}
	if !result.Success {
		t.Fatalf("expected result.Success = true")
	}

	// config.json must be written
	if _, err := os.Stat(filepath.Join(destDir, "config.json")); err != nil {
		t.Errorf("expected config.json to exist: %v", err)
	}
}

func TestBackup_ExplicitExclusionsAllMountsFails(t *testing.T) {
	t.Parallel()

	mock := &mockDockerClient{
		inspectResp: client.ContainerInspectResult{
			Container: containertypes.InspectResponse{
				ID:      "abc1234",
				Name:    "/test-app-failing",
				Created: time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339Nano),
				Config:  &containertypes.Config{Image: "nginx:latest"},
				State:   &containertypes.State{Running: false},
				Mounts: []containertypes.MountPoint{
					{Type: mounttypes.TypeBind, Source: "/mnt/user/appdata/test", Destination: "/config"},
				},
			},
		},
		imageResp: client.ImageInspectResult{
			InspectResponse: imagetypes.InspectResponse{
				RepoDigests: []string{"nginx@sha256:0000000000000000000000000000000000000000000000000000000000000000"},
			},
		},
	}
	h := &ContainerHandler{cli: mock}

	destDir := t.TempDir()
	item := BackupItem{
		Name: "test-app-failing",
		Type: "container",
		Settings: map[string]any{
			"id":              "abc1234",
			"appdata_only":    true,
			"excluded_mounts": []string{"/config"},
		},
	}

	// Should fail with error because all eligible mounts are explicitly excluded
	_, err := h.Backup(context.Background(), item, destDir, func(string, int, string) {})
	if err == nil {
		t.Fatal("expected Backup() to fail when all eligible mounts are explicitly excluded")
	}
}

func TestBackupChunked_AppdataOnly_NonAppdataMountAutoSkipped(t *testing.T) {
	t.Parallel()

	mock := &mockDockerClient{
		inspectResp: client.ContainerInspectResult{
			Container: containertypes.InspectResponse{
				ID:      "abc5678",
				Name:    "/test-chunked-app",
				Created: time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339Nano),
				Config:  &containertypes.Config{Image: "nginx:latest"},
				State:   &containertypes.State{Running: false},
				Mounts: []containertypes.MountPoint{
					{Type: mounttypes.TypeBind, Source: "/mnt/user/media", Destination: "/media"},
				},
			},
		},
		imageResp: client.ImageInspectResult{
			InspectResponse: imagetypes.InspectResponse{
				RepoDigests: []string{"nginx@sha256:0000000000000000000000000000000000000000000000000000000000000000"},
			},
		},
	}
	h := &ContainerHandler{cli: mock}
	r, _, cleanup := dedup.NewTestRepoForEngine(t)
	defer cleanup()

	item := BackupItem{
		Name: "test-chunked-app",
		Type: "container",
		Settings: map[string]any{
			"id":           "abc5678",
			"appdata_only": true,
		},
	}

	manifestID, err := h.BackupChunked(context.Background(), item, r, nil, nil)
	if err != nil {
		t.Fatalf("expected BackupChunked() to succeed with metadata only, got error = %v", err)
	}
	if err := r.Flush(); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	m, err := r.GetManifest(manifestID)
	if err != nil {
		t.Fatalf("GetManifest() error = %v", err)
	}
	if _, ok := m.Files["__inspect"]; !ok {
		t.Errorf("expected __inspect in manifest")
	}
}
