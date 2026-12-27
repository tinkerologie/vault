package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// mixedVerify is a real deduplicated Restore Point to which a classic virtual
// machine is added, as on a Deduplicated Destination.
type mixedVerify struct {
	d     *db.DB
	r     *Runner
	dedup db.RestorePoint // the deduplicated item alone
	vmDir string
	files map[string]string
}

func newMixedVerify(t *testing.T) mixedVerify {
	t.Helper()
	d, r, rp, storageDir := setupDedupVerifyFixture(t)
	m := mixedVerify{d: d, r: r, dedup: rp, vmDir: filepath.Join(storageDir, rp.StoragePath, "win11")}
	m.files = map[string]string{"vdisk0.qcow2": "the disk", "domain.xml": "<domain/>", "vm_meta.json": "{}"}
	m.restoreFiles(t)
	return m
}

func (m mixedVerify) restoreFiles(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll(m.vmDir, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, body := range m.files {
		if err := os.WriteFile(filepath.Join(m.vmDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// point returns the Restore Point with both items, as a backup records it.
func (m mixedVerify) point(checksums bool) db.RestorePoint {
	record := db.RestorePointRecord{
		BackupType: "full", ItemsDone: 2, Verified: checksums,
		ItemSizes:     map[string]int64{"src": 10, "win11": 19},
		ItemTypes:     map[string]string{"src": "folder", "win11": "vm"},
		ItemManifests: map[string]string{"src": hex.EncodeToString(m.dedup.ManifestID)},
		Checksums:     map[string]map[string]string{"win11": {}},
	}
	for name, body := range m.files {
		sum := sha256.Sum256([]byte(body))
		record.Checksums["win11"][name] = hex.EncodeToString(sum[:])
	}
	rp := m.dedup
	rp.Metadata = record.RestorePoint("mixed").Metadata
	return rp
}

func (m mixedVerify) verify(t *testing.T, rp db.RestorePoint, mode VerifyMode) db.VerifyRun {
	t.Helper()
	id, err := m.r.RunVerify(rp, mode)
	if err != nil {
		t.Fatal(err)
	}
	return waitForVerifyCompletion(t, m.d, id, 10*time.Second)
}

// A Restore Point with a deduplicated and a classic item passes Verification
// only when both were checked (#1080).
func TestVerifyChecksEveryItemOfAMixedRestorePoint(t *testing.T) {
	m := newMixedVerify(t)
	disk := filepath.Join(m.vmDir, "vdisk0.qcow2")
	for _, mode := range []VerifyMode{VerifyModeQuick, VerifyModeDeep} {
		t.Run(string(mode), func(t *testing.T) {
			alone := m.verify(t, m.dedup, mode)
			if alone.Status != "passed" || alone.FilesChecked == 0 {
				t.Fatalf("premise: the deduplicated item alone = %+v", alone)
			}

			wantBytes := alone.BytesRead
			if mode == VerifyModeDeep {
				for _, body := range m.files {
					wantBytes += int64(len(body))
				}
			}
			run := m.verify(t, m.point(true), mode)
			if run.Status != "passed" || run.FilesChecked != alone.FilesChecked+3 || run.BytesRead != wantBytes {
				t.Errorf("intact = %+v, want passed with %d checked and %d bytes", run, alone.FilesChecked+3, wantBytes)
			}

			if err := os.Remove(disk); err != nil {
				t.Fatal(err)
			}
			run = m.verify(t, m.point(true), mode)
			if run.Status != "failed" || run.FilesFailed != 1 || !strings.Contains(run.ErrorSummary, "win11/vdisk0.qcow2") {
				t.Errorf("missing file = %+v, want failed naming it", run)
			}
			m.restoreFiles(t)

			// As for a Restore Point with only classic items, a file with no
			// recorded checksum cannot be checked.
			run = m.verify(t, m.point(false), mode)
			if run.Status != "failed" || !strings.Contains(run.ErrorSummary, "win11: no recorded file checksums") {
				t.Errorf("no checksums = %+v, want failed naming win11", run)
			}
		})
	}

	if err := os.WriteFile(disk, []byte("bit rot!"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := m.verify(t, m.point(true), VerifyModeDeep)
	if run.Status != "failed" || run.FilesFailed != 1 || !strings.Contains(run.ErrorSummary, "win11/vdisk0.qcow2: checksum mismatch") {
		t.Errorf("damaged file = %+v, want failed naming it", run)
	}
	m.restoreFiles(t)
}

// Damage to both kinds is reported together.
func TestVerifyReportsBothKindsOfDamage(t *testing.T) {
	m := newMixedVerify(t)
	rp := m.point(true)
	if err := os.Remove(filepath.Join(m.vmDir, "domain.xml")); err != nil {
		t.Fatal(err)
	}
	// Both the manifest and the data are in packs, so this stops the check of
	// the deduplicated item before it starts.
	packs := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(m.vmDir))), "_vault", "packs")
	if err := os.Rename(packs, packs+".gone"); err != nil {
		t.Fatal(err)
	}
	run := m.verify(t, rp, VerifyModeQuick)
	if run.Status != "failed" || !strings.Contains(run.ErrorSummary, "walking manifest closure") || !strings.Contains(run.ErrorSummary, "win11/domain.xml") {
		t.Errorf("run = %+v, want both faults", run)
	}
}

// Verification of a mixed Restore Point starts, advances and completes once,
// with totals that cover both kinds.
func TestVerifyMixedRestorePointEvents(t *testing.T) {
	m := newMixedVerify(t)
	for i := range 7 {
		m.files["extra"+string(rune('0'+i))] = "x"
	}
	m.restoreFiles(t)
	events := charCaptureEvents(t, m.r.hub)
	rp := m.point(true)
	dest, err := m.d.GetStorageDestination(rp.StorageDestID)
	if err != nil {
		t.Fatal(err)
	}
	id := c458VerifyRow(t, m.d, rp.ID)
	m.r.runVerifyLoop(t.Context(), id, rp, VerifyModeQuick, dest, "")
	m.r.broadcast(map[string]any{"type": charSentinelEventType})
	<-events.done

	var started, completed int
	var total, last float64
	for _, e := range events.events {
		checked, _ := e["files_checked"].(float64)
		switch e["type"] {
		case "verify_started":
			started++
			total = e["files_total"].(float64)
		case "verify_progress":
			if checked < last || e["files_total"] != total {
				t.Errorf("progress %v after %v checked of %v", e, last, total)
			}
			last = checked
		case "verify_complete":
			completed++
			if checked != total || e["status"] != "passed" {
				t.Errorf("complete = %v, want all %v checked", e, total)
			}
		}
	}
	if started != 1 || completed != 1 || last < 10 {
		t.Errorf("started %d times, completed %d times, last progress %v", started, completed, last)
	}
}

// What a Restore Point cannot tell about an item decides between a failure and
// a warning. A Restore Point with only deduplicated items gets neither.
func TestVerifyItemsItCannotCheck(t *testing.T) {
	m := newMixedVerify(t)
	id := hex.EncodeToString(m.dedup.ManifestID)
	for name, tc := range map[string]struct {
		metadata, status, summary, warnings string
	}{
		"deduplicated only":   {`{"item_sizes":{"src":1},"item_manifests":{"src":"` + id + `"}}`, "passed", "", ""},
		"row ID and its item": {`{"item_sizes":{"src":1}}`, "passed", "", ""},
		// Restore refuses such a Restore Point too: the ID names no item.
		"row ID and two items": {`{"item_sizes":{"src":1,"win11":1}}`, "failed", "win11: invalid deduplicated manifest", ""},
		"unreadable checksums": {`{"item_manifests":{"src":"` + id + `"},"checksums":5}`, "failed", "parsing recorded checksums", ""},
		"older import that may hold a VM": {
			`{"imported":true,"item_manifests":{"src":"` + id + `"},"manifest_items":[{"name":"src","type":"folder"},{"name":"win11","type":"vm"}]}`,
			"passed", "", "win11: not checked",
		},
	} {
		t.Run(name, func(t *testing.T) {
			rp := m.dedup
			rp.Metadata = tc.metadata
			run := m.verify(t, rp, VerifyModeQuick)
			if run.Status != tc.status || !strings.Contains(run.ErrorSummary, tc.summary) || !strings.Contains(run.Warnings, tc.warnings) ||
				(tc.summary == "" && run.ErrorSummary != "") || (tc.warnings == "" && run.Warnings != "") {
				t.Errorf("run = %+v, want %s, summary %q, warnings %q", run, tc.status, tc.summary, tc.warnings)
			}
		})
	}
}
