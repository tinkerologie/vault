package migration

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

type captureBroadcaster struct {
	mu     sync.Mutex
	events []map[string]any
}

func (b *captureBroadcaster) Broadcast(msg []byte) {
	b.record(msg)
}

func (b *captureBroadcaster) BroadcastLossy(msg []byte) {
	b.record(msg)
}

func (b *captureBroadcaster) record(msg []byte) {
	var m map[string]any
	if err := json.Unmarshal(msg, &m); err == nil {
		b.mu.Lock()
		b.events = append(b.events, m)
		b.mu.Unlock()
	}
}

func (b *captureBroadcaster) snapshot() []map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]map[string]any, len(b.events))
	copy(out, b.events)
	return out
}

func findArtifactInSet(t *testing.T, sess SessionView, setName, name string) ArtifactView {
	t.Helper()
	for _, st := range sess.Sets {
		if setName != "" && st.SetName != setName {
			continue
		}
		for _, a := range st.Artifacts {
			if a.ArtifactName == name {
				return a
			}
		}
	}
	t.Fatalf("artifact %q (set=%q) not found in session", name, setName)
	return ArtifactView{}
}

func findArtifactByName(t *testing.T, sess SessionView, name string) ArtifactView {
	t.Helper()
	return findArtifactInSet(t, sess, "", name)
}

func TestRestoreArtifactAllSupportedTypesAndCompressions(t *testing.T) {
	database := openTestDB(t)
	fix := buildUpstreamFixture(t)
	beforeSnap := snapshotTree(t, fix.MainDest)

	bc := &captureBroadcaster{}
	svc := NewService(database,
		WithPluginCandidates([]PluginCandidate{{SourceKind: SourceKindAppdataBackup, ConfigPath: fix.ConfigPath}}),
		WithBroadcaster(bc),
	)

	ctx := context.Background()
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if _, err := svc.VerifySession(ctx, sess.ID, VerifyRequest{}); err != nil {
		t.Fatalf("VerifySession: %v", err)
	}
	// Import OK set so schedule has a Legacy History Job for JobRun history linkage.
	var okSetID int64
	for _, st := range sess.Sets {
		if st.SetName == "ab_20261206_153052" {
			okSetID = st.ID
			break
		}
	}
	if okSetID == 0 {
		t.Fatalf("OK set not found")
	}
	if _, err := svc.ImportSets(ctx, sess.ID, ImportRequest{SetIDs: []int64{okSetID}}); err != nil {
		t.Fatalf("ImportSets: %v", err)
	}
	sess, err = svc.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}

	cases := []struct {
		artifactName   string
		wantType       string
		wantExportOnly bool
		wantRelFile    string
		wantContent    string
	}{
		{
			artifactName:   "mosquitto.tar",
			wantType:       ArtifactTypeContainerArchive,
			wantExportOnly: false,
			wantRelFile:    filepath.Join("mnt", "user", "appdata", "mosquitto", "mosquitto.conf"),
			wantContent:    "listener 1883\n",
		},
		{
			artifactName:   "grafana.tar.gz",
			wantType:       ArtifactTypeContainerArchive,
			wantExportOnly: false,
			wantRelFile:    filepath.Join("mnt", "user", "appdata", "grafana", "grafana.ini"),
			wantContent:    "[server]\nhttp_port = 3000\n",
		},
		{
			artifactName:   "postgres.tar.zst",
			wantType:       ArtifactTypeContainerArchive,
			wantExportOnly: false,
			wantRelFile:    filepath.Join("mnt", "user", "appdata", "postgres", "PG_VERSION"),
			wantContent:    "16\n",
		},
		{
			artifactName:   "extra_files.tar.gz",
			wantType:       ArtifactTypeExtraFiles,
			wantExportOnly: false,
			wantRelFile:    filepath.Join("boot", "config", "custom.cfg"),
			wantContent:    "key=val\n",
		},
		{
			artifactName:   "my-grafana.xml",
			wantType:       ArtifactTypeTemplate,
			wantExportOnly: false,
			wantRelFile:    "my-grafana.xml",
			wantContent:    "<Container><Name>grafana</Name></Container>",
		},
		{
			artifactName:   "vm_meta.tgz",
			wantType:       ArtifactTypeVMMetadata,
			wantExportOnly: true,
			wantRelFile:    filepath.Join("etc", "libvirt", "qemu", "win11.xml"),
			wantContent:    "<domain><name>win11</name></domain>",
		},
		{
			artifactName:   "tower-v7.4.1-boot-backup-20261206-1531.zip",
			wantType:       ArtifactTypeFlashBackup,
			wantExportOnly: true,
			wantRelFile:    filepath.Join("config", "ident.cfg"),
			wantContent:    "NAME=tower\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.artifactName, func(t *testing.T) {
			art := findArtifactInSet(t, sess, "ab_20261206_153052", tc.artifactName)
			destDir := filepath.Join(t.TempDir(), "restore-target")

			res, err := svc.RestoreArtifact(ctx, sess.ID, art.ID, RestoreArtifactRequest{
				DestinationPath: destDir,
			})
			if err != nil {
				t.Fatalf("RestoreArtifact(%s): %v", tc.artifactName, err)
			}
			if res.ArtifactType != tc.wantType {
				t.Errorf("ArtifactType = %q, want %q", res.ArtifactType, tc.wantType)
			}
			if res.LegacySource != SourceKindAppdataBackup {
				t.Errorf("LegacySource = %q, want %q", res.LegacySource, SourceKindAppdataBackup)
			}
			if res.ExportOnly != tc.wantExportOnly {
				t.Errorf("ExportOnly = %v, want %v", res.ExportOnly, tc.wantExportOnly)
			}
			if res.FilesRestored < 1 || res.BytesRestored <= 0 {
				t.Errorf("unexpected restore counts: files=%d bytes=%d", res.FilesRestored, res.BytesRestored)
			}
			if len(res.WhatWasNotRestored) == 0 {
				t.Errorf("expected explicit WhatWasNotRestored disclaimers")
			}
			if res.JobRunID <= 0 {
				t.Errorf("expected persisted JobRunID > 0 for imported schedule, got %d", res.JobRunID)
			} else {
				run, err := database.GetJobRun(res.JobRunID)
				if err != nil {
					t.Fatalf("GetJobRun(%d): %v", res.JobRunID, err)
				}
				if run.RunType != "restore" || run.Status != "completed" || run.SizeBytes != res.BytesRestored {
					t.Errorf("unexpected JobRun: %+v", run)
				}
			}

			gotBytes, err := os.ReadFile(filepath.Join(destDir, tc.wantRelFile))
			if err != nil {
				t.Fatalf("expected restored file %s: %v", tc.wantRelFile, err)
			}
			if string(gotBytes) != tc.wantContent {
				t.Errorf("restored content = %q, want %q", string(gotBytes), tc.wantContent)
			}
		})
	}

	// Verify WebSocket progress events were emitted for restore operations.
	events := bc.snapshot()
	foundRestoreCompleted := false
	for _, ev := range events {
		if ev["type"] == "migration_progress" && ev["operation"] == "restore" && ev["status"] == "completed" {
			foundRestoreCompleted = true
			break
		}
	}
	if !foundRestoreCompleted {
		t.Errorf("expected migration_progress restore completed WS event, got %d events", len(events))
	}

	// Prove source directory was NEVER modified byte-for-byte.
	afterSnap := snapshotTree(t, fix.MainDest)
	if !reflect.DeepEqual(beforeSnap, afterSnap) {
		t.Errorf("source backup directory was modified during restore!")
	}
}

func TestRestoreArtifactRefusesUnsupportedTypes(t *testing.T) {
	database := openTestDB(t)
	fix := buildUpstreamFixture(t)
	svc := NewService(database, WithPluginCandidates([]PluginCandidate{{SourceKind: SourceKindAppdataBackup, ConfigPath: fix.ConfigPath}}))
	ctx := context.Background()

	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	unsupportedNames := []string{"config.json", "backup.log", "checksums.sha256", "my-romm.xml.bak-20261121"}
	for _, name := range unsupportedNames {
		art := findArtifactInSet(t, sess, "ab_20261206_153052", name)
		_, err := svc.RestoreArtifact(ctx, sess.ID, art.ID, RestoreArtifactRequest{
			DestinationPath: filepath.Join(t.TempDir(), "out"),
		})
		if !errors.Is(err, ErrUnsupportedArtifact) {
			t.Errorf("RestoreArtifact(%s) err = %v, want ErrUnsupportedArtifact", name, err)
		}
	}
}

func TestRestoreArtifactRefusesInvalidAndProtectedDestinations(t *testing.T) {
	database := openTestDB(t)
	fix := buildUpstreamFixture(t)
	svc := NewService(database, WithPluginCandidates([]PluginCandidate{{SourceKind: SourceKindAppdataBackup, ConfigPath: fix.ConfigPath}}))
	ctx := context.Background()

	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	art := findArtifactInSet(t, sess, "ab_20261206_153052", "mosquitto.tar")

	// Also build a symlink inside TempDir that points to /etc.
	symlinkBase := t.TempDir()
	evilLink := filepath.Join(symlinkBase, "link-to-etc")
	if err := os.Symlink("/etc", evilLink); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	badDests := []string{
		"",
		"   ",
		"relative/path",
		"/",
		"/etc",
		"/etc/vault-test",
		"/boot",
		"/boot/config",
		"/usr/local",
		filepath.Join(t.TempDir(), "a\nb"),
		evilLink,
		fix.MainDest,
		filepath.Join(fix.MainDest, "ab_20261206_153052"),
		filepath.Join(fix.MainDest, "ab_20261206_153052", "subdir"),
	}

	for _, dest := range badDests {
		_, err := svc.RestoreArtifact(ctx, sess.ID, art.ID, RestoreArtifactRequest{
			DestinationPath: dest,
		})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("RestoreArtifact(dest=%q) err = %v, want ErrInvalidInput", dest, err)
		}
	}
}

func TestRestoreArtifactRefusesHostileArchivesWithoutWriting(t *testing.T) {
	writeRawTarGz := func(t *testing.T, destPath string, entries []tar.Header, bodies map[string]string) {
		t.Helper()
		var buf bytes.Buffer
		gw := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gw)
		for i := range entries {
			h := entries[i]
			body := []byte(bodies[h.Name])
			if h.Typeflag == tar.TypeReg {
				h.Size = int64(len(body))
			}
			if err := tw.WriteHeader(&h); err != nil {
				t.Fatalf("WriteHeader: %v", err)
			}
			if len(body) > 0 {
				if _, err := tw.Write(body); err != nil {
					t.Fatalf("Write: %v", err)
				}
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatalf("tw.Close: %v", err)
		}
		if err := gw.Close(); err != nil {
			t.Fatalf("gw.Close: %v", err)
		}
		if err := os.WriteFile(destPath, buf.Bytes(), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	writeRawZip := func(t *testing.T, destPath string, add func(zw *zip.Writer)) {
		t.Helper()
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		add(zw)
		if err := zw.Close(); err != nil {
			t.Fatalf("zip.Close: %v", err)
		}
		if err := os.WriteFile(destPath, buf.Bytes(), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	tests := []struct {
		name     string
		fileName string
		build    func(t *testing.T, p string)
	}{
		{
			name:     "tar dotdot traversal",
			fileName: "evil.tar.gz",
			build: func(t *testing.T, p string) {
				writeRawTarGz(t, p, []tar.Header{
					{Name: "/mnt/user/appdata/ok.txt", Mode: 0o644, Typeflag: tar.TypeReg},
					{Name: "/mnt/../../../etc/pwned", Mode: 0o644, Typeflag: tar.TypeReg},
				}, map[string]string{
					"/mnt/user/appdata/ok.txt": "ok",
					"/mnt/../../../etc/pwned":  "bad",
				})
			},
		},
		{
			name:     "tar backslash traversal",
			fileName: "evil.tar.gz",
			build: func(t *testing.T, p string) {
				writeRawTarGz(t, p, []tar.Header{
					{Name: `mnt\..\evil.txt`, Mode: 0o644, Typeflag: tar.TypeReg},
				}, map[string]string{`mnt\..\evil.txt`: "bad"})
			},
		},
		{
			name:     "tar absolute symlink escape",
			fileName: "evil.tar.gz",
			build: func(t *testing.T, p string) {
				writeRawTarGz(t, p, []tar.Header{
					{Name: "/mnt/user/appdata/link", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
				}, nil)
			},
		},
		{
			name:     "tar relative symlink escape",
			fileName: "evil.tar.gz",
			build: func(t *testing.T, p string) {
				writeRawTarGz(t, p, []tar.Header{
					{Name: "/mnt/link", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "../../../etc/passwd"},
				}, nil)
			},
		},
		{
			name:     "tar hardlink escape",
			fileName: "evil.tar.gz",
			build: func(t *testing.T, p string) {
				writeRawTarGz(t, p, []tar.Header{
					{Name: "/mnt/hard", Mode: 0o644, Typeflag: tar.TypeLink, Linkname: "../../etc/passwd"},
				}, nil)
			},
		},
		{
			name:     "tar duplicate target",
			fileName: "evil.tar.gz",
			build: func(t *testing.T, p string) {
				writeRawTarGz(t, p, []tar.Header{
					{Name: "/mnt/dup.txt", Mode: 0o644, Typeflag: tar.TypeReg},
					{Name: "/mnt/dup.txt", Mode: 0o644, Typeflag: tar.TypeReg},
				}, map[string]string{"/mnt/dup.txt": "dup"})
			},
		},
		{
			name:     "tar fifo special node",
			fileName: "evil.tar.gz",
			build: func(t *testing.T, p string) {
				writeRawTarGz(t, p, []tar.Header{
					{Name: "/mnt/pipe", Mode: 0o644, Typeflag: tar.TypeFifo},
				}, nil)
			},
		},
		{
			name:     "zip dotdot traversal",
			fileName: "tower-v7.4.1-boot-backup-20261206-1531.zip",
			build: func(t *testing.T, p string) {
				writeRawZip(t, p, func(zw *zip.Writer) {
					w, _ := zw.Create("../escape.txt")
					_, _ = w.Write([]byte("bad"))
				})
			},
		},
		{
			name:     "zip absolute entry",
			fileName: "tower-v7.4.1-boot-backup-20261206-1531.zip",
			build: func(t *testing.T, p string) {
				writeRawZip(t, p, func(zw *zip.Writer) {
					w, _ := zw.Create("/boot/config/evil.cfg")
					_, _ = w.Write([]byte("bad"))
				})
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			database := openTestDB(t)
			srcRoot := filepath.Join(t.TempDir(), "backups")
			setDir := filepath.Join(srcRoot, "ab_20261206_153052")
			if err := os.MkdirAll(setDir, 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if err := os.WriteFile(filepath.Join(setDir, "backup.log"), []byte("ok\n"), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			tc.build(t, filepath.Join(setDir, tc.fileName))

			svc := NewService(database)
			ctx := context.Background()
			sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "manual", SourcePath: srcRoot})
			if err != nil {
				t.Fatalf("Discover: %v", err)
			}
			art := findArtifactByName(t, sess, tc.fileName)
			destDir := filepath.Join(t.TempDir(), "out")

			_, err = svc.RestoreArtifact(ctx, sess.ID, art.ID, RestoreArtifactRequest{
				DestinationPath: destDir,
			})
			if !errors.Is(err, ErrHostileArchive) {
				t.Fatalf("RestoreArtifact err = %v, want ErrHostileArchive", err)
			}
			// Verify nothing was written to destDir.
			if entries, readErr := os.ReadDir(destDir); readErr == nil && len(entries) > 0 {
				t.Errorf("expected no files written on hostile archive refusal, found %d entries", len(entries))
			}
		})
	}
}

func TestRestoreArtifactCollisionAndOverwrite(t *testing.T) {
	database := openTestDB(t)
	fix := buildUpstreamFixture(t)
	svc := NewService(database, WithPluginCandidates([]PluginCandidate{{SourceKind: SourceKindAppdataBackup, ConfigPath: fix.ConfigPath}}))
	ctx := context.Background()

	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// Test collision on template and on tar archive.
	for _, name := range []string{"my-grafana.xml", "grafana.tar.gz"} {
		art := findArtifactInSet(t, sess, "ab_20261206_153052", name)
		destDir := filepath.Join(t.TempDir(), "restore-dest")

		if _, err := svc.RestoreArtifact(ctx, sess.ID, art.ID, RestoreArtifactRequest{DestinationPath: destDir}); err != nil {
			t.Fatalf("initial restore %s: %v", name, err)
		}
		// Second restore without Overwrite must fail with ErrDestinationCollision.
		_, err := svc.RestoreArtifact(ctx, sess.ID, art.ID, RestoreArtifactRequest{DestinationPath: destDir})
		if !errors.Is(err, ErrDestinationCollision) {
			t.Errorf("second restore %s without overwrite err = %v, want ErrDestinationCollision", name, err)
		}
		// With Overwrite: true it must succeed.
		if _, err := svc.RestoreArtifact(ctx, sess.ID, art.ID, RestoreArtifactRequest{DestinationPath: destDir, Overwrite: true}); err != nil {
			t.Errorf("second restore %s with overwrite err = %v", name, err)
		}
	}
}

func TestRestoreArtifactIntegrityFailedAndUnverifiedAndSourceLoss(t *testing.T) {
	database := openTestDB(t)
	fix := buildUpstreamFixture(t)
	svc := NewService(database, WithPluginCandidates([]PluginCandidate{{SourceKind: SourceKindAppdataBackup, ConfigPath: fix.ConfigPath}}))
	ctx := context.Background()

	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// 1. Corrupt grafana.tar.gz after discovery (checksums.sha256 has original hash) -> must refuse on the fly!
	graf := findArtifactInSet(t, sess, "ab_20261206_153052", "grafana.tar.gz")
	grafPath := filepath.Join(fix.MainDest, "ab_20261206_153052", "grafana.tar.gz")
	if err := os.WriteFile(grafPath, []byte("corrupted-bytes"), 0o644); err != nil {
		t.Fatalf("corrupt grafana: %v", err)
	}
	_, err = svc.RestoreArtifact(ctx, sess.ID, graf.ID, RestoreArtifactRequest{
		DestinationPath: filepath.Join(t.TempDir(), "out"),
	})
	if !errors.Is(err, ErrIntegrityFailed) {
		t.Fatalf("corrupt artifact err = %v, want ErrIntegrityFailed", err)
	}
	// Verify DB now records integrity_status = failed.
	updatedArt, err := database.GetMigrationArtifact(ctx, graf.ID)
	if err != nil {
		t.Fatalf("GetMigrationArtifact: %v", err)
	}
	if updatedArt.IntegrityStatus != IntegrityStatusFailed {
		t.Errorf("IntegrityStatus = %q, want %q", updatedArt.IntegrityStatus, IntegrityStatusFailed)
	}
	// Calling again after status is already failed must also refuse with ErrIntegrityFailed.
	if _, err := svc.RestoreArtifact(ctx, sess.ID, graf.ID, RestoreArtifactRequest{
		DestinationPath: filepath.Join(t.TempDir(), "out2"),
	}); !errors.Is(err, ErrIntegrityFailed) {
		t.Fatalf("already-failed artifact err = %v, want ErrIntegrityFailed", err)
	}

	// 2. Unverified artifact (plainapp.tar has no checksum entry if we create a set without checksums.sha256)
	srcRoot := filepath.Join(t.TempDir(), "unverified-src")
	setDir := filepath.Join(srcRoot, "ab_20261206_160000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "backup.log"), []byte("ok\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	writeTarFixture(t, filepath.Join(setDir, "redis.tar.gz"), "gzip", map[string]string{
		"/mnt/user/appdata/redis/dump.rdb": "REDIS",
	})
	unvSess, err := svc.Discover(ctx, DiscoverRequest{Mode: "manual", SourcePath: srcRoot})
	if err != nil {
		t.Fatalf("Discover manual: %v", err)
	}
	redisArt := findArtifactByName(t, unvSess, "redis.tar.gz")
	res, err := svc.RestoreArtifact(ctx, unvSess.ID, redisArt.ID, RestoreArtifactRequest{
		DestinationPath: filepath.Join(t.TempDir(), "out-unverified"),
	})
	if err != nil {
		t.Fatalf("RestoreArtifact unverified: %v", err)
	}
	if res.UnverifiedWarning == "" {
		t.Errorf("expected UnverifiedWarning for artifact without checksum")
	}

	// 3. Source loss: delete redis.tar.gz -> must fail with ErrSourceUnavailable and mark unavailable in DB.
	if err := os.Remove(filepath.Join(setDir, "redis.tar.gz")); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	_, err = svc.RestoreArtifact(ctx, unvSess.ID, redisArt.ID, RestoreArtifactRequest{
		DestinationPath: filepath.Join(t.TempDir(), "out-missing"),
	})
	if !errors.Is(err, ErrSourceUnavailable) {
		t.Fatalf("missing source err = %v, want ErrSourceUnavailable", err)
	}
	afterLoss, err := database.GetMigrationArtifact(ctx, redisArt.ID)
	if err != nil {
		t.Fatalf("GetMigrationArtifact: %v", err)
	}
	if afterLoss.Available || afterLoss.IntegrityStatus != IntegrityStatusUnavailable {
		t.Errorf("expected unavailable after source loss, got available=%v status=%q", afterLoss.Available, afterLoss.IntegrityStatus)
	}
}

func TestRestoreArtifactCancellationAndSafeLinks(t *testing.T) {
	database := openTestDB(t)
	srcRoot := filepath.Join(t.TempDir(), "links-src")
	setDir := filepath.Join(srcRoot, "ab_20261206_170000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "backup.log"), []byte("ok\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Build a tar.gz with a regular file, a safe internal symlink, and a safe internal hardlink.
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	writeHdr := func(h tar.Header, body string) {
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(body))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatalf("WriteHeader %s: %v", h.Name, err)
		}
		if body != "" {
			if _, err := tw.Write([]byte(body)); err != nil {
				t.Fatalf("Write %s: %v", h.Name, err)
			}
		}
	}
	writeHdr(tar.Header{Name: "/mnt/user/appdata/app/", Mode: 0o755, Typeflag: tar.TypeDir}, "")
	writeHdr(tar.Header{Name: "/mnt/user/appdata/app/data.txt", Mode: 0o644, Typeflag: tar.TypeReg}, "hello-link")
	writeHdr(tar.Header{Name: "/mnt/user/appdata/app/sym.txt", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "data.txt"}, "")
	writeHdr(tar.Header{Name: "/mnt/user/appdata/app/hard.txt", Mode: 0o644, Typeflag: tar.TypeLink, Linkname: "/mnt/user/appdata/app/data.txt"}, "")
	_ = tw.Close()
	_ = gw.Close()
	if err := os.WriteFile(filepath.Join(setDir, "app.tar.gz"), buf.Bytes(), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	svc := NewService(database)
	ctx := context.Background()
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "manual", SourcePath: srcRoot})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	art := findArtifactByName(t, sess, "app.tar.gz")

	// Cancelled context must immediately return ErrOperationCancelled.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = svc.RestoreArtifact(cancelCtx, sess.ID, art.ID, RestoreArtifactRequest{
		DestinationPath: filepath.Join(t.TempDir(), "cancelled"),
	})
	if !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("cancelled restore err = %v, want ErrOperationCancelled", err)
	}

	// Normal restore of safe internal links must succeed.
	destDir := filepath.Join(t.TempDir(), "links-out")
	res, err := svc.RestoreArtifact(ctx, sess.ID, art.ID, RestoreArtifactRequest{DestinationPath: destDir})
	if err != nil {
		t.Fatalf("RestoreArtifact safe links: %v", err)
	}
	if res.FilesRestored < 1 {
		t.Errorf("expected FilesRestored >= 1, got %d", res.FilesRestored)
	}
	symTarget, err := os.Readlink(filepath.Join(destDir, "mnt", "user", "appdata", "app", "sym.txt"))
	if err != nil || symTarget != "data.txt" {
		t.Errorf("symlink target = %q, err = %v, want data.txt", symTarget, err)
	}
	hardData, err := os.ReadFile(filepath.Join(destDir, "mnt", "user", "appdata", "app", "hard.txt"))
	if err != nil || string(hardData) != "hello-link" {
		t.Errorf("hardlink content = %q, err = %v, want hello-link", string(hardData), err)
	}

	// Not-found session / artifact checks.
	if _, err := svc.RestoreArtifact(ctx, 999999, art.ID, RestoreArtifactRequest{DestinationPath: destDir}); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing session err = %v, want ErrNotFound", err)
	}
	if _, err := svc.RestoreArtifact(ctx, sess.ID, 999999, RestoreArtifactRequest{DestinationPath: destDir}); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing artifact err = %v, want ErrNotFound", err)
	}

	// Ensure WhatWasNotRestored mentions VM / flash disclaimers when called directly.
	if strings.Contains(strings.Join(res.WhatWasNotRestored, " "), "Docker") == false {
		t.Errorf("expected Docker disclaimer in WhatWasNotRestored: %v", res.WhatWasNotRestored)
	}

	// Overwrite safe links archive (covers symlink/hardlink overwrite & dir collision skip).
	if _, err := svc.RestoreArtifact(ctx, sess.ID, art.ID, RestoreArtifactRequest{DestinationPath: destDir, Overwrite: true}); err != nil {
		t.Fatalf("RestoreArtifact safe links overwrite: %v", err)
	}
}

func TestRestoreArtifactZipDirsSymlinksOverwriteAndEdgeCases(t *testing.T) {
	database := openTestDB(t)
	bc := &captureBroadcaster{}
	srcRoot := filepath.Join(t.TempDir(), "edge-src")
	setDir := filepath.Join(srcRoot, "ab_20261206_180000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "backup.log"), []byte("ok\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// 1. Flash ZIP with explicit directory, regular file, and safe internal symlink.
	zipPath := filepath.Join(setDir, "tower-v7.4.1-boot-backup-20261206-1800.zip")
	{
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		dirHdr := &zip.FileHeader{Name: "config/", Method: zip.Store}
		dirHdr.SetMode(0o755 | os.ModeDir)
		if _, err := zw.CreateHeader(dirHdr); err != nil {
			t.Fatal(err)
		}
		w, err := zw.Create("config/ident.cfg")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("NAME=tower\n"))

		symHdr := &zip.FileHeader{Name: "config/ident.link", Method: zip.Store}
		symHdr.SetMode(0o777 | os.ModeSymlink)
		sw, err := zw.CreateHeader(symHdr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = sw.Write([]byte("ident.cfg"))
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(zipPath, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Tar archive with hardlink to a non-existent target (passes preflight, fails during extraction -> exercises JobRun failed path).
	brokenHardlinkPath := filepath.Join(setDir, "brokenhard.tar.gz")
	{
		var buf bytes.Buffer
		gw := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gw)
		_ = tw.WriteHeader(&tar.Header{Name: "/mnt/user/appdata/app/hard.txt", Mode: 0o644, Typeflag: tar.TypeLink, Linkname: "/mnt/user/appdata/app/missing.txt"})
		_ = tw.Close()
		_ = gw.Close()
		if err := os.WriteFile(brokenHardlinkPath, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 3. Regular file that we later swap for a symlink on disk.
	writeTarFixture(t, filepath.Join(setDir, "swapped.tar.gz"), "gzip", map[string]string{
		"/mnt/user/appdata/swapped/a.txt": "ok",
	})

	svc := NewService(database, WithBroadcaster(bc))
	ctx := context.Background()
	sess, err := svc.Discover(ctx, DiscoverRequest{Mode: "manual", SourcePath: srcRoot})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if _, err := svc.ImportSets(ctx, sess.ID, ImportRequest{SetIDs: []int64{sess.Sets[0].ID}}); err != nil {
		t.Fatalf("ImportSets: %v", err)
	}

	// Restore ZIP with dirs + safe symlink, then collision check, then overwrite.
	zipArt := findArtifactByName(t, sess, "tower-v7.4.1-boot-backup-20261206-1800.zip")
	zipDest := filepath.Join(t.TempDir(), "zip-out")
	res, err := svc.RestoreArtifact(ctx, sess.ID, zipArt.ID, RestoreArtifactRequest{DestinationPath: zipDest})
	if err != nil {
		t.Fatalf("RestoreArtifact zip: %v", err)
	}
	if !res.ExportOnly || res.FilesRestored != 2 {
		t.Errorf("unexpected zip restore result: %+v", res)
	}
	linkTarget, err := os.Readlink(filepath.Join(zipDest, "config", "ident.link"))
	if err != nil || linkTarget != "ident.cfg" {
		t.Errorf("zip symlink = %q, err = %v", linkTarget, err)
	}
	if _, err := svc.RestoreArtifact(ctx, sess.ID, zipArt.ID, RestoreArtifactRequest{DestinationPath: zipDest}); !errors.Is(err, ErrDestinationCollision) {
		t.Errorf("zip collision err = %v, want ErrDestinationCollision", err)
	}
	if _, err := svc.RestoreArtifact(ctx, sess.ID, zipArt.ID, RestoreArtifactRequest{DestinationPath: zipDest, Overwrite: true}); err != nil {
		t.Errorf("zip overwrite err = %v", err)
	}

	// Broken hardlink triggers extraction failure + failed JobRun + failed WS event.
	brokenArt := findArtifactByName(t, sess, "brokenhard.tar.gz")
	if _, err := svc.RestoreArtifact(ctx, sess.ID, brokenArt.ID, RestoreArtifactRequest{DestinationPath: filepath.Join(t.TempDir(), "broken-out")}); err == nil {
		t.Fatalf("expected error restoring broken hardlink")
	}
	foundFailedWS := false
	for _, ev := range bc.snapshot() {
		if ev["type"] == "migration_progress" && ev["operation"] == "restore" && ev["status"] == "failed" {
			foundFailedWS = true
			break
		}
	}
	if !foundFailedWS {
		t.Errorf("expected failed migration_progress WS event")
	}

	// Swap source file for a symlink -> ErrHostileArchive.
	swappedArt := findArtifactByName(t, sess, "swapped.tar.gz")
	swappedPath := filepath.Join(setDir, "swapped.tar.gz")
	_ = os.Remove(swappedPath)
	if err := os.Symlink(filepath.Join(setDir, "backup.log"), swappedPath); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RestoreArtifact(ctx, sess.ID, swappedArt.ID, RestoreArtifactRequest{DestinationPath: filepath.Join(t.TempDir(), "swap-out")}); !errors.Is(err, ErrHostileArchive) {
		t.Errorf("symlink source err = %v, want ErrHostileArchive", err)
	}

	// Cross-session artifact ID mismatch -> ErrNotFound.
	otherSrc := filepath.Join(t.TempDir(), "other-src")
	if err := os.MkdirAll(otherSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	otherSess, err := svc.Discover(ctx, DiscoverRequest{Mode: "manual", SourcePath: otherSrc})
	if err != nil {
		t.Fatalf("Discover other: %v", err)
	}
	if _, err := svc.RestoreArtifact(ctx, otherSess.ID, zipArt.ID, RestoreArtifactRequest{DestinationPath: filepath.Join(t.TempDir(), "other-out")}); !errors.Is(err, ErrNotFound) {
		t.Errorf("cross-session artifact err = %v, want ErrNotFound", err)
	}
}

func TestRestoreHelpersErrorPaths(t *testing.T) {
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	if _, err := resolveLegacySourceKind("other"); !errors.Is(err, ErrUnsupportedArtifact) {
		t.Errorf("resolveLegacySourceKind err = %v, want ErrUnsupportedArtifact", err)
	}
	if len(whatWasNotRestoredForType("unknown")) != 0 {
		t.Errorf("expected empty disclaimers for unknown type")
	}
	if pathsOverlap("", "/tmp") || pathsOverlap("/tmp", "") {
		t.Errorf("pathsOverlap with empty string should be false")
	}

	// verifyFileSHA256 error & cancellation paths.
	if err := verifyFileSHA256(ctx, filepath.Join(t.TempDir(), "missing"), "abc"); err == nil {
		t.Errorf("expected error for missing file in verifyFileSHA256")
	}
	sampleFile := filepath.Join(t.TempDir(), "sample.bin")
	_ = os.WriteFile(sampleFile, []byte("hello"), 0o644)
	if err := verifyFileSHA256(canceledCtx, sampleFile, "abc"); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("verifyFileSHA256 canceled err = %v, want ErrOperationCancelled", err)
	}

	// Open a pinned root for helper extraction tests.
	destDir := filepath.Join(t.TempDir(), "dest")
	root, _, err := openPinnedAlternateDestination(destDir, "", "")
	if err != nil {
		t.Fatalf("openPinnedAlternateDestination: %v", err)
	}
	defer root.Close()

	// extractTarToRoot error paths: missing file, bad compression, bad gzip, bad zstd, canceled ctx.
	if _, _, err := extractTarToRoot(ctx, filepath.Join(t.TempDir(), "nope.tar"), "none", true, root, false); err == nil {
		t.Errorf("expected error for missing tar")
	}
	if _, _, err := extractTarToRoot(ctx, sampleFile, "lz4", true, root, false); !errors.Is(err, ErrUnsupportedArtifact) {
		t.Errorf("unsupported compression err = %v, want ErrUnsupportedArtifact", err)
	}
	if _, _, err := extractTarToRoot(ctx, sampleFile, "gzip", true, root, false); err == nil {
		t.Errorf("expected error for invalid gzip")
	}
	badZstd := filepath.Join(t.TempDir(), "bad.zst")
	_ = os.WriteFile(badZstd, []byte("not-zstd"), 0o644)
	if _, _, err := extractTarToRoot(ctx, badZstd, "zstd", true, root, false); err == nil {
		t.Errorf("expected error for invalid zstd")
	}
	goodTar := filepath.Join(t.TempDir(), "good.tar")
	writeTarFixture(t, goodTar, "none", map[string]string{"/mnt/a.txt": "a"})
	if _, _, err := extractTarToRoot(canceledCtx, goodTar, "none", true, root, false); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("extractTarToRoot canceled err = %v, want ErrOperationCancelled", err)
	}

	// extractZipToRoot error paths: missing file, canceled ctx.
	if _, _, err := extractZipToRoot(ctx, filepath.Join(t.TempDir(), "nope.zip"), root, false); err == nil {
		t.Errorf("expected error for missing zip")
	}
	goodZip := filepath.Join(t.TempDir(), "good.zip")
	writeZipFixture(t, goodZip, map[string]string{"a.txt": "a"})
	if _, _, err := extractZipToRoot(canceledCtx, goodZip, root, false); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("extractZipToRoot canceled err = %v, want ErrOperationCancelled", err)
	}

	// copyTemplateToRoot error paths: bad component name, missing file.
	if _, _, err := copyTemplateToRoot(ctx, sampleFile, "../evil.xml", root, false); !errors.Is(err, ErrHostileArchive) {
		t.Errorf("copyTemplateToRoot bad name err = %v, want ErrHostileArchive", err)
	}
	if _, _, err := copyTemplateToRoot(ctx, filepath.Join(t.TempDir(), "missing.xml"), "a.xml", root, false); err == nil {
		t.Errorf("expected error for missing template")
	}

	// writeFileInRoot collision & cancellation paths.
	if _, err := writeFileInRoot(ctx, root, "dup.txt", strings.NewReader("v1"), 0o644, false); err != nil {
		t.Fatalf("writeFileInRoot initial: %v", err)
	}
	if _, err := writeFileInRoot(ctx, root, "dup.txt", strings.NewReader("v2"), 0o644, false); !errors.Is(err, ErrDestinationCollision) {
		t.Errorf("writeFileInRoot collision err = %v, want ErrDestinationCollision", err)
	}
	if _, err := writeFileInRoot(canceledCtx, root, "cancel.txt", strings.NewReader("data"), 0o644, false); !errors.Is(err, ErrOperationCancelled) {
		t.Errorf("writeFileInRoot canceled err = %v, want ErrOperationCancelled", err)
	}

	// openPinnedAlternateDestination error paths: file blocking MkdirAll and source overlap.
	blockerFile := filepath.Join(t.TempDir(), "blocker")
	_ = os.WriteFile(blockerFile, []byte("x"), 0o644)
	if _, _, err := openPinnedAlternateDestination(filepath.Join(blockerFile, "sub"), "", ""); err == nil {
		t.Errorf("expected error when file blocks MkdirAll")
	}
	overlapDir := filepath.Join(t.TempDir(), "overlap")
	if _, _, err := openPinnedAlternateDestination(overlapDir, overlapDir, ""); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("expected ErrInvalidInput on resolved overlap, got %v", err)
	}

	// copyTemplateToRoot collision path.
	if _, _, err := copyTemplateToRoot(ctx, sampleFile, "dup.txt", root, false); !errors.Is(err, ErrDestinationCollision) {
		t.Errorf("copyTemplateToRoot collision err = %v, want ErrDestinationCollision", err)
	}

	// extractTarToRoot edge cases: root dir skip, hostile member, bad symlink, bad hardlink, FIFO, parent dir blocked by file.
	writeSingleTar := func(name string, hdr tar.Header, body string) string {
		p := filepath.Join(t.TempDir(), name)
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		if hdr.Typeflag == tar.TypeReg {
			hdr.Size = int64(len(body))
		}
		_ = tw.WriteHeader(&hdr)
		if body != "" {
			_, _ = tw.Write([]byte(body))
		}
		_ = tw.Close()
		_ = os.WriteFile(p, buf.Bytes(), 0o644)
		return p
	}
	// Root dir entry is skipped cleanly.
	if _, _, err := extractTarToRoot(ctx, writeSingleTar("rootdir.tar", tar.Header{Name: "/", Mode: 0o755, Typeflag: tar.TypeDir}, ""), "none", true, root, false); err != nil {
		t.Errorf("extractTarToRoot root dir skip err = %v", err)
	}
	if _, _, err := extractTarToRoot(ctx, writeSingleTar("badpath.tar", tar.Header{Name: "../evil", Mode: 0o644, Typeflag: tar.TypeReg}, "x"), "none", true, root, false); !errors.Is(err, ErrHostileArchive) {
		t.Errorf("extractTarToRoot bad path err = %v", err)
	}
	if _, _, err := extractTarToRoot(ctx, writeSingleTar("badsym.tar", tar.Header{Name: "s", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}, ""), "none", true, root, false); !errors.Is(err, ErrHostileArchive) {
		t.Errorf("extractTarToRoot bad symlink err = %v", err)
	}
	if _, _, err := extractTarToRoot(ctx, writeSingleTar("badhard.tar", tar.Header{Name: "h", Mode: 0o644, Typeflag: tar.TypeLink, Linkname: "../evil"}, ""), "none", true, root, false); !errors.Is(err, ErrHostileArchive) {
		t.Errorf("extractTarToRoot bad hardlink err = %v", err)
	}
	if _, _, err := extractTarToRoot(ctx, writeSingleTar("fifo.tar", tar.Header{Name: "p", Mode: 0o644, Typeflag: tar.TypeFifo}, ""), "none", true, root, false); !errors.Is(err, ErrHostileArchive) {
		t.Errorf("extractTarToRoot fifo err = %v", err)
	}
	// Parent path blocked by existing regular file "dup.txt".
	if _, _, err := extractTarToRoot(ctx, writeSingleTar("blockeddir.tar", tar.Header{Name: "dup.txt/sub", Mode: 0o755, Typeflag: tar.TypeDir}, ""), "none", true, root, false); err == nil {
		t.Errorf("expected error when regular file blocks MkdirAll")
	}
	if _, _, err := extractTarToRoot(ctx, writeSingleTar("blockedfile.tar", tar.Header{Name: "dup.txt/child.txt", Mode: 0o644, Typeflag: tar.TypeReg}, "x"), "none", true, root, false); err == nil {
		t.Errorf("expected error when regular file blocks file parent")
	}
	if _, _, err := extractTarToRoot(ctx, writeSingleTar("blockedsym.tar", tar.Header{Name: "dup.txt/sym", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "a"}, ""), "none", true, root, false); err == nil {
		t.Errorf("expected error when regular file blocks symlink parent")
	}
	if _, _, err := extractTarToRoot(ctx, writeSingleTar("blockedhard.tar", tar.Header{Name: "dup.txt/hard", Mode: 0o644, Typeflag: tar.TypeLink, Linkname: "dup.txt"}, ""), "none", true, root, false); err == nil {
		t.Errorf("expected error when regular file blocks hardlink parent")
	}

	// extractZipToRoot edge cases: root dir skip, bad path, bad symlink, blocked parent/dir.
	writeCustomZip := func(name string, fn func(zw *zip.Writer)) string {
		p := filepath.Join(t.TempDir(), name)
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		fn(zw)
		_ = zw.Close()
		_ = os.WriteFile(p, buf.Bytes(), 0o644)
		return p
	}
	if _, _, err := extractZipToRoot(ctx, writeCustomZip("zroot.zip", func(zw *zip.Writer) {
		h := &zip.FileHeader{Name: "./", Method: zip.Store}
		h.SetMode(0o755 | os.ModeDir)
		_, _ = zw.CreateHeader(h)
	}), root, false); err != nil {
		t.Errorf("extractZipToRoot root skip err = %v", err)
	}
	if _, _, err := extractZipToRoot(ctx, writeCustomZip("zbad.zip", func(zw *zip.Writer) {
		w, _ := zw.Create("../evil.txt")
		_, _ = w.Write([]byte("x"))
	}), root, false); !errors.Is(err, ErrHostileArchive) {
		t.Errorf("extractZipToRoot bad path err = %v", err)
	}
	if _, _, err := extractZipToRoot(ctx, writeCustomZip("zbadsym.zip", func(zw *zip.Writer) {
		h := &zip.FileHeader{Name: "s", Method: zip.Store}
		h.SetMode(0o777 | os.ModeSymlink)
		w, _ := zw.CreateHeader(h)
		_, _ = w.Write([]byte("/etc/passwd"))
	}), root, false); !errors.Is(err, ErrHostileArchive) {
		t.Errorf("extractZipToRoot bad symlink err = %v", err)
	}
	if _, _, err := extractZipToRoot(ctx, writeCustomZip("zblockdir.zip", func(zw *zip.Writer) {
		h := &zip.FileHeader{Name: "dup.txt/sub/", Method: zip.Store}
		h.SetMode(0o755 | os.ModeDir)
		_, _ = zw.CreateHeader(h)
	}), root, false); err == nil {
		t.Errorf("expected error when regular file blocks zip dir")
	}
	if _, _, err := extractZipToRoot(ctx, writeCustomZip("zblocksym.zip", func(zw *zip.Writer) {
		h := &zip.FileHeader{Name: "dup.txt/sym", Method: zip.Store}
		h.SetMode(0o777 | os.ModeSymlink)
		w, _ := zw.CreateHeader(h)
		_, _ = w.Write([]byte("a"))
	}), root, false); err == nil {
		t.Errorf("expected error when regular file blocks zip symlink")
	}
	if _, _, err := extractZipToRoot(ctx, writeCustomZip("zblockfile.zip", func(zw *zip.Writer) {
		w, _ := zw.Create("dup.txt/file.txt")
		_, _ = w.Write([]byte("x"))
	}), root, false); err == nil {
		t.Errorf("expected error when regular file blocks zip file")
	}
}

var _ db.JobRun // ensure db package is referenced cleanly
