package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/diagnostics"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
	"github.com/tinkerologie/vault/internal/pbsdest"
)

// TestPBSBackupThroughTheAPI backs up a folder, looks at every page that shows,
// counts, checks or deletes Restore Points, and restores the folder (#1119).
func TestPBSBackupThroughTheAPI(t *testing.T) {
	pbsBackupThroughTheAPI(t, pbstest.New(t))
}

func TestLivePBSBackupThroughTheAPI(t *testing.T) {
	pbsBackupThroughTheAPI(t, livePBS(t))
}

func pbsBackupThroughTheAPI(t *testing.T, pbsServer *pbstest.Server) {
	d := testDB(t)
	srv := NewServer(d, ServerConfig{Addr: ":0"})
	srv.SettingsHandler().SetDiagnosticsCollector(diagnostics.NewCollector(d, func() diagnostics.RunnerStatus { return diagnostics.RunnerStatus{} }, "test", nil))
	call := func(method, path string, body any, status int) string {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := asLocal(httptest.NewRequest(method, "/api/v1"+path, bytes.NewReader(raw)))
		req.Header.Set("Content-Type", "application/json")
		w := serve(srv, req)
		if w.Code != status {
			t.Fatalf("%s %s = %d %s, want %d", method, path, w.Code, w.Body, status)
		}
		return w.Body.String()
	}
	object := func(text string) map[string]any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatalf("%v: %s", err, text)
		}
		return out
	}

	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "a.txt"), []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	config, _ := json.Marshal(pbsdest.PBSConfig{
		Host: pbsServer.Host, Port: pbsServer.Port, Datastore: pbsServer.Datastore,
		TokenID: pbsServer.TokenID, TokenSecret: pbsServer.TokenSecret, Fingerprint: pbsServer.Fingerprint,
	})
	dest := int64(object(call("POST", "/storage", map[string]any{"name": "Backup Server", "type": "pbs", "config": string(config)}, 201))["id"].(float64))
	item := map[string]any{"item_type": "folder", "item_name": "docs", "settings": `{"path":"/mnt/user/docs"}`}
	job := map[string]any{"name": "Documents", "storage_dest_id": dest, "retention_count": 1, "items": []any{item}}
	for change, want := range map[string]string{
		`"encryption":"age"`:                "has no PBS keyfile",
		`"backup_type_chain":"incremental"`: "incremental and differential backups",
		`"verify_schedule":"0 1 * * *"`:     "Verification by Vault",
	} {
		refused := map[string]any{}
		raw, _ := json.Marshal(job)
		if err := json.Unmarshal([]byte(strings.TrimSuffix(string(raw), "}")+","+change+"}"), &refused); err != nil {
			t.Fatal(err)
		}
		if out := call("POST", "/jobs", refused, 400); !strings.Contains(out, want) {
			t.Errorf("a Job with %s: %s", change, out)
		}
	}
	for itemType, status := range map[string]int{"container": 201, "vm": 400} { // #1124
		call("POST", "/jobs", map[string]any{"name": "A " + itemType, "storage_dest_id": dest,
			"items": []any{map[string]any{"item_type": itemType, "item_name": "web", "settings": "{}"}}}, status)
	}
	jobID := int64(object(call("POST", "/jobs", job, 201))["id"].(float64))
	jobURL := fmt.Sprintf("/jobs/%d", jobID)
	// The API takes only paths of an Unraid server.
	if _, err := d.Exec("UPDATE job_items SET settings = ? WHERE job_id = ?", fmt.Sprintf(`{"path":%q}`, source), jobID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // a real server keeps them
		id, _ := d.GetSetting(db.PBSServerIDSetting, "")
		server, err := pbsdest.Open(string(config))
		if err != nil {
			return
		}
		defer func() { _ = server.Close() }()
		list, _ := server.Client.ListSnapshots(context.Background(), pbs.Group{ID: fmt.Sprintf("%s-job-%d", id, jobID)})
		for _, s := range list {
			_ = server.Client.Forget(context.Background(), s.Ref)
		}
	})

	wait := func(what string, done func() bool) {
		t.Helper()
		for end := time.Now().Add(30 * time.Second); !done(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s did not finish", what)
			}
		}
	}
	runs := func(kind string) []db.JobRun {
		t.Helper()
		all, err := d.GetJobRuns(jobID, 10)
		if err != nil {
			t.Fatal(err)
		}
		var out []db.JobRun
		for _, r := range all {
			if r.RunType == kind && r.Status != "running" {
				out = append(out, r)
			}
		}
		return out
	}
	for n := 1; n <= 2; n++ { // one more than retention keeps elsewhere
		call("POST", jobURL+"/run", nil, 202)
		wait("the backup", func() bool { return len(runs("backup")) == n })
	}
	if run := runs("backup")[0]; run.Status != "completed" {
		t.Fatalf("run = %+v", run)
	}

	var points []map[string]any
	if err := json.Unmarshal([]byte(call("GET", jobURL+"/restore-points", nil, 200)), &points); err != nil {
		t.Fatal(err)
	}
	if len(points) != 2 {
		t.Fatalf("%d Restore Points, want 2: PBS does the retention", len(points))
	}
	rp := points[0]
	if rp["storage_path"] != "" || rp["chain_status"] != "standalone" || rp["backup_type"] != "full" || rp["size_bytes"].(float64) <= 0 {
		t.Errorf("Restore Point = %v", rp)
	}
	pointURL := fmt.Sprintf("%s/restore-points/%v", jobURL, rp["id"])
	storageURL := fmt.Sprintf("/storage/%d", dest)

	// What shows or counts Restore Points.
	for path, want := range map[string]string{
		jobURL + "/history":                         `"status":"completed"`,
		jobURL + "/retention-preview?keep_latest=1": `"server_managed":[2,1]`,
		"/recovery/plan":                            `"docs"`,
		"/recovery/catalog":                         `"Documents"`,
		storageURL + "/jobs":                        `"restore_point_count":2`,
		"/recovery/restore-points?item_name=docs&item_type=folder": `"membership":"confirmed"`,
		"/anomalies":                     `[`,
		pointURL + "/contents?item=docs": `"path":"a.txt","size":7`,
		fmt.Sprintf("/recovery/restore-points/%v/evidence?item_name=docs&item_type=folder", rp["id"]): `"eligible_for_approval":true`,
	} {
		if out := call("GET", path, nil, 200); !strings.Contains(out, want) {
			t.Errorf("%s = %s, want %s", path, out, want)
		}
	}
	health := object(call("GET", "/health/summary", nil, 200))
	if offsite, _ := health["offsite_copy"].(map[string]any); offsite["offsite_restore_points"] != float64(2) {
		t.Errorf("offsite copy = %v", offsite)
	}
	if out := unpack(t, serve(srv, asLocal(httptest.NewRequest("GET", "/api/v1/settings/diagnostics", nil)))); strings.Contains(out, pbsServer.TokenSecret) {
		t.Error("diagnostics contain the token secret")
	}
	if out := call("GET", "/settings", nil, 200); strings.Contains(out, db.PBSServerIDSetting) {
		t.Errorf("settings = %s", out)
	}
	call("PUT", "/settings", map[string]string{db.PBSServerIDSetting: "other"}, 400)

	// What Vault cannot do with them is refused, and keeps the record.
	for _, tc := range []struct {
		method, path string
		body         any
		status       int
		want         string
	}{
		{"POST", pointURL + "/verify", map[string]string{"mode": "quick"}, 422, "Verification by Vault"},
		{"POST", pointURL + "/mount", map[string]string{}, 422, "mounting a Restore Point"},
		{"POST", storageURL + "/scan-orphans", nil, 422, "orphan cleanup"},
	} {
		if out := call(tc.method, tc.path, tc.body, tc.status); !strings.Contains(out, tc.want) {
			t.Errorf("%s %s = %s, want %q", tc.method, tc.path, out, tc.want)
		}
	}
	if left, err := d.ListRestorePoints(jobID); err != nil || len(left) != 2 {
		t.Errorf("%d Restore Points left, %v", len(left), err)
	}

	restored := filepath.Join(t.TempDir(), "restored")
	selection := map[string]any{"items": []string{"docs"}, "item_types": map[string]string{"docs": "folder"}, "destination": restored}
	if out := object(call("POST", pointURL+"/preflight", selection, 200)); out["ok"] != true {
		t.Errorf("preflight = %v", out)
	}
	selection["restore_point_id"] = rp["id"]
	call("POST", jobURL+"/restore", selection, 202)
	wait("the restore", func() bool { return len(runs("restore")) == 1 })
	if raw, err := os.ReadFile(filepath.Join(restored, "docs", "a.txt")); err != nil || string(raw) != "content" {
		if raw, err = os.ReadFile(filepath.Join(restored, "a.txt")); err != nil || string(raw) != "content" {
			t.Errorf("restored %q, %v: %+v", raw, err, runs("restore"))
		}
	}

	server, err := pbsdest.Open(string(config))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	stored, err := d.GetRestorePoint(int64(rp["id"].(float64)))
	if err != nil {
		t.Fatal(err)
	}
	snap, _, err := stored.PBSSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Client.Forget(t.Context(), pbs.Ref{Group: pbs.Group{Type: snap.BackupType, ID: snap.BackupID}, Time: snap.BackupTime}); err != nil {
		t.Fatal(err)
	}
	if out := call("GET", pointURL+"/contents?item=docs", nil, 410); !strings.Contains(out, "no longer exists on Proxmox Backup Server") {
		t.Errorf("contents of a pruned snapshot = %s", out)
	}
	if out := call("GET", fmt.Sprintf("/recovery/restore-points/%v/evidence?item_name=docs&item_type=folder", rp["id"]), nil, 200); !strings.Contains(out, `"artifacts":"missing"`) {
		t.Errorf("evidence of a pruned snapshot = %s", out)
	}

	// The next look at the server: the older snapshot is still there, so this one
	// was pruned.
	call("POST", storageURL+"/health-check", nil, 200)
	if left, err := d.ListRestorePoints(jobID); err != nil || len(left) != 1 {
		t.Errorf("%d Restore Points left, %v", len(left), err)
	}

	// Deleting: only the record while PBS manages the retention, and then both.
	group := pbs.Group{Type: snap.BackupType, ID: snap.BackupID}
	snapshots := func() int {
		t.Helper()
		list, err := server.Client.ListSnapshots(t.Context(), group)
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	point := func() string {
		t.Helper()
		points, err := d.ListRestorePoints(jobID)
		if err != nil || len(points) == 0 {
			t.Fatalf("points = %v, %v", points, err)
		}
		return fmt.Sprintf("%s/restore-points/%d", jobURL, points[0].ID)
	}
	call("DELETE", point(), nil, 204)
	if n := snapshots(); n != 1 {
		t.Errorf("%d snapshots, want 1", n)
	}
	var managed map[string]any
	_ = json.Unmarshal(config, &managed)
	managed["retention_mode"] = "sometimes"
	update := func(status int) {
		t.Helper()
		raw, _ := json.Marshal(managed)
		call("PUT", storageURL, map[string]any{"name": "Backup Server", "type": "pbs", "config": string(raw)}, status)
	}
	update(400)
	managed["retention_mode"] = "vault"
	update(200)
	call("POST", jobURL+"/run", nil, 202)
	wait("the backup", func() bool { return len(runs("backup")) == 3 })
	if out := call("GET", jobURL+"/retention-preview?keep_latest=1", nil, 200); !strings.Contains(out, `"server_managed":[]`) {
		t.Errorf("preview = %s", out)
	}
	release := maintlock.HoldDestination(d, dest)
	if out := call("DELETE", point(), nil, 409); !strings.Contains(out, "in use") {
		t.Errorf("busy = %s", out)
	}
	release()
	// The retention of the run can still use the Destination.
	newest := "/api/v1" + point()
	wait("the deletion of a Restore Point", func() bool {
		w := serve(srv, asLocal(httptest.NewRequest("DELETE", newest, http.NoBody)))
		if w.Code != http.StatusNoContent && w.Code != http.StatusConflict {
			t.Fatalf("DELETE %s = %d %s", newest, w.Code, w.Body)
		}
		return w.Code == http.StatusNoContent
	})
	if n := snapshots(); n != 1 { // the one whose record went before
		t.Errorf("%d snapshots, want 1", n)
	}
	call("POST", jobURL+"/run", nil, 202)
	wait("the backup", func() bool { return len(runs("backup")) == 4 })
	call("DELETE", jobURL+"?deleteFiles=true", nil, 202)
	wait("the deletion", func() bool { return snapshots() == 1 })
}
