package handlers

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/ws"
)

type flashHandlerFixture struct {
	h      *FlashExportHandler
	jobs   *JobHandler
	db     *db.DB
	runner *runner.Runner
	jobID  int64
	itemID int64
	point  db.RestorePoint
}

// newFlashHandlerFixture backs up a folder laid out like a boot drive and
// marks its Job item with the flash preset: a legacy Flash Drive Restore
// Point. metadataScope, when set, records that scope on the point.
func newFlashHandlerFixture(t *testing.T, files map[string]string, metadataScope string) flashHandlerFixture {
	t.Helper()
	d := newTestDB(t)
	hub := ws.NewHub()
	go hub.Run()
	r := runner.New(d, hub, bytes.Repeat([]byte{0xab}, 32))
	source := t.TempDir()
	for name, body := range files {
		p := filepath.Join(source, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	destID := seedStorageDest(t, d)
	jobID, err := d.CreateJob(db.Job{Name: "flash-" + nextUnique(), StorageDestID: destID, BackupTypeChain: "full", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := json.Marshal(map[string]any{"path": source})
	itemID, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "Flash Drive", Settings: string(settings)})
	if err != nil {
		t.Fatal(err)
	}
	r.RunJob(jobID)
	rps, err := d.ListRestorePoints(jobID)
	if err != nil || len(rps) != 1 {
		t.Fatalf("restore points = %v, %v", rps, err)
	}
	if err := d.UpdateJobItemSettings(itemID, `{"path":"/boot","preset":"flash"}`); err != nil {
		t.Fatal(err)
	}
	point := rps[0]
	if metadataScope != "" {
		var meta map[string]any
		_ = json.Unmarshal([]byte(point.Metadata), &meta)
		meta["flash_items"] = map[string]any{"Flash Drive": map[string]any{"flash_scope": metadataScope}}
		b, _ := json.Marshal(meta)
		if _, err := d.Exec(`UPDATE restore_points SET metadata = ? WHERE id = ?`, string(b), point.ID); err != nil {
			t.Fatal(err)
		}
		point.Metadata = string(b)
	}
	h := NewFlashExportHandler(d, r)
	h.hostname = func() (string, error) { return "My Tower", nil }
	jobs := NewJobHandler(d, r, func() error { return nil }, nil)
	return flashHandlerFixture{h: h, jobs: jobs, db: d, runner: r, jobID: jobID, itemID: itemID, point: point}
}

func (f flashHandlerFixture) post(handler http.HandlerFunc, rpID int64, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req = withURLParam(req, "id", fmt.Sprint(rpID))
	w := httptest.NewRecorder()
	handler(w, req)
	return w
}

func zipEntries(t *testing.T, data []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("not a ZIP: %v", err)
	}
	out := map[string]string{}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		out[f.Name] = string(b)
	}
	return out
}

var flashBoot = map[string]string{
	"bzimage":               "kernel",
	"bzroot":                "root",
	"syslinux/syslinux.cfg": "label",
	"config/super.dat":      "slots",
	"config/disk.cfg":       "startArray=\"yes\"\nspindownDelay=\"0\"\n",
}

func TestFlashZIPFullScopeIsBootableLayout(t *testing.T) {
	f := newFlashHandlerFixture(t, flashBoot, "")
	w := f.post(f.h.FlashZIP, f.point.ID, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/zip" {
		t.Errorf("Content-Type = %q", ct)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Error("ZIP of /boot/config secrets must not be cached")
	}
	_, params, err := mime.ParseMediaType(w.Header().Get("Content-Disposition"))
	if err != nil || !regexp.MustCompile(`^my_tower-boot-backup-\d{8}-\d{4}\.zip$`).MatchString(params["filename"]) {
		t.Errorf("filename = %q (%v)", params["filename"], err)
	}
	got := zipEntries(t, w.Body.Bytes())
	for name, body := range flashBoot {
		want := body
		if name == "config/disk.cfg" {
			want = "startArray=\"no\"\nspindownDelay=\"0\"\n"
		}
		if got[name] != want {
			t.Errorf("%s = %q, want %q", name, got[name], want)
		}
	}
	if len(got) != len(flashBoot) {
		t.Errorf("entries = %v", got)
	}

	// The safeguard is off on request, and the stored point was never changed.
	w = f.post(f.h.FlashZIP, f.point.ID, `{"disable_autostart":false}`)
	if got := zipEntries(t, w.Body.Bytes())["config/disk.cfg"]; got != flashBoot["config/disk.cfg"] {
		t.Errorf("disable_autostart=false disk.cfg = %q", got)
	}
}

func TestFlashZIPConfigScopeUsesConfigPrefix(t *testing.T) {
	f := newFlashHandlerFixture(t, map[string]string{"disk.cfg": "startArray=\"yes\"\n", "ident.cfg": "NAME=x"}, "config")
	w := f.post(f.h.FlashZIP, f.point.ID, `{"item":"Flash Drive"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	_, params, _ := mime.ParseMediaType(w.Header().Get("Content-Disposition"))
	if !regexp.MustCompile(`^my_tower-flash-config-\d{8}-\d{4}\.zip$`).MatchString(params["filename"]) {
		t.Errorf("filename = %q", params["filename"])
	}
	got := zipEntries(t, w.Body.Bytes())
	if got["config/disk.cfg"] != "startArray=\"no\"\n" || got["config/ident.cfg"] != "NAME=x" || len(got) != 2 {
		t.Errorf("entries = %v", got)
	}
}

func TestFlashZIPSelectiveAndSingleFile(t *testing.T) {
	f := newFlashHandlerFixture(t, flashBoot, "")
	w := f.post(f.h.FlashZIP, f.point.ID, `{"paths":["config"]}`)
	got := zipEntries(t, w.Body.Bytes())
	if len(got) != 2 || got["config/disk.cfg"] != "startArray=\"no\"\nspindownDelay=\"0\"\n" {
		t.Errorf("selective ZIP = %v", got)
	}

	w = f.post(f.h.FlashFile, f.point.ID, `{"path":"config/disk.cfg"}`)
	if w.Code != http.StatusOK || w.Body.String() != "startArray=\"no\"\nspindownDelay=\"0\"\n" {
		t.Fatalf("single file: %d %q", w.Code, w.Body)
	}
	if _, params, _ := mime.ParseMediaType(w.Header().Get("Content-Disposition")); params["filename"] != "disk.cfg" {
		t.Errorf("filename = %q", params["filename"])
	}
	w = f.post(f.h.FlashFile, f.point.ID, `{"path":"/bzimage"}`)
	if w.Code != http.StatusOK || w.Body.String() != "kernel" {
		t.Fatalf("bzimage: %d %q", w.Code, w.Body)
	}
	w = f.post(f.h.FlashFile, f.point.ID, `{"path":"missing.cfg"}`)
	if w.Code != http.StatusNotFound {
		t.Errorf("missing file = %d", w.Code)
	}
	w = f.post(f.h.FlashFile, f.point.ID, `{"path":"config"}`)
	if w.Code != http.StatusNotFound {
		t.Errorf("directory as file = %d", w.Code)
	}
}

func TestFlashExportRejectsBadRequests(t *testing.T) {
	f := newFlashHandlerFixture(t, flashBoot, "")
	cases := []struct {
		name    string
		handler http.HandlerFunc
		rp      int64
		body    string
		want    int
	}{
		{"unknown field", f.h.FlashZIP, f.point.ID, `{"nope":1}`, 400},
		{"trailing data", f.h.FlashZIP, f.point.ID, `{} {}`, 400},
		{"wrong type", f.h.FlashZIP, f.point.ID, `{"disable_autostart":"yes"}`, 400},
		{"traversal", f.h.FlashZIP, f.point.ID, `{"paths":["../etc"]}`, 400},
		{"control char", f.h.FlashZIP, f.point.ID, `{"paths":["a\nb"]}`, 400},
		{"path on zip", f.h.FlashZIP, f.point.ID, `{"path":"bzimage"}`, 400},
		{"paths on file", f.h.FlashFile, f.point.ID, `{"paths":["bzimage"]}`, 400},
		{"no file path", f.h.FlashFile, f.point.ID, `{}`, 400},
		{"file traversal", f.h.FlashFile, f.point.ID, `{"path":"config/../../x"}`, 400},
		{"missing point", f.h.FlashZIP, 9999, ``, 404},
		{"not flash item", f.h.FlashZIP, f.point.ID, `{"item":"other"}`, 400},
	}
	for _, c := range cases {
		if w := f.post(c.handler, c.rp, c.body); w.Code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, w.Code, w.Body, c.want)
		}
	}
	big := `{"paths":[` + strings.Repeat(`"a",`, maxFlashExportPaths) + `"a"]}`
	if w := f.post(f.h.FlashZIP, f.point.ID, big); w.Code != http.StatusBadRequest {
		t.Errorf("too many paths = %d", w.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	w := httptest.NewRecorder()
	f.h.FlashZIP(w, withURLParam(req, "id", "abc"))
	if w.Code != http.StatusBadRequest {
		t.Errorf("bad id = %d", w.Code)
	}
}

func TestFlashZIPRefusesPointsWithoutAFlashBackup(t *testing.T) {
	f := newFlashHandlerFixture(t, flashBoot, "")
	if err := f.db.UpdateJobItemSettings(f.itemID, `{"path":"/mnt/user/x"}`); err != nil {
		t.Fatal(err)
	}
	if w := f.post(f.h.FlashZIP, f.point.ID, ``); w.Code != http.StatusNotFound {
		t.Errorf("plain folder point = %d %s, want 404", w.Code, w.Body)
	}
}

func TestFlashZIPPicksAmongSeveralFlashItems(t *testing.T) {
	f := newFlashHandlerFixture(t, flashBoot, "")
	if _, err := f.db.AddJobItem(db.JobItem{JobID: f.jobID, ItemType: "folder", ItemName: "Second Flash", Settings: `{"preset":"flash"}`}); err != nil {
		t.Fatal(err)
	}
	// Membership is recorded, so the second item (not in this point) is not a
	// candidate and the only captured flash item is chosen.
	if w := f.post(f.h.FlashZIP, f.point.ID, ``); w.Code != http.StatusOK {
		t.Errorf("one captured flash item = %d %s", w.Code, w.Body)
	}
	if _, err := f.db.Exec(`UPDATE restore_points SET metadata = '' WHERE id = ?`, f.point.ID); err != nil {
		t.Fatal(err)
	}
	if w := f.post(f.h.FlashZIP, f.point.ID, ``); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "choose one") {
		t.Errorf("ambiguous = %d %s", w.Code, w.Body)
	}
}

func TestRestoreHandlerRefusesFlashBootOverwrite(t *testing.T) {
	f := newFlashHandlerFixture(t, flashBoot, "")
	for _, dest := range []string{"", "/boot", "/boot/config"} {
		body := fmt.Sprintf(`{"restore_point_id":%d,"items":["Flash Drive"],"destination":%q}`, f.point.ID, dest)
		req := withURLParam(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), "id", fmt.Sprint(f.jobID))
		w := httptest.NewRecorder()
		f.jobs.Restore(w, req)
		if w.Code != http.StatusConflict && w.Code != http.StatusBadRequest {
			t.Errorf("destination %q = %d %s, want refusal", dest, w.Code, w.Body)
			continue
		}
		if dest == "" && (w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), flashBootOverwriteCode)) {
			t.Errorf("in-place = %d %s, want 409 %s", w.Code, w.Body, flashBootOverwriteCode)
		}
	}
}

func TestFlashExportReportsStagingFailures(t *testing.T) {
	f := newFlashHandlerFixture(t, flashBoot, "")

	// Entries the point does not hold leave nothing to download.
	if w := f.post(f.h.FlashZIP, f.point.ID, `{"paths":["nothing-here"]}`); w.Code != http.StatusNotFound {
		t.Errorf("selective ZIP of absent entries = %d %s, want 404", w.Code, w.Body)
	}

	// A client that has gone away gets no answer and no staging left behind.
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`))
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	w := httptest.NewRecorder()
	f.h.FlashZIP(w, withURLParam(req.WithContext(ctx), "id", fmt.Sprint(f.point.ID)))
	if w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Errorf("cancelled export = %d %q, want no response", w.Code, w.Body)
	}

	// Backup data that is gone cannot be prepared.
	var cfg struct{ Path string }
	dest, err := f.db.GetStorageDestination(mustJob(t, f.db, f.jobID).StorageDestID)
	if err != nil || json.Unmarshal([]byte(dest.Config), &cfg) != nil {
		t.Fatalf("destination: %v", err)
	}
	if err := os.RemoveAll(cfg.Path); err != nil {
		t.Fatal(err)
	}
	if w := f.post(f.h.FlashFile, f.point.ID, `{"path":"bzimage"}`); w.Code != http.StatusInternalServerError {
		t.Errorf("file with missing data = %d %s, want 500", w.Code, w.Body)
	}
	if w := f.post(f.h.FlashZIP, f.point.ID, ``); w.Code != http.StatusInternalServerError ||
		!strings.Contains(w.Body.String(), "could not be prepared") {
		t.Errorf("ZIP with missing data = %d %s, want 500", w.Code, w.Body)
	}
}

func TestFlashExportRefusesWhileDraining(t *testing.T) {
	f := newFlashHandlerFixture(t, flashBoot, "")
	if err := f.runner.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	if w := f.post(f.h.FlashZIP, f.point.ID, ``); w.Code != http.StatusServiceUnavailable {
		t.Errorf("ZIP while draining = %d, want 503", w.Code)
	}
	if w := f.post(f.h.FlashFile, f.point.ID, `{"path":"bzimage"}`); w.Code != http.StatusServiceUnavailable {
		t.Errorf("file while draining = %d, want 503", w.Code)
	}
}

func TestFlashExportReportsADatabaseFailure(t *testing.T) {
	f := newFlashHandlerFixture(t, flashBoot, "")
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	if w := f.post(f.h.FlashZIP, f.point.ID, ``); w.Code != http.StatusInternalServerError {
		t.Errorf("closed database = %d, want 500", w.Code)
	}
}

func mustJob(t *testing.T, d *db.DB, id int64) db.Job {
	t.Helper()
	job, err := d.GetJob(id)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

// TestRestoreHandlerKeepsOlderFlashPointsOffTheBootDrive is review finding 1
// at POST /jobs/{id}/restore: a legacy point (folder_meta.json records /boot,
// no preset) whose Job item was renamed, removed or replaced by a plain
// folder at /boot.
func TestRestoreHandlerKeepsOlderFlashPointsOffTheBootDrive(t *testing.T) {
	plugin := "/boot/config/plugins/vault-797-review"
	for _, sc := range []struct{ name, change string }{
		{"replaced by a plain folder at /boot", `UPDATE job_items SET settings = '{"path":"/boot"}'`},
		{"renamed", `UPDATE job_items SET item_name = 'Boot stick'`},
		{"deleted", `DELETE FROM job_items`},
	} {
		t.Run(sc.name, func(t *testing.T) {
			f := newFlashHandlerFixture(t, flashBoot, "")
			dest, err := f.db.GetStorageDestination(mustJob(t, f.db, f.jobID).StorageDestID)
			var cfg struct{ Path string }
			if err != nil || json.Unmarshal([]byte(dest.Config), &cfg) != nil {
				t.Fatalf("destination: %v", err)
			}
			_ = filepath.WalkDir(cfg.Path, func(p string, d fs.DirEntry, err error) error {
				if err == nil && d.Name() == "folder_meta.json" {
					return os.WriteFile(p, []byte(`{"path":"/boot","name":"Flash Drive"}`), 0o600)
				}
				return nil
			})
			if _, err := f.db.Exec(sc.change); err != nil {
				t.Fatal(err)
			}
			restore := func(destination string) *httptest.ResponseRecorder {
				body := fmt.Sprintf(`{"restore_point_id":%d,"items":["Flash Drive"],"destination":%q}`, f.point.ID, destination)
				req := withURLParam(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), "id", fmt.Sprint(f.jobID))
				w := httptest.NewRecorder()
				f.jobs.Restore(w, req)
				return w
			}
			for _, destination := range []string{"", plugin} {
				w := restore(destination)
				switch w.Code {
				case http.StatusConflict, http.StatusBadRequest:
					continue // refused up front
				case http.StatusAccepted, http.StatusOK:
					// Accepted for a background run: the run must refuse.
					if run := waitRestoreRun(t, f.db, f.jobID); run.Status != "failed" || !strings.Contains(run.Log, "boot drive") {
						t.Errorf("destination %q: restore run = %s %q, want it refused for the boot drive", destination, run.Status, run.Log)
					}
				default:
					t.Errorf("destination %q = %d %s", destination, w.Code, w.Body)
				}
			}
			if sc.name == "replaced by a plain folder at /boot" {
				if w := restore(""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), flashBootOverwriteCode) {
					t.Errorf("in place = %d %s, want 409 %s", w.Code, w.Body, flashBootOverwriteCode)
				}
			}
		})
	}
}

func TestRestoreHandlerRefusesAPlainFolderOverTheBootDriveRoot(t *testing.T) {
	f := newFlashHandlerFixture(t, flashBoot, "")
	if err := f.db.UpdateJobItemSettings(f.itemID, `{"path":"/"}`); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"restore_point_id":%d,"items":["Flash Drive"]}`, f.point.ID)
	req := withURLParam(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), "id", fmt.Sprint(f.jobID))
	w := httptest.NewRecorder()
	f.jobs.Restore(w, req)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), bootDriveTargetCode) {
		t.Errorf("plain folder at / in place = %d %s, want 409 %s", w.Code, w.Body, bootDriveTargetCode)
	}
}

// waitRestoreRun waits for the Job's latest restore run to finish.
func waitRestoreRun(t *testing.T, d *db.DB, jobID int64) db.JobRun {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		runs, err := d.GetJobRuns(jobID, 20)
		if err != nil {
			t.Fatal(err)
		}
		for _, run := range runs {
			if run.RunType == "restore" && run.Status != "running" {
				return run
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("restore run did not finish")
	return db.JobRun{}
}
