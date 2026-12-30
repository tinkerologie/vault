package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/operatorproof"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
	"github.com/tinkerologie/vault/internal/pbsdest"
	"github.com/tinkerologie/vault/internal/restorerequest"
)

func TestFlashDriveOnPBS(t *testing.T) { flashDriveOnPBS(t, pbstest.New(t)) }

func TestLiveFlashDriveOnPBS(t *testing.T) { flashDriveOnPBS(t, livePBS(t)) }

const (
	autostartOn  = "startArray=\"yes\"\nspindownDelay=\"0\"\n"
	autostartOff = "startArray=\"no\"\nspindownDelay=\"0\"\n"
)

// Every way that files of a Flash Drive Backup leave a snapshot on Proxmox
// Backup Server has the Array Start Safeguard, and none writes to the drive that
// was backed up (#1125).
func flashDriveOnPBS(t *testing.T, pbsServer *pbstest.Server) {
	for _, scope := range []string{"full", "config"} {
		t.Run(scope, func(t *testing.T) { flashScopeOnPBS(t, pbsServer, scope, "") })
	}
	keyfile, _ := pbstest.Keyfile(t, "none", "")
	t.Run("full with a keyfile", func(t *testing.T) { flashScopeOnPBS(t, pbsServer, "full", keyfile) })
}

func flashScopeOnPBS(t *testing.T, pbsServer *pbstest.Server, scope, keyfile string) {
	d := testDB(t)
	key := [32]byte{17}
	srv := NewServer(d, ServerConfig{Addr: ":0", OperatorProof: operatorproof.New(key, nil)})
	defer func() { _ = srv.Runner().Drain(context.Background()) }()
	send := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			req := asLocal(httptest.NewRequest(method, "/api/v1"+path, bytes.NewReader(raw)))
			req.Header.Set("Content-Type", "application/json")
			w := serve(srv, req)
			// The Runner is free a moment after it saved a run.
			if !strings.Contains(w.Body.String(), "task is running") || time.Now().After(end) {
				return w
			}
		}
	}
	call := func(method, path string, body any, status int) string {
		t.Helper()
		w := send(method, path, body)
		if w.Code != status {
			t.Fatalf("%s %s = %d %s, want %d", method, path, w.Code, w.Body, status)
		}
		return w.Body.String()
	}
	created := func(path string, body any) (int64, string) {
		t.Helper()
		text := call("POST", path, body, 201)
		var out struct {
			ID int64 `json:"id"`
		}
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatal(err)
		}
		return out.ID, text
	}

	// The drive, as it is and as it comes back.
	drive := t.TempDir()
	want := map[string]string{
		"config/ident.cfg": "NAME=\"Invented\"\n", "config/disk.cfg": autostartOff, "config/super.dat": "slots",
		"config/plugins/invented.tool/Invented.CFG": "MODE=\"x\"\n",
	}
	if scope == "full" {
		want["bzimage"], want["EFI/boot/BOOTX64.EFI"] = "kernel", "loader"
	}
	for name, body := range want {
		if name == "config/disk.cfg" {
			body = autostartOn
		}
		p := filepath.Join(drive, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := recoveryTree(t, drive)

	config, _ := json.Marshal(pbsdest.PBSConfig{
		Host: pbsServer.Host, Port: pbsServer.Port, Datastore: pbsServer.Datastore,
		TokenID: pbsServer.TokenID, TokenSecret: pbsServer.TokenSecret, Fingerprint: pbsServer.Fingerprint,
		EncryptionKey: keyfile,
	})
	dest, _ := created("/storage", map[string]any{"name": "Backup Server", "type": "pbs", "config": string(config)})
	jobID, answer := created("/jobs", map[string]any{"name": "Boot", "storage_dest_id": dest, "items": []any{
		map[string]any{"item_type": "folder", "item_name": "Flash Drive", "item_id": "flash", "settings": fmt.Sprintf(`{"path":"/boot","preset":"flash","flash_scope":%q}`, scope)},
	}})
	if warned := strings.Contains(answer, "flash_unencrypted_destination"); warned != (keyfile == "") {
		t.Errorf("warning about secrets without encryption = %v: %s", warned, answer)
	}
	source := drive
	if scope == "config" {
		source = filepath.Join(drive, "config")
	}
	// A Flash Drive item always reads /boot, which a test must not do. The run
	// backs up a plain folder, and its Restore Point becomes a flash one below.
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := d.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE job_items SET settings = json_object('path', ?) WHERE job_id = ?", source, jobID)
	jobURL := fmt.Sprintf("/jobs/%d", jobID)
	finished := func(kind string, n int) db.JobRun {
		t.Helper()
		for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			all, err := d.GetJobRuns(jobID, 50)
			if err != nil {
				t.Fatal(err)
			}
			done := 0
			var last db.JobRun
			for _, r := range all {
				if r.RunType == kind && r.Status != "running" {
					if done++; done == 1 {
						last = r
					}
				}
			}
			if done == n {
				return last
			}
		}
		t.Fatalf("the %s did not finish", kind)
		return db.JobRun{}
	}
	call("POST", jobURL+"/run", nil, 202)
	if run := finished("backup", 1); run.Status != "completed" {
		t.Fatalf("run = %+v", run)
	}
	exec("UPDATE job_items SET settings = json_object('path', '/boot', 'preset', 'flash', 'flash_scope', ?) WHERE job_id = ?", scope, jobID)
	exec(`UPDATE restore_points SET metadata = json_set(metadata, '$.flash_items', json(?)) WHERE job_id = ?`,
		fmt.Sprintf(`{"Flash Drive":{"flash_scope":%q}}`, scope), jobID)
	points, err := d.ListRestorePoints(jobID)
	if err != nil || len(points) != 1 {
		t.Fatalf("Restore Points = %v, %v", points, err)
	}
	snap, _, err := points[0].PBSSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	server, err := pbsdest.Open(string(config))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	forget := func() error {
		return server.Client.Forget(context.Background(), pbs.Ref{Group: pbs.Group{Type: snap.BackupType, ID: snap.BackupID}, Time: snap.BackupTime})
	}
	defer func() { _ = forget() }() // a real server keeps it

	pointURL := fmt.Sprintf("/restore-points/%d", points[0].ID)
	inItem := func(name string) string { // as the file picker names it
		if scope == "config" {
			return strings.TrimPrefix(name, "config/")
		}
		return name
	}
	only := func(names ...string) map[string]string {
		out := map[string]string{}
		for _, name := range names {
			out[name] = want[name]
		}
		return out
	}
	same := func(what string, got, want map[string]string) {
		t.Helper()
		if fmt.Sprint(got) != fmt.Sprint(want) { // fmt sorts the keys
			t.Errorf("%s:\n%q\nwant\n%q", what, got, want)
		}
	}

	// 1. Restore of everything, and of selected files.
	for n, picked := range [][]string{nil, {"config/disk.cfg", "config/ident.cfg"}} {
		staging, expected := filepath.Join(t.TempDir(), "staging"), want
		body := map[string]any{"restore_point_id": points[0].ID, "items": []string{"Flash Drive"}, "destination": staging}
		if picked != nil {
			expected = only(picked...)
			body["file_paths"] = map[string][]string{"Flash Drive": {inItem(picked[0]), inItem(picked[1])}}
		}
		call("POST", jobURL+"/restore", body, 202)
		if run := finished("restore", n+1); run.Status != "completed" {
			t.Fatalf("restore of %v = %+v", picked, run)
		}
		same(fmt.Sprintf("restore of %v", picked), filesIn(t, staging), expected)
	}

	// 2. Downloads: the bootable ZIP, a part of it, one file.
	same("ZIP", zipFiles(t, call("POST", pointURL+"/flash-zip", map[string]any{}, 200)), want)
	same("ZIP of one folder", zipFiles(t, call("POST", pointURL+"/flash-zip", map[string]any{"paths": []string{inItem("config/disk.cfg"), inItem("config/plugins")}}, 200)),
		only("config/disk.cfg", "config/plugins/invented.tool/Invented.CFG"))
	if got := call("POST", pointURL+"/flash-file", map[string]any{"path": inItem("config/disk.cfg")}, 200); got != autostartOff {
		t.Errorf("downloaded disk.cfg = %q", got)
	}
	// The operator can ask for the file as it was. It also shows that the
	// snapshot itself is not changed.
	if got := call("POST", pointURL+"/flash-file", map[string]any{"path": inItem("config/disk.cfg"), "disable_autostart": false}, 200); got != autostartOn {
		t.Errorf("disk.cfg in the snapshot = %q", got)
	}

	// 3. A Restore Request of an AI agent, after approval.
	assistant := issueAssistantKey(t, srv, "Flash assistant")
	grantRestoreRequests(t, srv, assistant.ID, true)
	submit := func(target string, status int) restorerequest.View {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"job_id": jobID, "restore_point_id": points[0].ID, "item_name": "Flash Drive", "write_mode": "merge", "destination": target})
		w := callRestoreRequest(srv, http.MethodPost, restoreRequestsPath, remotePeer, assistant.Key, string(body))
		if w.Code != status {
			t.Fatalf("request for %q = %d %s, want %d", target, w.Code, w.Body, status)
		}
		var view restorerequest.View
		if status == http.StatusCreated {
			if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
				t.Fatal(err)
			}
			w = callRestoreRequest(srv, http.MethodGet, restoreRequestsPath+"/"+view.ID, loopbackPeer, "", "")
			if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
				t.Fatal(err)
			}
		}
		return view
	}
	staging := filepath.Join(t.TempDir(), "agent")
	view := submit(staging, http.StatusCreated)
	if !view.Eligible {
		t.Fatalf("request is not eligible: %v", view.Reasons)
	}
	proof := signedApproval(t, key, operatorproof.Action{
		Version: 1, Action: "approve", ID: view.ID, ReviewDigest: view.ReviewDigest,
		Timestamp: time.Now().Unix(), Nonce: strings.Repeat("a", 32), Operator: "root",
	})
	if w := callRestoreRequest(srv, http.MethodPost, restoreRequestsPath+"/"+view.ID+"/approve", loopbackPeer, "", proof); w.Code != http.StatusAccepted {
		t.Fatalf("approval = %d %s", w.Code, w.Body)
	}
	if run := finished("restore", 3); run.Status != "completed" {
		t.Fatalf("approved restore = %+v", run)
	}
	same("approved restore", filesIn(t, staging), want)

	// Nothing writes to the drive itself.
	for _, target := range []string{"", "/boot", "/boot/config", "/mnt/../boot/config/plugins/x"} {
		body := map[string]any{"restore_point_id": points[0].ID, "items": []string{"Flash Drive"}, "destination": target}
		if w := send("POST", jobURL+"/restore", body); w.Code != http.StatusConflict && w.Code != http.StatusBadRequest {
			t.Errorf("restore to %q = %d %s, want a refusal", target, w.Code, w.Body)
		}
		if w := send("POST", jobURL+pointURL+"/preflight", body); w.Code != http.StatusBadRequest && !strings.Contains(w.Body.String(), `"ok":false`) {
			t.Errorf("preflight for %q = %d %s", target, w.Code, w.Body)
		}
		if target == "" {
			if view := submit("", http.StatusCreated); view.Eligible {
				t.Error("a request for the original location is eligible")
			}
			continue
		}
		submit(target, http.StatusBadRequest)
	}
	if after := recoveryTree(t, drive); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("the drive changed:\n%v\nwas\n%v", after, before)
	}

	// PBS removed the snapshot.
	if err := forget(); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]map[string]any{"/flash-zip": {}, "/flash-file": {"path": inItem("config/disk.cfg")}} {
		if out := call("POST", pointURL+path, body, 410); !strings.Contains(out, "no longer exists on Proxmox Backup Server") {
			t.Errorf("%s of a pruned snapshot = %s", path, out)
		}
	}
}

func filesIn(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := fs.WalkDir(os.DirFS(dir), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		files[name] = string(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func zipFiles(t *testing.T, data string) map[string]string {
	t.Helper()
	z, err := zip.NewReader(strings.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, f := range z.File {
		if f.FileInfo().IsDir() {
			continue
		}
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			t.Fatal(err)
		}
		files[f.Name] = string(raw)
	}
	return files
}
