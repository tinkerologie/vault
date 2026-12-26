package replication

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/ws"
)

// openTestDB returns a freshly opened DB rooted in t.TempDir().
func openTestDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// captureProgress returns a ProgressFunc that records every invocation.
func captureProgress() (ProgressFunc, *[]float64) {
	var mu sync.Mutex
	var seen []float64
	fn := func(p float64, _ string) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, p)
	}
	return fn, &seen
}

// --- client.go gap-fills ---

func TestNewClientWithAPIKey(t *testing.T) {
	t.Parallel()
	c, err := NewClientWithAPIKey("https://vault.example.com", "secret-key")
	if err != nil {
		t.Fatalf("NewClientWithAPIKey: %v", err)
	}
	if c.apiKey != "secret-key" {
		t.Errorf("apiKey = %q, want secret-key", c.apiKey)
	}
	if c.baseURL != "https://vault.example.com" {
		t.Errorf("baseURL = %q, want https://vault.example.com", c.baseURL)
	}

	// API key header is sent on outgoing requests.
	var seenHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHeader = r.Header.Get("X-API-Key")
		_ = json.NewEncoder(w).Encode([]RemoteJob{})
	}))
	defer srv.Close()

	c2, err := NewClientWithAPIKey(srv.URL, "abc123")
	if err != nil {
		t.Fatalf("NewClientWithAPIKey srv: %v", err)
	}
	if _, err := c2.ListJobs(); err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if seenHeader != "abc123" {
		t.Errorf("X-API-Key header = %q, want abc123", seenHeader)
	}
}

func TestNewClientWithAPIKeyBadURL(t *testing.T) {
	t.Parallel()
	if _, err := NewClientWithAPIKey("not a url", "x"); err == nil {
		t.Errorf("expected error for bad URL")
	}
}

func TestSetTimeout(t *testing.T) {
	t.Parallel()
	c, err := NewClient("https://vault.example.com")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	c.SetTimeout(123 * time.Millisecond)
	if c.httpClient.Timeout != 123*time.Millisecond {
		t.Errorf("timeout = %v, want 123ms", c.httpClient.Timeout)
	}
}

func TestListStorageFiles(t *testing.T) {
	t.Parallel()
	want := []StorageFile{
		{Name: "a.tar", Path: "job-1/a.tar", Size: 100},
		{Name: "sub", Path: "job-1/sub", IsDir: true},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/storage/") {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("prefix"); got != "job-1" {
			t.Errorf("prefix query = %q, want job-1", got)
		}
		_ = json.NewEncoder(w).Encode(want)
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	got, err := c.ListStorageFiles(7, "job-1")
	if err != nil {
		t.Fatalf("ListStorageFiles: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
	if got[1].IsDir != true {
		t.Errorf("got[1].IsDir = %v, want true", got[1].IsDir)
	}
}

func TestListStorageFilesError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	c, _ := NewClient(srv.URL)
	if _, err := c.ListStorageFiles(1, ""); err == nil {
		t.Errorf("expected error for 500 response")
	}
}

func TestListRestorePointsError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	c, _ := NewClient(srv.URL)
	if _, err := c.ListRestorePoints(99); err == nil {
		t.Errorf("expected error")
	}
}

func TestDownloadFileError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("forbidden"))
	}))
	defer srv.Close()
	c, _ := NewClient(srv.URL)
	if _, err := c.DownloadFile(1, "x"); err == nil {
		t.Errorf("expected error for 403")
	}
}

// --- sync.go: NewSyncer / SetServerKey / broadcast / updateSyncStatus ---

func TestNewSyncer(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	hub := ws.NewHub()
	s := NewSyncer(d, hub)
	if s == nil {
		t.Fatal("NewSyncer returned nil")
	}
	if s.db != d {
		t.Errorf("syncer db not stored")
	}
	if s.hub != hub {
		t.Errorf("syncer hub not stored")
	}
}

func TestSetServerKey(t *testing.T) {
	t.Parallel()
	s := NewSyncer(openTestDB(t), nil)
	key := []byte("0123456789abcdef0123456789abcdef")
	s.SetServerKey(key)
	if string(s.serverKey) != string(key) {
		t.Errorf("serverKey not stored")
	}
}

func TestBroadcastNilHub(t *testing.T) {
	t.Parallel()
	// hub == nil should be a no-op (and must not panic).
	s := NewSyncer(openTestDB(t), nil)
	s.broadcast(map[string]any{"k": "v"})
}

func TestBroadcastWithHub(t *testing.T) {
	t.Parallel()
	hub := ws.NewHub()
	go hub.Run()
	s := NewSyncer(openTestDB(t), hub)
	// broadcast should marshal & enqueue; no assertion beyond not panicking.
	s.broadcast(map[string]any{"type": "test", "value": 1})
}

func TestBroadcastMarshalError(t *testing.T) {
	t.Parallel()
	hub := ws.NewHub()
	go hub.Run()
	s := NewSyncer(openTestDB(t), hub)
	// chans aren't JSON-encodable — exercise the marshal-error logging branch.
	s.broadcast(map[string]any{"bad": make(chan int)})
}

func TestUpdateSyncStatus(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	s := NewSyncer(d, nil)
	// Create a source so UpdateReplicationSyncStatus can find it.
	destID, _ := d.CreateStorageDestination(db.StorageDestination{
		Name: "d", Type: "local", Config: `{"path":"/tmp"}`,
	})
	id, err := d.CreateReplicationSource(db.ReplicationSource{
		Name: "src", URL: "http://x", StorageDestID: destID,
	})
	if err != nil {
		t.Fatalf("create src: %v", err)
	}
	s.updateSyncStatus(id, "running", "")

	// Force the log-warn branch by referencing a non-existent source id;
	// UpdateReplicationSyncStatus normally still succeeds with 0 rows,
	// so we instead close the DB to make it fail.
	d2 := openTestDB(t)
	s2 := NewSyncer(d2, nil)
	_ = d2.Close()
	s2.updateSyncStatus(1, "failed", "err") // hits the log line; should not panic
}

// --- rewriteMetadata ---

func TestRewriteMetadata(t *testing.T) {
	t.Parallel()
	s := NewSyncer(openTestDB(t), nil)
	// Every output must be valid JSON with replicated_from set (#176) —
	// asserted by unmarshalling, not substring matching, since concatenation
	// bugs produced structurally invalid output that substrings missed.
	cases := []struct {
		name, original, source string
		wantKeys               map[string]string
	}{
		{"empty", "", "Source-A", map[string]string{"replicated_from": "Source-A"}},
		{"empty-object", "{}", "Source-B", map[string]string{"replicated_from": "Source-B"}},
		{"whitespace-object", "{ }", "Src", map[string]string{"replicated_from": "Src"}},
		{"has-content", `{"foo":"bar"}`, "Src", map[string]string{"replicated_from": "Src", "foo": "bar"}},
		{"quote-in-name", `{"foo":"bar"}`, `My "Main" Vault\`, map[string]string{"replicated_from": `My "Main" Vault\`, "foo": "bar"}},
		// Non-object originals collapse to the origin marker alone —
		// downstream json.Unmarshal consumers must always succeed.
		{"not-object", `"raw"`, "Src", map[string]string{"replicated_from": "Src"}},
		{"malformed", `{broken`, "Src", map[string]string{"replicated_from": "Src"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := s.rewriteMetadata(tc.original, tc.source)
			var parsed map[string]any
			if err := json.Unmarshal([]byte(got), &parsed); err != nil {
				t.Fatalf("output is not valid JSON (%v): %q", err, got)
			}
			for k, want := range tc.wantKeys {
				if v, _ := parsed[k].(string); v != want {
					t.Errorf("key %q = %q, want %q (full: %q)", k, v, want, got)
				}
			}
		})
	}
}

// --- SyncSource: error paths ---

func TestSyncSourceMissingSource(t *testing.T) {
	t.Parallel()
	s := NewSyncer(openTestDB(t), nil)
	_, err := s.SyncSource(9999, nil)
	if err == nil {
		t.Errorf("expected error for missing source")
	}
}

func TestSyncSourceInvalidConfigJSON(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	destID, _ := d.CreateStorageDestination(db.StorageDestination{
		Name: "d", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`,
	})
	id, err := d.CreateReplicationSource(db.ReplicationSource{
		Name: "bad-cfg", URL: "http://nope", Config: "{not-json}", StorageDestID: destID,
	})
	if err != nil {
		t.Fatalf("create src: %v", err)
	}
	s := NewSyncer(d, nil)
	_, err = s.SyncSource(id, nil)
	if err == nil {
		t.Errorf("expected error for invalid config JSON")
	}
}

func TestSyncSourceBadURL(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	destID, _ := d.CreateStorageDestination(db.StorageDestination{
		Name: "d", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`,
	})
	id, _ := d.CreateReplicationSource(db.ReplicationSource{
		Name: "bad-url", URL: "ftp://bad", StorageDestID: destID,
	})
	s := NewSyncer(d, nil)
	_, err := s.SyncSource(id, nil)
	if err == nil {
		t.Errorf("expected error for bad URL scheme")
	}
}

func TestSyncSourceConnectError(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	destID, _ := d.CreateStorageDestination(db.StorageDestination{
		Name: "d", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`,
	})
	id, _ := d.CreateReplicationSource(db.ReplicationSource{
		Name: "unreachable", URL: "http://127.0.0.1:1", StorageDestID: destID,
	})
	s := NewSyncer(d, nil)
	_, err := s.SyncSource(id, nil)
	if err == nil {
		t.Errorf("expected error for unreachable host")
	}
}

func TestSyncSourceWithAPIKey(t *testing.T) {
	t.Parallel()
	// Build a mock remote that:
	//   - reports a successful TestConnection
	//   - returns an empty list of jobs (we'll exercise the totalJobs==0 branch)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			_ = json.NewEncoder(w).Encode(HealthResponse{Status: "ok", Version: "test"})
		case "/api/v1/jobs":
			_ = json.NewEncoder(w).Encode([]RemoteJob{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	d := openTestDB(t)
	destID, _ := d.CreateStorageDestination(db.StorageDestination{
		Name: "d", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`,
	})
	id, err := d.CreateReplicationSource(db.ReplicationSource{
		Name:          "happy-empty",
		URL:           srv.URL,
		Config:        `{"api_key":"k"}`,
		StorageDestID: destID,
	})
	if err != nil {
		t.Fatalf("create src: %v", err)
	}
	s := NewSyncer(d, nil)
	progress, seen := captureProgress()
	res, err := s.SyncSource(id, progress)
	if err != nil {
		t.Fatalf("SyncSource: %v", err)
	}
	if res.JobsSynced != 0 {
		t.Errorf("JobsSynced = %d, want 0", res.JobsSynced)
	}
	// Last progress should be 1.0 (no-jobs branch).
	if len(*seen) == 0 || (*seen)[len(*seen)-1] != 1.0 {
		t.Errorf("last progress = %v, want 1.0", *seen)
	}
}

func TestSyncSourceNoStorageDest(t *testing.T) {
	t.Parallel()
	// Mock remote returns health ok and a single job; src has no storage_dest_id
	// AND no storage destinations exist locally → "no local storage destination" error.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			_ = json.NewEncoder(w).Encode(HealthResponse{Status: "ok"})
		case "/api/v1/jobs":
			_ = json.NewEncoder(w).Encode([]RemoteJob{{ID: 1, Name: "j"}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	d := openTestDB(t)
	id, _ := d.CreateReplicationSource(db.ReplicationSource{
		Name:          "no-dest",
		URL:           srv.URL,
		StorageDestID: 0,
	})
	s := NewSyncer(d, nil)
	_, err := s.SyncSource(id, nil)
	if err == nil || !strings.Contains(err.Error(), "no local storage") {
		t.Errorf("expected 'no local storage' error, got: %v", err)
	}
}

func TestSyncSourceAutoSelectStorageDest(t *testing.T) {
	t.Parallel()
	// src.StorageDestID == 0 → syncer should pick the first available destination.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			_ = json.NewEncoder(w).Encode(HealthResponse{Status: "ok"})
		case "/api/v1/jobs":
			_ = json.NewEncoder(w).Encode([]RemoteJob{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	d := openTestDB(t)
	_, _ = d.CreateStorageDestination(db.StorageDestination{
		Name: "first", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`,
	})
	id, _ := d.CreateReplicationSource(db.ReplicationSource{
		Name: "auto", URL: srv.URL, StorageDestID: 0,
	})
	s := NewSyncer(d, nil)
	res, err := s.SyncSource(id, nil)
	if err != nil {
		t.Fatalf("SyncSource: %v", err)
	}
	if res.JobsSynced != 0 {
		t.Errorf("JobsSynced = %d, want 0", res.JobsSynced)
	}
}

func TestSyncSourceBadAdapter(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			_ = json.NewEncoder(w).Encode(HealthResponse{Status: "ok"})
		case "/api/v1/jobs":
			_ = json.NewEncoder(w).Encode([]RemoteJob{})
		}
	}))
	defer srv.Close()

	d := openTestDB(t)
	destID, _ := d.CreateStorageDestination(db.StorageDestination{
		Name: "bad", Type: "nonexistent-type", Config: `{}`,
	})
	id, _ := d.CreateReplicationSource(db.ReplicationSource{
		Name: "src", URL: srv.URL, StorageDestID: destID,
	})
	s := NewSyncer(d, nil)
	_, err := s.SyncSource(id, nil)
	if err == nil || !strings.Contains(err.Error(), "open local storage") {
		t.Errorf("expected 'open local storage' error, got: %v", err)
	}
}

func TestSyncSourceListJobsError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			_ = json.NewEncoder(w).Encode(HealthResponse{Status: "ok"})
		case "/api/v1/jobs":
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	d := openTestDB(t)
	destID, _ := d.CreateStorageDestination(db.StorageDestination{
		Name: "d", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`,
	})
	id, _ := d.CreateReplicationSource(db.ReplicationSource{
		Name: "src", URL: srv.URL, StorageDestID: destID,
	})
	s := NewSyncer(d, nil)
	_, err := s.SyncSource(id, nil)
	if err == nil {
		t.Errorf("expected error from /api/v1/jobs 500")
	}
}

// TestSyncSourceFullPath exercises a happy-path sync that creates a local job,
// a run and a restore point from one remote job/restore point with a file, and
// checks that a second sync of the same source records and downloads nothing
// again (#585: every restore point insert used to fail its foreign key).
func TestSyncSourceFullPath(t *testing.T) {
	t.Parallel()

	// Track whether each expected handler was hit.
	var fileBytesServed atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/health":
			_ = json.NewEncoder(w).Encode(HealthResponse{Status: "ok"})
		case r.URL.Path == "/api/v1/jobs":
			_ = json.NewEncoder(w).Encode([]RemoteJob{
				{ID: 5, Name: "Remote J", BackupTypeChain: "full", Compression: "zstd", StorageDestID: 9},
			})
		case strings.HasPrefix(r.URL.Path, "/api/v1/jobs/5/restore-points"):
			_ = json.NewEncoder(w).Encode([]RemoteRestorePoint{
				{ID: 10, JobID: 5, BackupType: "full", StoragePath: "job-5/2026-01-01", Metadata: `{"foo":"bar","items":2}`, SizeBytes: 4, CreatedAt: "2026-01-01T03:04:05Z"},
			})
		case strings.HasPrefix(r.URL.Path, "/api/v1/storage/9/list"):
			// Return a single non-directory file.
			_ = json.NewEncoder(w).Encode([]StorageFile{
				{Name: "data.tar", Path: "job-5/2026-01-01/data.tar", Size: 4, IsDir: false},
			})
		case r.URL.Path == "/api/v1/storage/9/files":
			body := []byte("DATA")
			fileBytesServed.Add(int64(len(body)))
			_, _ = w.Write(body)
		default:
			t.Logf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	d := openTestDB(t)
	storageDir := t.TempDir()
	destID, _ := d.CreateStorageDestination(db.StorageDestination{
		Name: "local", Type: "local", Config: `{"path":"` + storageDir + `"}`,
	})
	srcID, _ := d.CreateReplicationSource(db.ReplicationSource{
		Name: "Remote", URL: srv.URL, StorageDestID: destID,
	})

	hub := ws.NewHub()
	go hub.Run()
	s := NewSyncer(d, hub)

	progress, seen := captureProgress()
	res, err := s.SyncSource(srcID, progress)
	if err != nil {
		t.Fatalf("SyncSource: %v", err)
	}
	if res.JobsSynced != 1 || res.RestorePointsNew != 1 || res.JobsFailed != 0 || res.BytesTransferred != 4 {
		t.Errorf("result = %+v, want 1 job and 1 restore point synced", res)
	}
	if len(*seen) == 0 || (*seen)[len(*seen)-1] != 1.0 {
		t.Errorf("last progress = %v, want 1.0", *seen)
	}
	if fileBytesServed.Load() != 4 {
		t.Errorf("file bytes downloaded = %d, want 4", fileBytesServed.Load())
	}
	if got, err := os.ReadFile(filepath.Join(storageDir, "job-5", "2026-01-01", "data.tar")); err != nil || string(got) != "DATA" {
		t.Errorf("local file = %q, %v", got, err)
	}

	job, err := d.GetJobByName("[Remote] Remote J")
	if err != nil {
		t.Fatalf("local job: %v", err)
	}
	peerTime := time.Date(2026, 1, 1, 3, 4, 5, 0, time.UTC)
	assertReplicated := func(stage string) {
		t.Helper()
		rps, err := d.ListRestorePoints(job.ID)
		if err != nil || len(rps) != 1 {
			t.Fatalf("%s: restore points = %+v, %v; want exactly 1", stage, rps, err)
		}
		rp := rps[0]
		if rp.JobRunID <= 0 || rp.SourceID != srcID || rp.StoragePath != "job-5/2026-01-01" || rp.SizeBytes != 4 || !rp.CreatedAt.Equal(peerTime) {
			t.Errorf("%s: restore point = %+v", stage, rp)
		}
		run, err := d.GetJobRun(rp.JobRunID)
		if err != nil {
			t.Fatalf("%s: run %d: %v", stage, rp.JobRunID, err)
		}
		if run.JobID != job.ID || run.Status != "success" || run.RunType != "backup" || run.ItemsDone != 2 || run.SizeBytes != 4 || !run.StartedAt.Equal(peerTime) {
			t.Errorf("%s: run = %+v", stage, run)
		}
		runs, err := d.GetJobRuns(job.ID, 10)
		if err != nil || len(runs) != 1 {
			t.Errorf("%s: runs = %d, %v; want exactly 1", stage, len(runs), err)
		}
	}
	assertReplicated("first sync")
	if src, err := d.GetReplicationSource(srcID); err != nil || src.LastSyncStatus != "success" || src.LastSyncSuccessAt == nil {
		t.Errorf("source after sync = %+v, %v; want success", src, err)
	}

	// The second sync of the same source finds the restore point recorded,
	// so it neither downloads it again nor records it twice.
	res, err = s.SyncSource(srcID, nil)
	if err != nil {
		t.Fatalf("second SyncSource: %v", err)
	}
	if res.RestorePointsNew != 0 || res.JobsFailed != 0 {
		t.Errorf("second sync = %+v, want nothing new", res)
	}
	if fileBytesServed.Load() != 4 {
		t.Errorf("second sync downloaded again: %d bytes served", fileBytesServed.Load())
	}
	assertReplicated("second sync")
}

// TestSyncRestorePointDownloadDirError exercises the syncJob/downloadDir
// error branch (remote storage list returns 500).
func TestSyncJobDownloadError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/health":
			_ = json.NewEncoder(w).Encode(HealthResponse{Status: "ok"})
		case r.URL.Path == "/api/v1/jobs":
			_ = json.NewEncoder(w).Encode([]RemoteJob{
				{ID: 1, Name: "j", StorageDestID: 1},
			})
		case strings.HasPrefix(r.URL.Path, "/api/v1/jobs/1/restore-points"):
			_ = json.NewEncoder(w).Encode([]RemoteRestorePoint{
				{ID: 1, JobID: 1, BackupType: "full", StoragePath: "j1/rp1"},
			})
		case strings.HasPrefix(r.URL.Path, "/api/v1/storage/"):
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	d := openTestDB(t)
	destID, _ := d.CreateStorageDestination(db.StorageDestination{
		Name: "d", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`,
	})
	id, _ := d.CreateReplicationSource(db.ReplicationSource{
		Name: "j-fail", URL: srv.URL, StorageDestID: destID,
	})
	s := NewSyncer(d, nil)
	// The sync completes, but a restore point that could not be downloaded
	// fails it: the replica has no copy (#585).
	res, err := s.SyncSource(id, nil)
	if err != nil {
		t.Fatalf("SyncSource: %v", err)
	}
	if res.RestorePointsNew != 0 || res.JobsFailed != 1 {
		t.Errorf("result = %+v, want the job failed with no restore points", res)
	}
	if src, _ := d.GetReplicationSource(id); src.LastSyncStatus != "failed" || src.LastSyncSuccessAt != nil {
		t.Errorf("status = %q, success_at = %v; want failed", src.LastSyncStatus, src.LastSyncSuccessAt)
	}
}

// TestSyncJobListRestorePointsError exercises the "list remote restore points" failure
// inside syncJob, which is logged and skipped.
func TestSyncJobListRPError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/health":
			_ = json.NewEncoder(w).Encode(HealthResponse{Status: "ok"})
		case r.URL.Path == "/api/v1/jobs":
			_ = json.NewEncoder(w).Encode([]RemoteJob{
				{ID: 7, Name: "j7"},
			})
		case strings.HasPrefix(r.URL.Path, "/api/v1/jobs/7/restore-points"):
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	d := openTestDB(t)
	destID, _ := d.CreateStorageDestination(db.StorageDestination{
		Name: "d", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`,
	})
	id, _ := d.CreateReplicationSource(db.ReplicationSource{
		Name: "src", URL: srv.URL, StorageDestID: destID,
	})
	s := NewSyncer(d, nil)
	res, err := s.SyncSource(id, nil)
	if err != nil {
		t.Fatalf("SyncSource: %v", err)
	}
	if res.RestorePointsNew != 0 {
		t.Errorf("RestorePointsNew = %d, want 0", res.RestorePointsNew)
	}
}

// TestEnsureLocalJobReusesExisting verifies ensureLocalJob() returns the
// already-created job ID on the second sync attempt (covers the GetJobByName
// happy path).
func TestEnsureLocalJobReusesExisting(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	destID, _ := d.CreateStorageDestination(db.StorageDestination{
		Name: "d", Type: "local", Config: `{"path":"/tmp"}`,
	})
	src := db.ReplicationSource{
		ID:            1,
		Name:          "Source",
		URL:           "http://x",
		StorageDestID: destID,
	}
	// Pre-create the job that ensureLocalJob would otherwise create.
	preID, err := d.CreateReplicatedJob(db.Job{
		Name:          "[Source] Remote Job",
		StorageDestID: destID,
		SourceID:      1,
	})
	if err != nil {
		t.Fatalf("pre-create: %v", err)
	}
	// Also need to seed the source row since ensureLocalJob doesn't fetch
	// the source, but CreateReplicatedJob/CreateReplicationSource don't
	// share state. Use Syncer directly.
	s := NewSyncer(d, nil)
	gotID, err := s.ensureLocalJob(src, src.StorageDestID, RemoteJob{Name: "Remote Job"})
	if err != nil {
		t.Fatalf("ensureLocalJob: %v", err)
	}
	if gotID != preID {
		t.Errorf("ensureLocalJob = %d, want existing %d", gotID, preID)
	}
}

// TestEnsureLocalJobCreatesNew exercises the create branch.
func TestEnsureLocalJobCreatesNew(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	destID, _ := d.CreateStorageDestination(db.StorageDestination{
		Name: "d", Type: "local", Config: `{"path":"/tmp"}`,
	})
	src := db.ReplicationSource{ID: 2, Name: "src2", URL: "http://x", StorageDestID: destID}
	s := NewSyncer(d, nil)
	id, err := s.ensureLocalJob(src, src.StorageDestID, RemoteJob{
		Name: "RJ", BackupTypeChain: "full", Compression: "zstd",
	})
	if err != nil {
		t.Fatalf("ensureLocalJob: %v", err)
	}
	if id == 0 {
		t.Errorf("got id 0")
	}
	job, err := d.GetJob(id)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if !strings.Contains(job.Name, "[src2]") {
		t.Errorf("job.Name = %q, want '[src2]' prefix", job.Name)
	}
	if job.Enabled {
		t.Errorf("expected replicated job to be disabled")
	}
}

// TestCompleteSyncStatusBroadcastsAndUpdates exercises completeSyncStatus
// without needing a full sync.
func TestCompleteSyncStatusDirect(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	destID, _ := d.CreateStorageDestination(db.StorageDestination{
		Name: "d", Type: "local", Config: `{"path":"/tmp"}`,
	})
	srcID, _ := d.CreateReplicationSource(db.ReplicationSource{
		Name: "src", URL: "http://x", StorageDestID: destID,
	})
	hub := ws.NewHub()
	go hub.Run()
	s := NewSyncer(d, hub)

	progress, seen := captureProgress()
	res := &SyncResult{JobsSynced: 1, RestorePointsNew: 2, BytesTransferred: 100}
	s.completeSyncStatus(srcID, "src", res, progress)

	if len(*seen) < 2 {
		t.Errorf("expected progress callbacks, got %v", *seen)
	}
	if (*seen)[len(*seen)-1] != 1.0 {
		t.Errorf("last progress = %v, want 1.0", *seen)
	}
}

// TestCompleteSyncStatusPersistFailureStopsEarly verifies that when the result
// write fails, completeSyncStatus bails out before announcing completion — it
// must not present a completed sync (progress 1.0) that the database does not
// reflect, or a client reload would read stale counters.
func TestCompleteSyncStatusPersistFailureStopsEarly(t *testing.T) {
	d := openTestDB(t)
	destID, _ := d.CreateStorageDestination(db.StorageDestination{
		Name: "d", Type: "local", Config: `{"path":"/tmp"}`,
	})
	srcID, _ := d.CreateReplicationSource(db.ReplicationSource{
		Name: "src", URL: "http://x", StorageDestID: destID,
	})
	hub := ws.NewHub()
	go hub.Run()
	s := NewSyncer(d, hub)

	// Force the result persistence to fail.
	if err := d.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	progress, seen := captureProgress()
	res := &SyncResult{JobsSynced: 1, RestorePointsNew: 2, BytesTransferred: 100}
	s.completeSyncStatus(srcID, "src", res, progress)

	for _, p := range *seen {
		if p == 1.0 {
			t.Fatalf("completeSyncStatus reported completion despite a persistence failure: %v", *seen)
		}
	}
}

// --- completeSyncStatus honesty (#177) ---

func TestCompleteSyncStatusHonest(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	s := NewSyncer(d, nil)
	destID, _ := d.CreateStorageDestination(db.StorageDestination{
		Name: "d177", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`,
	})
	noop := func(float64, string) {}

	cases := []struct {
		name       string
		result     SyncResult
		wantStatus string
	}{
		{"all-ok", SyncResult{JobsSynced: 2, jobsOK: 2}, "success"},
		{"some-failed", SyncResult{JobsSynced: 1, jobsOK: 1, JobsFailed: 1}, "partial"},
		// One job failed, one succeeded WITHOUT producing new restore points
		// (already in sync): a no-op success is still a success → partial,
		// never "failed" (CodeRabbit review finding on #177).
		{"noop-success-plus-failure", SyncResult{JobsFailed: 1, jobsOK: 1}, "partial"},
		{"all-failed", SyncResult{JobsFailed: 3}, "failed"},
		{"reason", SyncResult{JobsFailed: 2, firstFailure: `"nightly": no such backup`}, "failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, err := d.CreateReplicationSource(db.ReplicationSource{
				Name: "src-" + tc.name, URL: "http://x", Config: "{}", StorageDestID: destID,
			})
			if err != nil {
				t.Fatal(err)
			}
			res := tc.result
			s.completeSyncStatus(id, "src-"+tc.name, &res, noop)
			src, err := d.GetReplicationSource(id)
			if err != nil {
				t.Fatal(err)
			}
			if src.LastSyncStatus != tc.wantStatus {
				t.Errorf("status = %q, want %q (a sync with failures must not report success — #177)", src.LastSyncStatus, tc.wantStatus)
			}
			if tc.wantStatus != "success" && src.LastSyncError == "" {
				t.Errorf("expected a last_sync_error for %s", tc.wantStatus)
			}
			if !strings.Contains(src.LastSyncError, tc.result.firstFailure) {
				t.Errorf("last_sync_error = %q, want the reason %q (#1040)", src.LastSyncError, tc.result.firstFailure)
			}
		})
	}
}

// TestSyncSourceSkipsReplicatedRemoteJobs guards #440: two peers configured
// as each other's source must not re-import jobs the remote peer itself
// replicated, which nested "[A] [B] …" prefixes on every sync.
func TestSyncSourceSkipsReplicatedRemoteJobs(t *testing.T) {
	t.Parallel()

	var rpRequests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/health":
			_ = json.NewEncoder(w).Encode(HealthResponse{Status: "ok"})
		case r.URL.Path == "/api/v1/jobs":
			_, _ = w.Write([]byte(`[
				{"id": 1, "name": "nightly", "source_id": 0},
				{"id": 2, "name": "[peerA] nightly", "source_id": 7},
				{"id": 3, "name": "legacy"}
			]`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/jobs/2/"):
			t.Errorf("replicated remote job was synced: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		case strings.Contains(r.URL.Path, "/restore-points"):
			rpRequests.Add(1)
			_ = json.NewEncoder(w).Encode([]RemoteRestorePoint{})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	d := openTestDB(t)
	destID, _ := d.CreateStorageDestination(db.StorageDestination{
		Name: "local", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`,
	})
	srcID, _ := d.CreateReplicationSource(db.ReplicationSource{
		Name: "peerB", URL: srv.URL, StorageDestID: destID,
	})
	s := NewSyncer(d, nil)

	for i := range 2 {
		res, err := s.SyncSource(srcID, nil)
		if err != nil {
			t.Fatalf("SyncSource #%d: %v", i+1, err)
		}
		if res.JobsFailed != 0 {
			t.Errorf("sync #%d JobsFailed = %d, want 0", i+1, res.JobsFailed)
		}
	}

	jobs, err := d.ListReplicatedJobs(srcID)
	if err != nil {
		t.Fatalf("ListReplicatedJobs: %v", err)
	}
	var names []string
	for _, j := range jobs {
		names = append(names, j.Name)
	}
	want := []string{"[peerB] legacy", "[peerB] nightly"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("replicated jobs = %v, want %v", names, want)
	}
	if got := rpRequests.Load(); got != 4 {
		t.Errorf("restore-point requests = %d, want 4 (2 local jobs x 2 syncs)", got)
	}

	src, err := d.GetReplicationSource(srcID)
	if err != nil {
		t.Fatalf("GetReplicationSource: %v", err)
	}
	if src.LastSyncStatus != "success" {
		t.Errorf("LastSyncStatus = %q, want success", src.LastSyncStatus)
	}
}

func TestClientListJobsDecodesSourceID(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"id":1,"name":"a","source_id":3},{"id":2,"name":"b"}]`))
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	jobs, err := c.ListJobs()
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if len(jobs) != 2 || jobs[0].SourceID != 3 || jobs[1].SourceID != 0 {
		t.Errorf("jobs = %+v, want SourceID 3 then 0", jobs)
	}
}

func TestRemoteJobDecodesAndPropagatesContainerImageDigestOnly(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"id":1,"name":"digest-job","container_image_digest_only":true},{"id":2,"name":"legacy-job"}]`))
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	jobs, err := c.ListJobs()
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if len(jobs) != 2 || !jobs[0].ContainerImageDigestOnly || jobs[1].ContainerImageDigestOnly {
		t.Fatalf("RemoteJobs = %+v, want [true, false]", jobs)
	}

	d := openTestDB(t)
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "local", Type: "local", Config: `{"path":"` + t.TempDir() + `"}`,
	})
	if err != nil {
		t.Fatalf("CreateStorageDestination: %v", err)
	}
	srcID, err := d.CreateReplicationSource(db.ReplicationSource{
		Name: "peer", Type: "remote_vault", URL: srv.URL, StorageDestID: destID,
	})
	if err != nil {
		t.Fatalf("CreateReplicationSource: %v", err)
	}
	src, err := d.GetReplicationSource(srcID)
	if err != nil {
		t.Fatalf("GetReplicationSource: %v", err)
	}
	syncer := NewSyncer(d, ws.NewHub())
	localID, err := syncer.ensureLocalJob(src, destID, jobs[0])
	if err != nil {
		t.Fatalf("ensureLocalJob: %v", err)
	}
	got, err := d.GetJob(localID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if !got.ContainerImageDigestOnly {
		t.Fatalf("replicated job ContainerImageDigestOnly = false, want true")
	}
}
