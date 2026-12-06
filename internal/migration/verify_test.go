package migration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordingBroadcaster struct {
	mu     sync.Mutex
	events []VerificationProgressEvent
	raw    []string
	onEmit func(VerificationProgressEvent)
}

func (b *recordingBroadcaster) record(msg []byte) {
	var ev VerificationProgressEvent
	_ = json.Unmarshal(msg, &ev)
	b.mu.Lock()
	b.events = append(b.events, ev)
	b.raw = append(b.raw, string(msg))
	cb := b.onEmit
	b.mu.Unlock()
	if cb != nil {
		cb(ev)
	}
}

func (b *recordingBroadcaster) Broadcast(msg []byte)      { b.record(msg) }
func (b *recordingBroadcaster) BroadcastLossy(msg []byte) { b.record(msg) }

func (b *recordingBroadcaster) snapshot() ([]VerificationProgressEvent, []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	evs := append([]VerificationProgressEvent(nil), b.events...)
	raw := append([]string(nil), b.raw...)
	return evs, raw
}

func TestVerifySessionUpstreamFormatsAndImmutability(t *testing.T) {
	fix := buildUpstreamFixture(t)
	beforeTree := snapshotTree(t, fix.RootDir)

	database := openTestDB(t)
	bc := &recordingBroadcaster{}
	svc := NewService(database,
		WithPluginCandidates([]PluginCandidate{{SourceKind: SourceKindAppdataBackup, ConfigPath: fix.ConfigPath}}),
		WithBroadcaster(bc),
	)

	sess, err := svc.Discover(context.Background(), DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// Before verification, available artifacts must start as "unchecked" and missing ones as "unavailable".
	okSet := findSet(t, sess.Sets, "ab_20261206_153052")
	for _, a := range okSet.Artifacts {
		if a.ArtifactName == "missing_container.tar.gz" {
			if a.IntegrityStatus != IntegrityStatusUnavailable {
				t.Fatalf("missing artifact initial status = %q, want %q", a.IntegrityStatus, IntegrityStatusUnavailable)
			}
			continue
		}
		if a.IntegrityStatus != IntegrityStatusUnchecked {
			t.Fatalf("artifact %s initial status = %q, want %q", a.ArtifactName, a.IntegrityStatus, IntegrityStatusUnchecked)
		}
	}

	// Verify synchronously across the whole session.
	res, err := svc.VerifySession(context.Background(), sess.ID, VerifyRequest{})
	if err != nil {
		t.Fatalf("VerifySession: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("expected status=completed, got %q", res.Status)
	}
	if res.Verified < 4 {
		t.Fatalf("expected at least 4 verified artifacts (.tar, .tar.gz, .tar.zst, .zip), got %d", res.Verified)
	}
	if res.Unverified == 0 {
		t.Fatalf("expected unverified artifacts (valid files without checksum entries), got 0")
	}
	if res.Unavailable < 1 {
		t.Fatalf("expected at least 1 unavailable artifact (missing_container.tar.gz), got %d", res.Unavailable)
	}
	if res.Failed != 0 {
		t.Fatalf("expected 0 failed artifacts on clean upstream fixture, got %d", res.Failed)
	}

	// Check individual artifact statuses in the OK set.
	okSetAfter := findSet(t, res.Session.Sets, "ab_20261206_153052")
	byName := make(map[string]ArtifactView, len(okSetAfter.Artifacts))
	for _, a := range okSetAfter.Artifacts {
		byName[a.ArtifactName] = a
	}

	// Checksummed archives must be "verified".
	for _, name := range []string{
		"mosquitto.tar",
		"grafana.tar.gz",
		"postgres.tar.zst",
		"tower-v7.4.1-boot-backup-20261206-1531.zip",
	} {
		a, ok := byName[name]
		if !ok {
			t.Fatalf("missing artifact %s", name)
		}
		if a.IntegrityStatus != IntegrityStatusVerified {
			t.Errorf("artifact %s status = %q (err=%q), want %q", name, a.IntegrityStatus, a.IntegrityError, IntegrityStatusVerified)
		}
		if a.VerifiedAt == nil {
			t.Errorf("artifact %s verified_at is nil", name)
		}
	}

	// Valid archives/files WITHOUT a checksum entry must be "unverified", NEVER "failed".
	for _, name := range []string{
		"extra_files.tar.gz",
		"vm_meta.tgz",
		"my-grafana.xml",
		"backup.log",
		"config.json",
		"checksums.sha256",
	} {
		a, ok := byName[name]
		if !ok {
			t.Fatalf("missing artifact %s", name)
		}
		if a.IntegrityStatus != IntegrityStatusUnverified {
			t.Errorf("artifact %s without checksum: status = %q (err=%q), want %q", name, a.IntegrityStatus, a.IntegrityError, IntegrityStatusUnverified)
		}
	}

	// Missing checksum-listed file must be "unavailable".
	if a := byName["missing_container.tar.gz"]; a.IntegrityStatus != IntegrityStatusUnavailable || a.Available {
		t.Errorf("missing_container.tar.gz = %+v, want unavailable/available=false", a)
	}

	// Summary counts must match persisted artifact states.
	if res.Session.Summary.ArtifactsVerified != res.Verified {
		t.Errorf("summary verified = %d, result = %d", res.Session.Summary.ArtifactsVerified, res.Verified)
	}
	if res.Session.Summary.ArtifactsUnverified != res.Unverified {
		t.Errorf("summary unverified = %d, result = %d", res.Session.Summary.ArtifactsUnverified, res.Unverified)
	}
	if res.Session.Summary.ArtifactsUnavailable != res.Unavailable {
		t.Errorf("summary unavailable = %d, result = %d", res.Session.Summary.ArtifactsUnavailable, res.Unavailable)
	}

	// Source files must remain byte-for-byte unchanged.
	afterTree := snapshotTree(t, fix.RootDir)
	if !reflect.DeepEqual(beforeTree, afterTree) {
		t.Fatalf("verification mutated source files!")
	}

	// Progress events must never leak secrets or hook script paths.
	evs, rawMsgs := bc.snapshot()
	if len(evs) == 0 {
		t.Fatalf("expected verification progress events")
	}
	for _, raw := range rawMsgs {
		if strings.Contains(raw, fix.HookSecret) || strings.Contains(raw, fix.ConfigSecret) {
			t.Fatalf("progress event leaked secret: %s", raw)
		}
	}
}

func TestVerifySessionChecksumMismatchCorruptArchivesAndSourceLoss(t *testing.T) {
	root := t.TempDir()
	setDir := filepath.Join(root, "ab_20261206_180000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Valid archive with matching checksum (must remain verified alongside failures).
	writeTarFixture(t, filepath.Join(setDir, "good.tar.gz"), "gzip", map[string]string{
		"/mnt/user/appdata/good/app.conf": "ok=1\n",
	})
	// Valid archive with WRONG checksum.
	writeTarFixture(t, filepath.Join(setDir, "badhash.tar.gz"), "gzip", map[string]string{
		"/mnt/user/appdata/badhash/app.conf": "tampered\n",
	})
	// Corrupt .tar.gz, .tar.zst, .tar, .zip, .xml, config.json.
	if err := os.WriteFile(filepath.Join(setDir, "corrupt_gz.tar.gz"), []byte("not-a-gzip-stream"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "corrupt_zst.tar.zst"), []byte("not-a-zstd-stream"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "corrupt_tar.tar"), []byte("truncated-tar-header-garbage-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "tower-flash-backup-20261206.zip"), []byte("not-a-zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "my-broken.xml"), []byte("<Container><unclosed>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "config.json"), []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	// File that will be deleted after discovery to test source loss.
	writeTarFixture(t, filepath.Join(setDir, "vanished.tar"), "none", map[string]string{
		"/mnt/user/appdata/vanished/a.txt": "bye",
	})
	// Symlink inside set.
	if err := os.Symlink("/etc/hosts", filepath.Join(setDir, "sym.tar.gz")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "backup.log"), []byte("done\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	checksums := strings.Join([]string{
		fmt.Sprintf("%s  good.tar.gz", sha256File(t, filepath.Join(setDir, "good.tar.gz"))),
		fmt.Sprintf("%s  badhash.tar.gz", strings.Repeat("0", 64)),
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(setDir, "checksums.sha256"), []byte(checksums), 0o644); err != nil {
		t.Fatal(err)
	}

	database := openTestDB(t)
	svc := NewService(database)
	sess, err := svc.Discover(context.Background(), DiscoverRequest{Mode: "manual", SourcePath: root})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// Simulate source loss after discovery.
	if err := os.Remove(filepath.Join(setDir, "vanished.tar")); err != nil {
		t.Fatal(err)
	}

	res, err := svc.VerifySession(context.Background(), sess.ID, VerifyRequest{})
	if err != nil {
		t.Fatalf("VerifySession: %v", err)
	}

	setView := findSet(t, res.Session.Sets, "ab_20261206_180000")
	byName := make(map[string]ArtifactView, len(setView.Artifacts))
	for _, a := range setView.Artifacts {
		byName[a.ArtifactName] = a
	}

	if got := byName["good.tar.gz"]; got.IntegrityStatus != IntegrityStatusVerified {
		t.Fatalf("good.tar.gz should remain verified despite sibling failures, got %+v", got)
	}
	for _, failName := range []string{
		"badhash.tar.gz",
		"corrupt_gz.tar.gz",
		"corrupt_zst.tar.zst",
		"corrupt_tar.tar",
		"tower-flash-backup-20261206.zip",
		"my-broken.xml",
		"config.json",
		"sym.tar.gz",
	} {
		got := byName[failName]
		if got.IntegrityStatus != IntegrityStatusFailed {
			t.Errorf("%s status = %q, want %q", failName, got.IntegrityStatus, IntegrityStatusFailed)
		}
		if got.IntegrityError == "" {
			t.Errorf("%s expected non-empty IntegrityError", failName)
		}
	}
	if got := byName["vanished.tar"]; got.IntegrityStatus != IntegrityStatusUnavailable || got.Available {
		t.Errorf("vanished.tar = %+v, want unavailable/available=false", got)
	}
	if !res.Session.NeedsAttention {
		t.Errorf("expected NeedsAttention=true when artifacts failed or are unavailable")
	}
}

func TestVerifySessionBackgroundProgressCancelAndResume(t *testing.T) {
	root := t.TempDir()
	setDir := filepath.Join(root, "ab_20261206_190000")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var sumLines []string
	for i := 1; i <= 6; i++ {
		name := fmt.Sprintf("app%d.tar.gz", i)
		writeTarFixture(t, filepath.Join(setDir, name), "gzip", map[string]string{
			fmt.Sprintf("/mnt/user/appdata/app%d/data.txt", i): strings.Repeat("x", 4096),
		})
		sumLines = append(sumLines, fmt.Sprintf("%s  %s", sha256File(t, filepath.Join(setDir, name)), name))
	}
	if err := os.WriteFile(filepath.Join(setDir, "backup.log"), []byte("done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(setDir, "checksums.sha256"), []byte(strings.Join(sumLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	database := openTestDB(t)
	var cancelOnce sync.Once
	bc := &recordingBroadcaster{}
	svc := NewService(database, WithBroadcaster(bc), WithVerifyConcurrency(1))

	sess, err := svc.Discover(context.Background(), DiscoverRequest{Mode: "manual", SourcePath: root})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// Cancel as soon as 2 items complete in background verification.
	doneCh := make(chan VerificationProgressEvent, 1)
	bc.onEmit = func(ev VerificationProgressEvent) {
		if ev.Status == "running" && ev.Completed >= 2 {
			cancelOnce.Do(func() {
				_, _ = svc.CancelOperation(context.Background(), sess.ID)
			})
		}
		if ev.Status == "cancelled" || ev.Status == "completed" {
			select {
			case doneCh <- ev:
			default:
			}
		}
	}

	bgRes, err := svc.VerifySession(context.Background(), sess.ID, VerifyRequest{Background: true})
	if err != nil {
		t.Fatalf("VerifySession(background): %v", err)
	}
	if !bgRes.Background || bgRes.Status != "running" {
		t.Fatalf("expected background running response, got %+v", bgRes)
	}

	select {
	case ev := <-doneCh:
		if ev.Status != "cancelled" && ev.Status != "completed" {
			t.Fatalf("unexpected terminal event: %+v", ev)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for background verification to finish")
	}

	// Wait for background goroutine cleanup.
	svc.WaitBackground()

	// Resume verification: already-verified artifacts must be skipped, remaining checked.
	bc.onEmit = nil
	resumed, err := svc.VerifySession(context.Background(), sess.ID, VerifyRequest{})
	if err != nil {
		t.Fatalf("resume VerifySession: %v", err)
	}
	if resumed.Status != "completed" {
		t.Fatalf("expected resumed status=completed, got %q", resumed.Status)
	}
	if resumed.Skipped < 2 {
		t.Fatalf("expected resume to skip already-verified artifacts (>=2), got skipped=%d", resumed.Skipped)
	}

	// Calling VerifySession again without Force skips everything.
	noop, err := svc.VerifySession(context.Background(), sess.ID, VerifyRequest{})
	if err != nil {
		t.Fatalf("second VerifySession: %v", err)
	}
	if noop.Processed != 0 || noop.Skipped == 0 {
		t.Fatalf("expected all already-verified artifacts skipped, got processed=%d skipped=%d", noop.Processed, noop.Skipped)
	}

	// Force=true re-verifies every artifact.
	forced, err := svc.VerifySession(context.Background(), sess.ID, VerifyRequest{Force: true})
	if err != nil {
		t.Fatalf("forced VerifySession: %v", err)
	}
	if forced.Skipped != 0 || forced.Processed == 0 {
		t.Fatalf("expected Force=true to re-verify all artifacts, got processed=%d skipped=%d", forced.Processed, forced.Skipped)
	}
}

func TestVerifySessionFilteringAndErrors(t *testing.T) {
	fix := buildUpstreamFixture(t)
	database := openTestDB(t)
	svc := NewService(database, WithPluginCandidates([]PluginCandidate{
		{SourceKind: SourceKindAppdataBackup, ConfigPath: fix.ConfigPath},
	}))

	if _, err := svc.VerifySession(context.Background(), 99999, VerifyRequest{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown session, got %v", err)
	}

	sess, err := svc.Discover(context.Background(), DiscoverRequest{Mode: "auto"})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// Unknown set ID -> ErrNotFound.
	if _, err := svc.VerifySession(context.Background(), sess.ID, VerifyRequest{SetIDs: []int64{99999}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown set_id, got %v", err)
	}
	// Unknown artifact ID -> ErrNotFound.
	if _, err := svc.VerifySession(context.Background(), sess.ID, VerifyRequest{ArtifactIDs: []int64{99999}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown artifact_id, got %v", err)
	}

	// Verify a single artifact by ID.
	okSet := findSet(t, sess.Sets, "ab_20261206_153052")
	var mosquittoID int64
	for _, a := range okSet.Artifacts {
		if a.ArtifactName == "mosquitto.tar" {
			mosquittoID = a.ID
			break
		}
	}
	res, err := svc.VerifySession(context.Background(), sess.ID, VerifyRequest{ArtifactIDs: []int64{mosquittoID}})
	if err != nil {
		t.Fatalf("VerifySession single artifact: %v", err)
	}
	if res.Total != 1 || res.Verified != 1 {
		t.Fatalf("expected total=1 verified=1, got total=%d verified=%d", res.Total, res.Verified)
	}

	// Verify a single set by ID.
	resultSet, err := svc.VerifySession(context.Background(), sess.ID, VerifyRequest{SetIDs: []int64{okSet.ID}})
	if err != nil {
		t.Fatalf("VerifySession single set: %v", err)
	}
	if resultSet.Skipped < 1 {
		t.Fatalf("expected previously verified mosquitto.tar to be skipped, got skipped=%d", resultSet.Skipped)
	}

	// Pre-cancelled context returns ErrOperationCancelled.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := svc.VerifySession(cancelCtx, sess.ID, VerifyRequest{}); !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("expected ErrOperationCancelled for cancelled ctx, got %v", err)
	}
}

func findSet(t *testing.T, sets []SetView, name string) SetView {
	t.Helper()
	for _, s := range sets {
		if s.SetName == name {
			return s
		}
	}
	t.Fatalf("set %q not found", name)
	return SetView{}
}
