package handlers

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

func TestVerifyRestorePoint_WithPassphrase(t *testing.T) {
	t.Parallel()
	const (
		backupPass = "replica-backup-secret-pass"
		wrongPass  = "wrong-explicit-api-pass"
		digestRef  = "docker.io/library/nginx@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)

	h, d := newJobHandlerDB(t)
	// Configure a DIFFERENT global host passphrase to simulate an encrypted
	// replica or key-rotated backup.
	if err := d.SetSetting("encryption_passphrase", "different-host-pass"); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	destCfg, _ := json.Marshal(map[string]string{"path": root})
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name:   "verify-pass-dest",
		Type:   "local",
		Config: string(destCfg),
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{
		Name:                     "verify-pass-job",
		StorageDestID:            destID,
		BackupTypeChain:          "full",
		Enabled:                  true,
		Compression:              "none",
		Encryption:               "age",
		ContainerMode:            "one_by_one",
		ContainerImageDigestOnly: true,
		VerifyBackup:             true,
	})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "completed", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}

	sealBytes := func(plain []byte) []byte {
		t.Helper()
		rc, err := crypto.EncryptReader(backupPass, bytes.NewReader(plain))
		if err != nil {
			t.Fatal(err)
		}
		out, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	refJSON, err := json.Marshal(engine.ContainerImageRef{
		Version:     engine.ContainerImageRefVersion,
		Disposition: engine.ImageDispositionDigest,
		Image:       "nginx:1.27",
		Digest:      digestRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	encCfg := sealBytes([]byte(`{"Name":"/app","Config":{"Image":"nginx:1.27"}}`))
	encRef := sealBytes(refJSON)

	itemDir := filepath.Join(root, "verify-pass-job", "run1", "app")
	if err := os.MkdirAll(itemDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(itemDir, "config.json.age"), encCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(itemDir, engine.ContainerImageRefFile+".age"), encRef, 0o600); err != nil {
		t.Fatal(err)
	}

	shaHex := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	metaBytes, err := json.Marshal(map[string]any{
		"items":              1,
		"item_sizes":         map[string]int64{"app": int64(len(encCfg) + len(encRef))},
		"item_types":         map[string]string{"app": "container"},
		"item_image_formats": map[string]string{"app": db.ImageFormatDigest},
		"item_image_digests": map[string]string{"app": digestRef},
		"checksums": map[string]map[string]string{
			"app": {
				"config.json.age":                     shaHex(encCfg),
				engine.ContainerImageRefFile + ".age": shaHex(encRef),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rpID, err := d.CreateRestorePoint(db.RestorePoint{
		JobRunID:      runID,
		JobID:         jobID,
		StorageDestID: destID,
		BackupType:    "full",
		StoragePath:   "verify-pass-job/run1",
		Metadata:      string(metaBytes),
		SizeBytes:     int64(len(encCfg) + len(encRef)),
	})
	if err != nil {
		t.Fatal(err)
	}

	triggerAndWait := func(payload string) (int, string, db.VerifyRun) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs/1/restore-points/1/verify", strings.NewReader(payload))
		req = withURLParams(req, "id", strconv.FormatInt(jobID, 10), "rpid", strconv.FormatInt(rpID, 10))
		w := httptest.NewRecorder()
		h.VerifyRestorePoint(w, req)
		if w.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202; body: %s", w.Code, w.Body.String())
		}
		var resp struct {
			VerifyRunID int64 `json:"verify_run_id"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			vr, err := d.GetVerifyRun(resp.VerifyRunID)
			if err == nil && vr.Status != "running" {
				return w.Code, w.Body.String(), vr
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("verify run %d did not complete in time", resp.VerifyRunID)
		return 0, "", db.VerifyRun{}
	}

	// 1. Correct explicit passphrase succeeds and never echoes passphrase in HTTP body.
	_, bodyOK, vrOK := triggerAndWait(`{"mode":"deep","passphrase":"` + backupPass + `"}`)
	if strings.Contains(bodyOK, backupPass) {
		t.Fatalf("response echoed passphrase: %s", bodyOK)
	}
	if vrOK.Status != "passed" || vrOK.FilesFailed != 0 || vrOK.Warnings != "" {
		t.Fatalf("correct explicit passphrase: status=%q failed=%d summary=%q warnings=%q", vrOK.Status, vrOK.FilesFailed, vrOK.ErrorSummary, vrOK.Warnings)
	}

	// 2. Wrong explicit passphrase fails and never leaks passphrase.
	_, bodyWrong, vrWrong := triggerAndWait(`{"mode":"deep","passphrase":"` + wrongPass + `"}`)
	if strings.Contains(bodyWrong, wrongPass) {
		t.Fatalf("response echoed wrong passphrase: %s", bodyWrong)
	}
	if vrWrong.Status != "failed" || vrWrong.FilesFailed == 0 {
		t.Fatalf("wrong explicit passphrase: status=%q failed=%d, want failed", vrWrong.Status, vrWrong.FilesFailed)
	}
	if strings.Contains(vrWrong.ErrorSummary, wrongPass) || strings.Contains(vrWrong.ErrorSummary, backupPass) {
		t.Fatalf("error summary leaked passphrase: %q", vrWrong.ErrorSummary)
	}

	// 3. Omitting passphrase with a different host global passphrase passes locked (ciphertext verified)
	// and persists the warning so GetVerifyRun and verify-runs history APIs expose it (#665).
	_, _, vrLocked := triggerAndWait(`{"mode":"quick"}`)
	if vrLocked.Status != "passed" || vrLocked.FilesFailed != 0 {
		t.Fatalf("locked default verify: status=%q failed=%d summary=%q, want passed", vrLocked.Status, vrLocked.FilesFailed, vrLocked.ErrorSummary)
	}
	if !strings.Contains(vrLocked.Warnings, "locked") {
		t.Fatalf("locked default verify warnings = %q, want locked warning persisted", vrLocked.Warnings)
	}
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/jobs/1/verify-runs/1", nil)
	getReq = withURLParams(getReq, "id", strconv.FormatInt(jobID, 10), "vrid", strconv.FormatInt(vrLocked.ID, 10))
	getW := httptest.NewRecorder()
	h.GetVerifyRun(getW, getReq)
	if getW.Code != http.StatusOK || !strings.Contains(getW.Body.String(), `"warnings"`) || !strings.Contains(getW.Body.String(), "locked") {
		t.Fatalf("GetVerifyRun(%d) = %d %s, want warnings field with locked note", vrLocked.ID, getW.Code, getW.Body.String())
	}
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/jobs/1/restore-points/1/verify-runs", nil)
	listReq = withURLParams(listReq, "id", strconv.FormatInt(jobID, 10), "rpid", strconv.FormatInt(rpID, 10))
	listW := httptest.NewRecorder()
	h.ListRestorePointVerifyRuns(listW, listReq)
	if listW.Code != http.StatusOK || !strings.Contains(listW.Body.String(), `"warnings"`) || !strings.Contains(listW.Body.String(), "locked") {
		t.Fatalf("ListRestorePointVerifyRuns = %d %s, want warnings field with locked note", listW.Code, listW.Body.String())
	}
}
