package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/webdav"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

const (
	runnerTestDigestC = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
)

type fakeContainerSpec struct {
	id             string
	name           string
	volSource      string
	imageTag       string
	runningImageID string
	created        string
	absent         bool
}

// fakeMultiContainerDocker is a stateful fake Docker daemon over HTTP that
// supports multi-container classic backup, chain transitions, image.tar loads,
// and deterministic TOCTOU hooks.
type fakeMultiContainerDocker struct {
	mu             sync.Mutex
	containers     map[string]*fakeContainerSpec // key: container name
	tags           map[string]string             // tag or repo@digest -> image ID
	repoDigests    map[string][]string           // image ID -> RepoDigests
	remote         map[string]string             // pullable ref -> image ID
	remoteDigests  map[string][]string           // pullable ref -> RepoDigests
	imageSaveCalls map[string]int                // image tag -> ImageSave count
	imageLoadCalls int
	pullCalls      []string
	createdImages  map[string][]string // container name -> created image IDs
	createdIDs     int
	containerImg   map[string]string // restored cid -> image ID
	containerName  map[string]string // restored cid -> name
	inspectCounts  map[string]int    // container name -> inspect count
	onInspect      func(name string, count int, spec *fakeContainerSpec)
}

func newFakeMultiContainerDocker() *fakeMultiContainerDocker {
	return &fakeMultiContainerDocker{
		containers:     map[string]*fakeContainerSpec{},
		tags:           map[string]string{},
		repoDigests:    map[string][]string{},
		remote:         map[string]string{},
		remoteDigests:  map[string][]string{},
		imageSaveCalls: map[string]int{},
		createdImages:  map[string][]string{},
		containerImg:   map[string]string{},
		containerName:  map[string]string{},
		inspectCounts:  map[string]int{},
	}
}

func (s *fakeMultiContainerDocker) addContainer(name, volSource, imageTag, runningID string, repoDigests []string) *fakeContainerSpec {
	s.mu.Lock()
	defer s.mu.Unlock()
	spec := &fakeContainerSpec{
		id:             name + "-id",
		name:           name,
		volSource:      volSource,
		imageTag:       imageTag,
		runningImageID: runningID,
		created:        time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339Nano),
	}
	s.containers[name] = spec
	s.tags[imageTag] = runningID
	s.repoDigests[runningID] = repoDigests
	return spec
}

func (s *fakeMultiContainerDocker) findContainerLocked(ref string) *fakeContainerSpec {
	if c, ok := s.containers[ref]; ok && !c.absent {
		return c
	}
	for _, c := range s.containers {
		if !c.absent && c.id == ref {
			return c
		}
	}
	return nil
}

func (s *fakeMultiContainerDocker) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.47")
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path

		s.mu.Lock()
		defer s.mu.Unlock()

		switch {
		case strings.HasSuffix(p, "/_ping"):
			_, _ = w.Write([]byte("OK"))
		case strings.HasSuffix(p, "/containers/json"):
			var list []map[string]any
			for _, c := range s.containers {
				if c.absent {
					continue
				}
				list = append(list, map[string]any{
					"Id":    c.id,
					"Names": []string{"/" + c.name},
					"State": "running",
					"Image": c.imageTag,
				})
			}
			_ = json.NewEncoder(w).Encode(list)
		case r.Method == http.MethodGet && strings.Contains(p, "/containers/") && strings.HasSuffix(p, "/json"):
			parts := strings.Split(strings.TrimSuffix(p, "/json"), "/containers/")
			ref := ""
			if len(parts) == 2 {
				ref = parts[1]
			}
			if imgID, ok := s.containerImg[ref]; ok {
				name := s.containerName[ref]
				tag := ""
				if orig := s.containers[name]; orig != nil {
					tag = orig.imageTag
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Id":     ref,
					"Name":   "/" + name,
					"Image":  imgID,
					"Config": map[string]any{"Image": tag, "Labels": map[string]string{}},
					"State":  map[string]any{"Running": true, "Status": "running"},
				})
				return
			}
			c := s.findContainerLocked(ref)
			if c == nil {
				http.Error(w, `{"message":"no such container"}`, http.StatusNotFound)
				return
			}
			s.inspectCounts[c.name]++
			if s.onInspect != nil {
				s.onInspect(c.name, s.inspectCounts[c.name], c)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":      c.id,
				"Name":    "/" + c.name,
				"Created": c.created,
				"Image":   c.runningImageID,
				"Config":  map[string]any{"Image": c.imageTag, "Labels": map[string]string{}},
				"HostConfig": map[string]any{
					"Binds": []string{c.volSource + ":/config"},
				},
				"Mounts": []map[string]any{{"Type": "bind", "Source": c.volSource, "Destination": "/config", "RW": true}},
				"State":  map[string]any{"Running": true, "Status": "running"},
			})
		case r.Method == http.MethodPost && strings.Contains(p, "/containers/create"):
			var body struct {
				Image string `json:"Image"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			cname := r.URL.Query().Get("name")
			resolvedID := s.tags[body.Image]
			s.createdImages[cname] = append(s.createdImages[cname], resolvedID)
			s.createdIDs++
			cid := "restored-cid-" + string(rune('0'+s.createdIDs))
			s.containerImg[cid] = resolvedID
			s.containerName[cid] = cname
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": cid})
		case r.Method == http.MethodPost && strings.Contains(p, "/containers/") && (strings.HasSuffix(p, "/stop") || strings.HasSuffix(p, "/start")):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.Contains(p, "/containers/"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/images/get"):
			names := r.URL.Query()["names"]
			key := ""
			if len(names) > 0 {
				key = names[0]
			}
			s.imageSaveCalls[key]++
			w.Header().Set("Content-Type", "application/x-tar")
			_, _ = w.Write(make([]byte, 1024))
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/images/load"):
			_, _ = io.Copy(io.Discard, r.Body)
			s.imageLoadCalls++
			_, _ = w.Write([]byte(`{"stream":"Loaded image"}` + "\n"))
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/images/create"):
			ref := r.URL.Query().Get("fromImage")
			if tag := r.URL.Query().Get("tag"); tag != "" {
				if strings.HasPrefix(tag, "sha256:") {
					ref = ref + "@" + tag
				} else {
					ref = ref + ":" + tag
				}
			}
			s.pullCalls = append(s.pullCalls, ref)
			if imgID, ok := s.remote[ref]; ok {
				s.tags[ref] = imgID
				if digs := s.remoteDigests[ref]; len(digs) > 0 {
					s.repoDigests[imgID] = digs
				}
				_, _ = w.Write([]byte(`{"status":"Pull complete"}` + "\n"))
				return
			}
			http.Error(w, `{"message":"manifest unknown"}`, http.StatusNotFound)
		case r.Method == http.MethodPost && strings.Contains(p, "/images/") && strings.HasSuffix(p, "/tag"):
			parts := strings.Split(strings.TrimSuffix(p, "/tag"), "/images/")
			src := ""
			if len(parts) == 2 {
				src = parts[1]
			}
			target := r.URL.Query().Get("repo")
			if tag := r.URL.Query().Get("tag"); tag != "" {
				target += ":" + tag
			}
			imgID := src
			if mapped, ok := s.tags[src]; ok {
				imgID = mapped
			}
			s.tags[target] = imgID
			if short := strings.TrimPrefix(target, "docker.io/library/"); short != target {
				s.tags[short] = imgID
			}
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.Contains(p, "/images/") && strings.HasSuffix(p, "/json"):
			parts := strings.Split(strings.TrimSuffix(p, "/json"), "/images/")
			ref := ""
			if len(parts) == 2 {
				ref = parts[1]
			}
			imgID, ok := s.tags[ref]
			if !ok {
				if _, exists := s.repoDigests[ref]; exists {
					imgID, ok = ref, true
				}
			}
			if !ok {
				http.Error(w, `{"message":"no such image"}`, http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":          imgID,
				"RepoDigests": s.repoDigests[imgID],
			})
		default:
			http.NotFound(w, r)
		}
	})
}

func writeStaleFile(t *testing.T, dir, name, body string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-3 * time.Hour)
	for _, target := range []string{p, dir} {
		if err := os.Chtimes(target, stale, stale); err != nil {
			t.Fatal(err)
		}
	}
}

func listRPsOldestFirst(t *testing.T, d *db.DB, jobID int64) []db.RestorePoint {
	t.Helper()
	rps, err := d.ListRestorePoints(jobID)
	if err != nil {
		t.Fatalf("ListRestorePoints: %v", err)
	}
	// ListRestorePoints returns newest first; reverse to oldest-first.
	for i, j := 0, len(rps)-1; i < j; i, j = i+1, j-1 {
		rps[i], rps[j] = rps[j], rps[i]
	}
	return rps
}

func listRPsForDestOldestFirst(t *testing.T, d *db.DB, jobID, destID int64) []db.RestorePoint {
	t.Helper()
	all := listRPsOldestFirst(t, d, jobID)
	var out []db.RestorePoint
	for _, rp := range all {
		if rp.StorageDestID == destID {
			out = append(out, rp)
		}
	}
	return out
}

func runItemResultByName(t *testing.T, run db.JobRun, name string) map[string]any {
	t.Helper()
	var entries []map[string]any
	if err := json.Unmarshal([]byte(run.Log), &entries); err != nil {
		t.Fatalf("parsing run.Log %q: %v", run.Log, err)
	}
	for _, e := range entries {
		if e["name"] == name {
			return e
		}
	}
	t.Fatalf("item %q not found in run.Log: %+v", name, entries)
	return nil
}

// TestRunner_DigestOnlyChainTogglePromotesFullBackup verifies AC1:
// toggling a Job from archive to digest-only (or digest-only to archive)
// promotes the next run to a Full Backup with ParentRestorePointID = 0 (and
// JobRun.BackupType = "full") across both incremental and differential chains,
// including when the parent is a legacy Restore Point with no item_image_formats.
func TestRunner_DigestOnlyChainTogglePromotesFullBackup(t *testing.T) {
	for _, chainType := range []string{"incremental", "differential"} {
		t.Run(chainType, func(t *testing.T) {
			volDir := t.TempDir()
			writeStaleFile(t, volDir, "state.txt", "v1")

			fake := newFakeMultiContainerDocker()
			fake.addContainer("web", volDir, "nginx:1.27", "sha256:web-v1", []string{"nginx@" + runnerTestDigestA})
			srv := httptest.NewServer(fake.handler())
			t.Cleanup(srv.Close)
			bindFakeDocker(t, srv)

			r, d := newTestRunner(t)
			storageDir := t.TempDir()
			dest := createLocalDest(t, d, storageDir)

			job := db.Job{
				Name:                     "toggle-" + chainType,
				StorageDestID:            dest.ID,
				BackupTypeChain:          chainType,
				Enabled:                  true,
				Compression:              "none",
				Encryption:               "none",
				ContainerMode:            "one_by_one",
				VerifyBackup:             true,
				ContainerImageDigestOnly: false,
			}
			jobID, err := d.CreateJob(job)
			if err != nil {
				t.Fatal(err)
			}
			job.ID = jobID
			itemSettings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false})
			if _, err := d.AddJobItem(db.JobItem{
				JobID: jobID, ItemType: "container", ItemName: "web", ItemID: "web-id", Settings: string(itemSettings),
			}); err != nil {
				t.Fatal(err)
			}

			// Run 1 (archive): initial Full Backup.
			r.RunJob(jobID)
			// Run 2 (archive): stays incremental/differential off RP1.
			r.RunJob(jobID)

			rps := listRPsOldestFirst(t, d, jobID)
			if len(rps) != 2 {
				t.Fatalf("after 2 archive runs: got %d RPs, want 2", len(rps))
			}
			if rps[0].BackupType != "full" || rps[0].ParentRestorePointID != 0 {
				t.Fatalf("RP1 = %+v, want full with parent 0", rps[0])
			}
			if rps[1].BackupType != chainType || rps[1].ParentRestorePointID != rps[0].ID {
				t.Fatalf("RP2 = %+v, want %s with parent %d", rps[1], chainType, rps[0].ID)
			}

			// Toggle archive -> digest-only: Run 3 MUST promote to Full Backup (ParentRestorePointID = 0).
			job.ContainerImageDigestOnly = true
			if err := d.UpdateJob(job); err != nil {
				t.Fatal(err)
			}
			r.RunJob(jobID)

			runs, err := d.GetJobRuns(jobID, 1)
			if err != nil || len(runs) != 1 || runs[0].Status != "completed" || runs[0].BackupType != "full" {
				t.Fatalf("Run 3 = %+v (err=%v), want completed full", runs, err)
			}
			rps = listRPsOldestFirst(t, d, jobID)
			if len(rps) != 3 {
				t.Fatalf("after toggle to digest-only: got %d RPs, want 3", len(rps))
			}
			if rps[2].BackupType != "full" || rps[2].ParentRestorePointID != 0 {
				t.Fatalf("RP3 = %+v, want full with parent 0", rps[2])
			}
			if got := rps[2].ItemImageFormats()["web"]; got != db.ImageFormatDigest {
				t.Fatalf("RP3 format = %q, want digest", got)
			}

			// Run 4 (still digest-only): stays incremental/differential off RP3.
			r.RunJob(jobID)
			rps = listRPsOldestFirst(t, d, jobID)
			if len(rps) != 4 {
				t.Fatalf("after 2nd digest-only run: got %d RPs, want 4", len(rps))
			}
			if rps[3].BackupType != chainType || rps[3].ParentRestorePointID != rps[2].ID {
				t.Fatalf("RP4 = %+v, want %s with parent %d", rps[3], chainType, rps[2].ID)
			}

			// Toggle digest-only -> archive: Run 5 MUST promote to Full Backup (ParentRestorePointID = 0).
			job.ContainerImageDigestOnly = false
			if err := d.UpdateJob(job); err != nil {
				t.Fatal(err)
			}
			r.RunJob(jobID)

			runs, err = d.GetJobRuns(jobID, 1)
			if err != nil || len(runs) != 1 || runs[0].Status != "completed" || runs[0].BackupType != "full" {
				t.Fatalf("Run 5 = %+v (err=%v), want completed full", runs, err)
			}
			rps = listRPsOldestFirst(t, d, jobID)
			if len(rps) != 5 {
				t.Fatalf("after toggle to archive: got %d RPs, want 5", len(rps))
			}
			if rps[4].BackupType != "full" || rps[4].ParentRestorePointID != 0 {
				t.Fatalf("RP5 = %+v, want full with parent 0", rps[4])
			}
			if got := rps[4].ItemImageFormats()["web"]; got != db.ImageFormatArchive {
				t.Fatalf("RP5 format = %q, want archive", got)
			}
		})
	}

	t.Run("legacy parent restore point without item_image_formats promotes on toggle to digest-only", func(t *testing.T) {
		volDir := t.TempDir()
		writeStaleFile(t, volDir, "state.txt", "v1")

		fake := newFakeMultiContainerDocker()
		fake.addContainer("web", volDir, "nginx:1.27", "sha256:web-v1", []string{"nginx@" + runnerTestDigestA})
		srv := httptest.NewServer(fake.handler())
		t.Cleanup(srv.Close)
		bindFakeDocker(t, srv)

		r, d := newTestRunner(t)
		storageDir := t.TempDir()
		dest := createLocalDest(t, d, storageDir)

		jobID, err := d.CreateJob(db.Job{
			Name:                     "legacy-toggle",
			StorageDestID:            dest.ID,
			BackupTypeChain:          "incremental",
			Enabled:                  true,
			Compression:              "none",
			Encryption:               "none",
			ContainerMode:            "one_by_one",
			ContainerImageDigestOnly: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		itemSettings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false})
		if _, err := d.AddJobItem(db.JobItem{
			JobID: jobID, ItemType: "container", ItemName: "web", ItemID: "web-id", Settings: string(itemSettings),
		}); err != nil {
			t.Fatal(err)
		}

		// Seed a legacy pre-#665 full Restore Point with NO item_image_formats.
		legacyRunID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "completed", BackupType: "full", ItemsTotal: 1, ItemsDone: 1})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.CreateRestorePoint(db.RestorePoint{
			JobRunID:      legacyRunID,
			JobID:         jobID,
			StorageDestID: dest.ID,
			BackupType:    "full",
			StoragePath:   "legacy-toggle/2026-01-01_000000",
			Metadata:      `{"items":1,"item_sizes":{"web":2048},"item_types":{"web":"container"}}`,
		}); err != nil {
			t.Fatal(err)
		}

		r.RunJob(jobID)

		rps := listRPsOldestFirst(t, d, jobID)
		if len(rps) != 2 {
			t.Fatalf("got %d RPs, want 2", len(rps))
		}
		if rps[1].BackupType != "full" || rps[1].ParentRestorePointID != 0 {
			t.Fatalf("new RP after legacy archive parent = %+v, want full with parent 0", rps[1])
		}
	})
}

// TestRunner_DigestOnlyFallbackAndReturnPromoteFullBackup verifies AC2:
// falling back from digest-only to archive (digest unavailable) and later
// returning to digest-only begins a new Full Backup Chain on each transition,
// without downgrading the fallback run to Partial Backup.
func TestRunner_DigestOnlyFallbackAndReturnPromoteFullBackup(t *testing.T) {
	volDir := t.TempDir()
	writeStaleFile(t, volDir, "state.txt", "v1")

	fake := newFakeMultiContainerDocker()
	spec := fake.addContainer("web", volDir, "nginx:1.27", "sha256:web-v1", []string{"nginx@" + runnerTestDigestA})
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	bindFakeDocker(t, srv)

	r, d := newTestRunner(t)
	storageDir := t.TempDir()
	dest := createLocalDest(t, d, storageDir)

	jobID, err := d.CreateJob(db.Job{
		Name:                     "fallback-return",
		StorageDestID:            dest.ID,
		BackupTypeChain:          "incremental",
		Enabled:                  true,
		Compression:              "none",
		Encryption:               "none",
		ContainerMode:            "one_by_one",
		VerifyBackup:             true,
		ContainerImageDigestOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	itemSettings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false})
	if _, err := d.AddJobItem(db.JobItem{
		JobID: jobID, ItemType: "container", ItemName: "web", ItemID: "web-id", Settings: string(itemSettings),
	}); err != nil {
		t.Fatal(err)
	}

	// Run 1: digest-only Full Backup.
	r.RunJob(jobID)

	// Container switches to local digest-less image -> fallback to archive MUST promote to Full Backup.
	fake.mu.Lock()
	spec.imageTag = "my-local:dev"
	spec.runningImageID = "sha256:local-only"
	fake.tags["my-local:dev"] = "sha256:local-only"
	fake.repoDigests["sha256:local-only"] = nil
	fake.mu.Unlock()

	r.RunJob(jobID)
	runs, err := d.GetJobRuns(jobID, 1)
	if err != nil || len(runs) != 1 || runs[0].Status != "completed" || runs[0].BackupType != "full" {
		t.Fatalf("fallback Run 2 = %+v (err=%v), want completed full", runs, err)
	}
	if warn, _ := runItemResultByName(t, runs[0], "web")["image_fallback_warning"].(string); warn == "" {
		t.Fatal("expected image_fallback_warning on fallback Run 2")
	}

	// Run 3: still digest-less -> stays incremental off RP2.
	r.RunJob(jobID)

	// Container returns to registry image with sha256 digest -> MUST promote to Full Backup again.
	fake.mu.Lock()
	spec.imageTag = "nginx:1.27"
	spec.runningImageID = "sha256:web-v2"
	fake.tags["nginx:1.27"] = "sha256:web-v2"
	fake.repoDigests["sha256:web-v2"] = []string{"nginx@" + runnerTestDigestB}
	fake.mu.Unlock()

	r.RunJob(jobID)
	runs, err = d.GetJobRuns(jobID, 1)
	if err != nil || len(runs) != 1 || runs[0].Status != "completed" || runs[0].BackupType != "full" {
		t.Fatalf("return Run 4 = %+v (err=%v), want completed full", runs, err)
	}

	rps := listRPsOldestFirst(t, d, jobID)
	if len(rps) != 4 {
		t.Fatalf("got %d RPs, want 4", len(rps))
	}
	if rps[0].BackupType != "full" || rps[0].ParentRestorePointID != 0 || rps[0].ItemImageFormats()["web"] != db.ImageFormatDigest {
		t.Fatalf("RP1 = %+v", rps[0])
	}
	if rps[1].BackupType != "full" || rps[1].ParentRestorePointID != 0 || rps[1].ItemImageFormats()["web"] != db.ImageFormatArchive {
		t.Fatalf("RP2 (fallback) = %+v, want full parent=0 archive", rps[1])
	}
	if _, err := os.Stat(filepath.Join(storageDir, rps[1].StoragePath, "web", "image.tar")); err != nil {
		t.Fatalf("expected image.tar on fallback RP2: %v", err)
	}
	if rps[2].BackupType != "incremental" || rps[2].ParentRestorePointID != rps[1].ID || rps[2].ItemImageFormats()["web"] != db.ImageFormatArchive {
		t.Fatalf("RP3 (steady archive) = %+v, want incremental parent=%d archive", rps[2], rps[1].ID)
	}
	if rps[3].BackupType != "full" || rps[3].ParentRestorePointID != 0 || rps[3].ItemImageFormats()["web"] != db.ImageFormatDigest {
		t.Fatalf("RP4 (return to digest) = %+v, want full parent=0 digest", rps[3])
	}
	if _, err := os.Stat(filepath.Join(storageDir, rps[3].StoragePath, "web", "image.tar")); !os.IsNotExist(err) {
		t.Fatalf("unexpected image.tar on digest-only RP4: %v", err)
	}
}

// TestRunner_DigestOnlyMixedJobStaysIncrementalAndDifferential verifies AC3:
// a multi-container incremental or differential Job with one registry container
// (digest) and one always-local container (archive) takes ONE initial Full
// Backup and stays incremental/differential on subsequent runs while neither
// container changes format, and restores both containers accurately.
func TestRunner_DigestOnlyMixedJobStaysIncrementalAndDifferential(t *testing.T) {
	for _, chainType := range []string{"incremental", "differential"} {
		t.Run(chainType, func(t *testing.T) {
			webVol := t.TempDir()
			localVol := t.TempDir()
			writeStaleFile(t, webVol, "web.txt", "web-v1")
			writeStaleFile(t, localVol, "local.txt", "local-v1")

			fake := newFakeMultiContainerDocker()
			fake.addContainer("web", webVol, "nginx:1.27", "sha256:web-v1", []string{"nginx@" + runnerTestDigestA})
			fake.addContainer("localapp", localVol, "my-local:dev", "sha256:local-v1", nil)
			srv := httptest.NewServer(fake.handler())
			t.Cleanup(srv.Close)
			bindFakeDocker(t, srv)

			r, d := newTestRunner(t)
			storageDir := t.TempDir()
			dest := createLocalDest(t, d, storageDir)

			jobID, err := d.CreateJob(db.Job{
				Name:                     "mixed-" + chainType,
				StorageDestID:            dest.ID,
				BackupTypeChain:          chainType,
				Enabled:                  true,
				Compression:              "none",
				Encryption:               "none",
				ContainerMode:            "one_by_one",
				VerifyBackup:             true,
				ContainerImageDigestOnly: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			itemSettings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false})
			for _, name := range []string{"web", "localapp"} {
				if _, err := d.AddJobItem(db.JobItem{
					JobID: jobID, ItemType: "container", ItemName: name, ItemID: name + "-id", Settings: string(itemSettings),
				}); err != nil {
					t.Fatal(err)
				}
			}

			// Run 1: initial Full Backup.
			r.RunJob(jobID)
			// Touch a new file in localVol so Run 2 captures a real volume delta.
			if err := os.WriteFile(filepath.Join(localVol, "delta.txt"), []byte("delta-v2"), 0o600); err != nil {
				t.Fatal(err)
			}
			// Run 2 & Run 3: MUST stay incremental / differential (zero format transitions).
			r.RunJob(jobID)
			r.RunJob(jobID)

			rps := listRPsOldestFirst(t, d, jobID)
			if len(rps) != 3 {
				t.Fatalf("got %d RPs, want 3", len(rps))
			}
			if rps[0].BackupType != "full" || rps[0].ParentRestorePointID != 0 {
				t.Fatalf("RP1 = %+v, want full parent=0", rps[0])
			}
			if rps[1].BackupType != chainType || rps[1].ParentRestorePointID != rps[0].ID {
				t.Fatalf("RP2 = %+v, want %s parent=%d", rps[1], chainType, rps[0].ID)
			}
			wantRP3Parent := rps[1].ID
			if chainType == "differential" {
				wantRP3Parent = rps[0].ID
			}
			if rps[2].BackupType != chainType || rps[2].ParentRestorePointID != wantRP3Parent {
				t.Fatalf("RP3 = %+v, want %s parent=%d", rps[2], chainType, wantRP3Parent)
			}
			for i, rp := range rps {
				fmts := rp.ItemImageFormats()
				if fmts["web"] != db.ImageFormatDigest || fmts["localapp"] != db.ImageFormatArchive {
					t.Fatalf("RP%d item_image_formats = %v, want web=digest localapp=archive", i+1, fmts)
				}
			}
			// localapp should only have saved image.tar on the initial Full Backup (created timestamp is old).
			if got := fake.imageSaveCalls["my-local:dev"]; got != 1 {
				t.Fatalf("ImageSave(my-local:dev) = %d, want 1 (initial full only)", got)
			}
			if got := fake.imageSaveCalls["nginx:1.27"]; got != 0 {
				t.Fatalf("ImageSave(nginx:1.27) = %d, want 0", got)
			}

			// Restore RP3 for BOTH containers: web pins digestA, localapp inherits image.tar from RP1.
			wantWebDigest := "docker.io/library/nginx@" + runnerTestDigestA
			fake.mu.Lock()
			fake.tags["nginx:1.27"] = "sha256:web-moved"
			delete(fake.repoDigests, "sha256:web-v1")
			fake.remote[wantWebDigest] = "sha256:web-v1"
			fake.remoteDigests[wantWebDigest] = []string{"nginx@" + runnerTestDigestA}
			fake.mu.Unlock()

			restoreDest := t.TempDir()
			r.RunRestore(rps[2], []RestoreTarget{
				{Name: "web", Type: "container"},
				{Name: "localapp", Type: "container"},
			}, restoreDest, "")

			runs, err := d.GetJobRuns(jobID, 1)
			if err != nil || len(runs) != 1 || runs[0].RunType != "restore" || runs[0].Status != "completed" {
				t.Fatalf("restore run = %+v (err=%v), want completed", runs, err)
			}
			if imgs := fake.createdImages["web"]; len(imgs) != 1 || imgs[0] != "sha256:web-v1" {
				t.Fatalf("restored web images = %v, want [sha256:web-v1]", imgs)
			}
			if fake.imageLoadCalls != 1 {
				t.Fatalf("ImageLoad calls = %d, want 1 (inherited image.tar for localapp)", fake.imageLoadCalls)
			}
			if got, err := os.ReadFile(filepath.Join(restoreDest, filepath.Base(localVol), "local.txt")); err != nil || string(got) != "local-v1" {
				t.Fatalf("restored localapp base file = %q (err=%v), want local-v1", got, err)
			}
			if got, err := os.ReadFile(filepath.Join(restoreDest, filepath.Base(localVol), "delta.txt")); err != nil || string(got) != "delta-v2" {
				t.Fatalf("restored localapp delta file = %q (err=%v), want delta-v2", got, err)
			}
		})
	}
}

// TestRunner_DigestOnlyImageOnlyChangesInChainRestoreDistinctDigests verifies AC4:
// successive captures in the same digest-only chain — including captures where
// ONLY the image digest changed and volumes did not — record and restore each
// point's distinct digest accurately.
func TestRunner_DigestOnlyImageOnlyChangesInChainRestoreDistinctDigests(t *testing.T) {
	volDir := t.TempDir()
	writeStaleFile(t, volDir, "state.txt", "unchanged-volume")

	digestA := "docker.io/library/nginx@" + runnerTestDigestA
	digestB := "docker.io/library/nginx@" + runnerTestDigestB
	digestC := "docker.io/library/nginx@" + runnerTestDigestC

	fake := newFakeMultiContainerDocker()
	spec := fake.addContainer("web", volDir, "nginx:1.27", "sha256:img-v1", []string{"nginx@" + runnerTestDigestA})
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	bindFakeDocker(t, srv)

	r, d := newTestRunner(t)
	storageDir := t.TempDir()
	dest := createLocalDest(t, d, storageDir)

	jobID, err := d.CreateJob(db.Job{
		Name:                     "digest-chain-updates",
		StorageDestID:            dest.ID,
		BackupTypeChain:          "incremental",
		Enabled:                  true,
		Compression:              "none",
		Encryption:               "none",
		ContainerMode:            "one_by_one",
		VerifyBackup:             true,
		ContainerImageDigestOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	itemSettings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false})
	if _, err := d.AddJobItem(db.JobItem{
		JobID: jobID, ItemType: "container", ItemName: "web", ItemID: "web-id", Settings: string(itemSettings),
	}); err != nil {
		t.Fatal(err)
	}

	// Run 1 (Full): digestA (writes volume listing).
	r.RunJob(jobID)

	// Update ONLY the running image digest (digestA -> digestB); volume and Created stay untouched.
	fake.mu.Lock()
	spec.runningImageID = "sha256:img-v2"
	fake.tags["nginx:1.27"] = "sha256:img-v2"
	fake.repoDigests["sha256:img-v2"] = []string{"nginx@" + runnerTestDigestB}
	fake.mu.Unlock()

	// Run 2 (Incremental off RP1 which has the parent listing): volumes are skipped
	// as unchanged, yet the image-only digest change MUST NOT be marked unchanged.
	r.RunJob(jobID)
	runs, _ := d.GetJobRuns(jobID, 1)
	if unchanged, _ := runItemResultByName(t, runs[0], "web")["unchanged"].(bool); unchanged {
		t.Fatal("Run 2 (image-only digest change) was marked unchanged, want changed")
	}

	// Update ONLY the running image digest again (digestB -> digestC).
	fake.mu.Lock()
	spec.runningImageID = "sha256:img-v3"
	fake.tags["nginx:1.27"] = "sha256:img-v3"
	fake.repoDigests["sha256:img-v3"] = []string{"nginx@" + runnerTestDigestC}
	fake.mu.Unlock()

	// Run 3 (Incremental): digestC.
	r.RunJob(jobID)
	runs, _ = d.GetJobRuns(jobID, 1)
	if unchanged, _ := runItemResultByName(t, runs[0], "web")["unchanged"].(bool); unchanged {
		t.Fatal("Run 3 (image-only digest change B->C) was marked unchanged, want changed")
	}

	// Run 4 (Incremental off RP3): identical digestC + unchanged volume -> marked unchanged,
	// while still writing image_ref.json with digestC.
	r.RunJob(jobID)
	runs, _ = d.GetJobRuns(jobID, 1)
	if unchanged, _ := runItemResultByName(t, runs[0], "web")["unchanged"].(bool); !unchanged {
		t.Fatalf("Run 4 (same digestC, unchanged volume) unchanged=%v, want true (log=%s)", unchanged, runs[0].Log)
	}

	rps := listRPsOldestFirst(t, d, jobID)
	if len(rps) != 4 {
		t.Fatalf("got %d RPs, want 4", len(rps))
	}
	wantDigests := []string{digestA, digestB, digestC, digestC}
	for i, rp := range rps {
		// RP2 archived no volume (unchanged), so it holds no volume listing:
		// Run 3 captures the volume in full, and a run whose every item is
		// captured in full is recorded as a new chain boundary (#957).
		if i == 0 || i == 2 {
			if rp.BackupType != "full" || rp.ParentRestorePointID != 0 {
				t.Fatalf("RP%d = %+v, want full parent=0", i+1, rp)
			}
		} else {
			if rp.BackupType != "incremental" || rp.ParentRestorePointID != rps[i-1].ID {
				t.Fatalf("RP%d = %+v, want incremental parent=%d", i+1, rp, rps[i-1].ID)
			}
		}
		if got := rp.ItemImageDigests()["web"]; got != wantDigests[i] {
			t.Fatalf("RP%d digest = %q, want %q", i+1, got, wantDigests[i])
		}
		if _, err := os.Stat(filepath.Join(storageDir, rp.StoragePath, "web", engine.ContainerImageRefFile)); err != nil {
			t.Fatalf("RP%d missing %s: %v", i+1, engine.ContainerImageRefFile, err)
		}
	}
	// Confirm RP2 genuinely skipped archiving the unchanged volume while recording digestB.
	rp2Entries, err := os.ReadDir(filepath.Join(storageDir, rps[1].StoragePath, "web"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range rp2Entries {
		if strings.HasPrefix(e.Name(), "volume_") {
			t.Fatalf("RP2 archived unchanged volume %s, want image-only incremental step", e.Name())
		}
	}

	// Move mutable tag to an unrelated v99 and make v1/v2/v3 pullable only by their canonical digests.
	fake.mu.Lock()
	fake.tags = map[string]string{"nginx:1.27": "sha256:img-v99"}
	fake.repoDigests = map[string][]string{"sha256:img-v99": nil}
	fake.remote[digestA] = "sha256:img-v1"
	fake.remoteDigests[digestA] = []string{"nginx@" + runnerTestDigestA}
	fake.remote[digestB] = "sha256:img-v2"
	fake.remoteDigests[digestB] = []string{"nginx@" + runnerTestDigestB}
	fake.remote[digestC] = "sha256:img-v3"
	fake.remoteDigests[digestC] = []string{"nginx@" + runnerTestDigestC}
	fake.mu.Unlock()

	for _, tc := range []struct {
		name      string
		rp        db.RestorePoint
		wantImgID string
	}{
		{"RP1 (digestA)", rps[0], "sha256:img-v1"},
		{"RP2 (digestB, image-only step)", rps[1], "sha256:img-v2"},
		{"RP3 (digestC)", rps[2], "sha256:img-v3"},
		{"RP4 (digestC, unchanged step)", rps[3], "sha256:img-v3"},
	} {
		fake.mu.Lock()
		fake.createdImages["web"] = nil
		fake.mu.Unlock()

		restoreDest := t.TempDir()
		r.RunRestore(tc.rp, []RestoreTarget{{Name: "web", Type: "container"}}, restoreDest, "")
		restoreRuns, err := d.GetJobRuns(jobID, 1)
		if err != nil || len(restoreRuns) != 1 || restoreRuns[0].Status != "completed" {
			t.Fatalf("%s restore run = %+v (err=%v), want completed", tc.name, restoreRuns, err)
		}
		if got := fake.createdImages["web"]; len(got) != 1 || got[0] != tc.wantImgID {
			t.Fatalf("%s restored images = %v, want [%s]", tc.name, got, tc.wantImgID)
		}
		if b, err := os.ReadFile(filepath.Join(restoreDest, filepath.Base(volDir), "state.txt")); err != nil || string(b) != "unchanged-volume" {
			t.Fatalf("%s restored volume = %q (err=%v), want unchanged-volume", tc.name, b, err)
		}
	}
}

// TestRunner_EncryptedDigestOnlyAndLegacyArchiveChains verifies AC5 end-to-end
// for encrypted classic chains: encrypted digest-only chains decrypt and merge
// the newest image_ref.json.age, and encrypted archive-only chains preserve
// legacy image.tar.age inheritance across incremental steps.
func TestRunner_EncryptedDigestOnlyAndLegacyArchiveChains(t *testing.T) {
	t.Run("encrypted digest-only chain merges newest image_ref.json.age and overlaid volumes", func(t *testing.T) {
		volDir := t.TempDir()
		writeStaleFile(t, volDir, "base.txt", "base-v1")

		digestB := "docker.io/library/nginx@" + runnerTestDigestB
		fake := newFakeMultiContainerDocker()
		spec := fake.addContainer("web", volDir, "nginx:1.27", "sha256:enc-v1", []string{"nginx@" + runnerTestDigestA})
		srv := httptest.NewServer(fake.handler())
		t.Cleanup(srv.Close)
		bindFakeDocker(t, srv)

		r, d := newTestRunner(t)
		if err := d.SetSetting("encryption_passphrase", "chain-secret-pass"); err != nil {
			t.Fatal(err)
		}
		storageDir := t.TempDir()
		dest := createLocalDest(t, d, storageDir)

		jobID, err := d.CreateJob(db.Job{
			Name:                     "enc-digest-chain",
			StorageDestID:            dest.ID,
			BackupTypeChain:          "incremental",
			Enabled:                  true,
			Compression:              "none",
			Encryption:               "age",
			ContainerMode:            "one_by_one",
			VerifyBackup:             true,
			ContainerImageDigestOnly: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		itemSettings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false})
		if _, err := d.AddJobItem(db.JobItem{
			JobID: jobID, ItemType: "container", ItemName: "web", ItemID: "web-id", Settings: string(itemSettings),
		}); err != nil {
			t.Fatal(err)
		}

		// Run 1: Full (digestA + base.txt).
		r.RunJob(jobID)

		// Run 2: Incremental (digestB + inc.txt).
		if err := os.WriteFile(filepath.Join(volDir, "inc.txt"), []byte("inc-v2"), 0o600); err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		spec.runningImageID = "sha256:enc-v2"
		fake.tags["nginx:1.27"] = "sha256:enc-v2"
		fake.repoDigests["sha256:enc-v2"] = []string{"nginx@" + runnerTestDigestB}
		fake.mu.Unlock()

		r.RunJob(jobID)

		rps := listRPsOldestFirst(t, d, jobID)
		if len(rps) != 2 || rps[1].BackupType != "incremental" || rps[1].ParentRestorePointID != rps[0].ID {
			t.Fatalf("encrypted digest chain RPs = %+v", rps)
		}
		// Verify encrypted sidecars exist on both steps and no plaintext image_ref.json or image.tar.
		for i, rp := range rps {
			itemDir := filepath.Join(storageDir, rp.StoragePath, "web")
			if _, err := os.Stat(filepath.Join(itemDir, engine.ContainerImageRefFile+".age")); err != nil {
				t.Fatalf("RP%d missing encrypted %s.age: %v", i+1, engine.ContainerImageRefFile, err)
			}
			if _, err := os.Stat(filepath.Join(itemDir, engine.ContainerImageRefFile)); !os.IsNotExist(err) {
				t.Fatalf("RP%d leaked plaintext %s", i+1, engine.ContainerImageRefFile)
			}
		}

		// Move mutable tag away and restore RP2 -> must decrypt RP2/image_ref.json.age and pin digestB!
		fake.mu.Lock()
		fake.tags = map[string]string{"nginx:1.27": "sha256:enc-v99"}
		fake.repoDigests = map[string][]string{"sha256:enc-v99": nil}
		fake.remote[digestB] = "sha256:enc-v2"
		fake.remoteDigests[digestB] = []string{"nginx@" + runnerTestDigestB}
		fake.mu.Unlock()

		restoreDest := t.TempDir()
		r.RunRestore(rps[1], []RestoreTarget{{Name: "web", Type: "container"}}, restoreDest, "chain-secret-pass")
		runs, _ := d.GetJobRuns(jobID, 1)
		if len(runs) != 1 || runs[0].Status != "completed" {
			t.Fatalf("encrypted digest restore run = %+v, want completed", runs)
		}
		if got := fake.createdImages["web"]; len(got) != 1 || got[0] != "sha256:enc-v2" {
			t.Fatalf("restored web images = %v, want [sha256:enc-v2]", got)
		}
		if b, err := os.ReadFile(filepath.Join(restoreDest, filepath.Base(volDir), "base.txt")); err != nil || string(b) != "base-v1" {
			t.Fatalf("restored base.txt = %q (err=%v)", b, err)
		}
		if b, err := os.ReadFile(filepath.Join(restoreDest, filepath.Base(volDir), "inc.txt")); err != nil || string(b) != "inc-v2" {
			t.Fatalf("restored inc.txt = %q (err=%v)", b, err)
		}
	})

	t.Run("encrypted legacy archive chain inherits image.tar.age on incremental restore", func(t *testing.T) {
		volDir := t.TempDir()
		writeStaleFile(t, volDir, "base.txt", "archive-base")

		fake := newFakeMultiContainerDocker()
		fake.addContainer("web", volDir, "nginx:1.27", "sha256:arc-v1", []string{"nginx@" + runnerTestDigestA})
		srv := httptest.NewServer(fake.handler())
		t.Cleanup(srv.Close)
		bindFakeDocker(t, srv)

		r, d := newTestRunner(t)
		if err := d.SetSetting("encryption_passphrase", "archive-secret-pass"); err != nil {
			t.Fatal(err)
		}
		storageDir := t.TempDir()
		dest := createLocalDest(t, d, storageDir)

		jobID, err := d.CreateJob(db.Job{
			Name:                     "enc-archive-chain",
			StorageDestID:            dest.ID,
			BackupTypeChain:          "incremental",
			Enabled:                  true,
			Compression:              "none",
			Encryption:               "age",
			ContainerMode:            "one_by_one",
			VerifyBackup:             true,
			ContainerImageDigestOnly: false,
		})
		if err != nil {
			t.Fatal(err)
		}
		itemSettings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false})
		if _, err := d.AddJobItem(db.JobItem{
			JobID: jobID, ItemType: "container", ItemName: "web", ItemID: "web-id", Settings: string(itemSettings),
		}); err != nil {
			t.Fatal(err)
		}

		// Run 1: Full (writes image.tar.age).
		r.RunJob(jobID)
		// Run 2: Incremental (only volume changed; omits image.tar.age).
		if err := os.WriteFile(filepath.Join(volDir, "inc.txt"), []byte("archive-inc"), 0o600); err != nil {
			t.Fatal(err)
		}
		r.RunJob(jobID)

		rps := listRPsOldestFirst(t, d, jobID)
		if len(rps) != 2 || rps[1].BackupType != "incremental" || rps[1].ParentRestorePointID != rps[0].ID {
			t.Fatalf("encrypted archive chain RPs = %+v", rps)
		}
		if _, err := os.Stat(filepath.Join(storageDir, rps[0].StoragePath, "web", "image.tar.age")); err != nil {
			t.Fatalf("RP1 missing image.tar.age: %v", err)
		}
		if _, err := os.Stat(filepath.Join(storageDir, rps[1].StoragePath, "web", "image.tar.age")); !os.IsNotExist(err) {
			t.Fatalf("RP2 should omit image.tar.age on unchanged image: %v", err)
		}

		restoreDest := t.TempDir()
		r.RunRestore(rps[1], []RestoreTarget{{Name: "web", Type: "container"}}, restoreDest, "archive-secret-pass")
		runs, _ := d.GetJobRuns(jobID, 1)
		if len(runs) != 1 || runs[0].Status != "completed" {
			t.Fatalf("encrypted archive restore run = %+v, want completed", runs)
		}
		if fake.imageLoadCalls != 1 {
			t.Fatalf("ImageLoad calls = %d, want 1 (inherited from encrypted RP1)", fake.imageLoadCalls)
		}
		if b, err := os.ReadFile(filepath.Join(restoreDest, filepath.Base(volDir), "base.txt")); err != nil || string(b) != "archive-base" {
			t.Fatalf("restored base.txt = %q (err=%v)", b, err)
		}
		if b, err := os.ReadFile(filepath.Join(restoreDest, filepath.Base(volDir), "inc.txt")); err != nil || string(b) != "archive-inc" {
			t.Fatalf("restored inc.txt = %q (err=%v)", b, err)
		}
	})
}

// TestRunner_DigestOnlyEdgeCasesAndTOCTOUGuard verifies:
//   - Stale/missing and coordinate-only (skip_backup) containers do NOT spuriously promote.
//   - Adding a brand-new digest-only container to an archive-only chain promotes to Full Backup.
//   - A partial-backup gap in the parent chain still catches an ancestor format mismatch.
//   - Defense-in-depth TOCTOU guard refuses to link a cross-format Restore Point when a
//     container mutates format between pre-flight and capture (local and remote Destinations).
func TestRunner_DigestOnlyEdgeCasesAndTOCTOUGuard(t *testing.T) {
	t.Run("stale and coordinate-only containers do not spuriously promote", func(t *testing.T) {
		webVol := t.TempDir()
		coordVol := t.TempDir()
		writeStaleFile(t, webVol, "a.txt", "a")
		writeStaleFile(t, coordVol, "b.txt", "b")

		fake := newFakeMultiContainerDocker()
		fake.addContainer("web", webVol, "nginx:1.27", "sha256:web-v1", []string{"nginx@" + runnerTestDigestA})
		// coord is local/archive, and will be coordinate-only (skip_backup: true)
		fake.addContainer("coord", coordVol, "my-local:dev", "sha256:coord-v1", nil)
		srv := httptest.NewServer(fake.handler())
		t.Cleanup(srv.Close)
		bindFakeDocker(t, srv)

		r, d := newTestRunner(t)
		storageDir := t.TempDir()
		dest := createLocalDest(t, d, storageDir)

		jobID, err := d.CreateJob(db.Job{
			Name:                     "ignore-stale-coord",
			StorageDestID:            dest.ID,
			BackupTypeChain:          "incremental",
			Enabled:                  true,
			Compression:              "none",
			Encryption:               "none",
			ContainerMode:            "one_by_one",
			ContainerImageDigestOnly: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		webSettings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false})
		coordSettings, _ := json.Marshal(map[string]any{"no_stop": true, "skip_backup": true, "group": "app"})
		if _, err := d.AddJobItem(db.JobItem{
			JobID: jobID, ItemType: "container", ItemName: "web", ItemID: "web-id", Settings: string(webSettings),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := d.AddJobItem(db.JobItem{
			JobID: jobID, ItemType: "container", ItemName: "coord", ItemID: "coord-id", Settings: string(coordSettings),
		}); err != nil {
			t.Fatal(err)
		}
		// Add a vanished/stale container that is NOT present in Docker.
		if _, err := d.AddJobItem(db.JobItem{
			JobID: jobID, ItemType: "container", ItemName: "vanished", ItemID: "vanished-id", Settings: string(webSettings),
		}); err != nil {
			t.Fatal(err)
		}

		// Run 1: Full.
		r.RunJob(jobID)
		// Run 2: coord (archive, skip_backup) and vanished (stale) must NOT promote Run 2!
		r.RunJob(jobID)

		rps := listRPsOldestFirst(t, d, jobID)
		if len(rps) != 2 {
			t.Fatalf("got %d RPs, want 2", len(rps))
		}
		if rps[1].BackupType != "incremental" || rps[1].ParentRestorePointID != rps[0].ID {
			t.Fatalf("RP2 = %+v, want incremental parent=%d", rps[1], rps[0].ID)
		}
	})

	t.Run("adding new digest-only container to archive-only chain promotes to full", func(t *testing.T) {
		localVol := t.TempDir()
		webVol := t.TempDir()
		writeStaleFile(t, localVol, "l.txt", "l")
		writeStaleFile(t, webVol, "w.txt", "w")

		fake := newFakeMultiContainerDocker()
		fake.addContainer("localapp", localVol, "my-local:dev", "sha256:local-v1", nil)
		fake.addContainer("web", webVol, "nginx:1.27", "sha256:web-v1", []string{"nginx@" + runnerTestDigestA})
		srv := httptest.NewServer(fake.handler())
		t.Cleanup(srv.Close)
		bindFakeDocker(t, srv)

		r, d := newTestRunner(t)
		storageDir := t.TempDir()
		dest := createLocalDest(t, d, storageDir)

		jobID, err := d.CreateJob(db.Job{
			Name:                     "new-digest-on-archive",
			StorageDestID:            dest.ID,
			BackupTypeChain:          "incremental",
			Enabled:                  true,
			Compression:              "none",
			Encryption:               "none",
			ContainerMode:            "one_by_one",
			ContainerImageDigestOnly: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		itemSettings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false})
		if _, err := d.AddJobItem(db.JobItem{
			JobID: jobID, ItemType: "container", ItemName: "localapp", ItemID: "localapp-id", Settings: string(itemSettings),
		}); err != nil {
			t.Fatal(err)
		}

		// Run 1: archive-only chain (localapp fell back to archive).
		r.RunJob(jobID)

		// Now add registry-backed digest-only container "web" -> MUST promote to Full Backup so
		// digest-only RP2 never has a pure-archive parent chain.
		if _, err := d.AddJobItem(db.JobItem{
			JobID: jobID, ItemType: "container", ItemName: "web", ItemID: "web-id", Settings: string(itemSettings),
		}); err != nil {
			t.Fatal(err)
		}
		r.RunJob(jobID)

		rps := listRPsOldestFirst(t, d, jobID)
		if len(rps) != 2 {
			t.Fatalf("got %d RPs, want 2", len(rps))
		}
		if rps[1].BackupType != "full" || rps[1].ParentRestorePointID != 0 {
			t.Fatalf("RP2 after adding digest container to archive chain = %+v, want full parent=0", rps[1])
		}
	})

	t.Run("partial backup gap still detects ancestor format transition", func(t *testing.T) {
		webVol := t.TempDir()
		writeStaleFile(t, webVol, "w.txt", "w")

		fake := newFakeMultiContainerDocker()
		fake.addContainer("web", webVol, "nginx:1.27", "sha256:web-v1", []string{"nginx@" + runnerTestDigestA})
		srv := httptest.NewServer(fake.handler())
		t.Cleanup(srv.Close)
		bindFakeDocker(t, srv)

		r, d := newTestRunner(t)
		storageDir := t.TempDir()
		dest := createLocalDest(t, d, storageDir)

		jobID, err := d.CreateJob(db.Job{
			Name:                     "partial-gap",
			StorageDestID:            dest.ID,
			BackupTypeChain:          "incremental",
			Enabled:                  true,
			Compression:              "none",
			Encryption:               "none",
			ContainerMode:            "one_by_one",
			ContainerImageDigestOnly: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		itemSettings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false})
		if _, err := d.AddJobItem(db.JobItem{
			JobID: jobID, ItemType: "container", ItemName: "web", ItemID: "web-id", Settings: string(itemSettings),
		}); err != nil {
			t.Fatal(err)
		}

		// Seed RP1 (full, web=archive) -> RP2 (incremental, web missing due to partial backup).
		run1ID, _ := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "completed", BackupType: "full", ItemsTotal: 2, ItemsDone: 2})
		rp1ID, err := d.CreateRestorePoint(db.RestorePoint{
			JobRunID: run1ID, JobID: jobID, StorageDestID: dest.ID, BackupType: "full",
			StoragePath: "partial-gap/step1",
			Metadata:    `{"item_sizes":{"web":1024,"other":512},"item_image_formats":{"web":"archive"}}`,
		})
		if err != nil {
			t.Fatal(err)
		}
		run2ID, _ := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "partial", BackupType: "incremental", ItemsTotal: 2, ItemsDone: 1, ItemsFailed: 1})
		if _, err := d.CreateRestorePoint(db.RestorePoint{
			JobRunID: run2ID, JobID: jobID, StorageDestID: dest.ID, BackupType: "incremental",
			ParentRestorePointID: rp1ID,
			StoragePath:          "partial-gap/step2",
			Metadata:             `{"item_sizes":{"other":512}}`,
		}); err != nil {
			t.Fatal(err)
		}

		// Run 3: web is now digest-only; ancestor RP1 had web=archive -> MUST promote to Full Backup!
		r.RunJob(jobID)

		rps := listRPsOldestFirst(t, d, jobID)
		if len(rps) != 3 {
			t.Fatalf("got %d RPs, want 3", len(rps))
		}
		if rps[2].BackupType != "full" || rps[2].ParentRestorePointID != 0 {
			t.Fatalf("RP3 after partial-backup gap = %+v, want full parent=0", rps[2])
		}
	})

	for _, remote := range []bool{false, true} {
		name := "TOCTOU defense-in-depth local"
		if remote {
			name = "TOCTOU defense-in-depth remote"
		}
		t.Run(name, func(t *testing.T) {
			volDir := t.TempDir()
			writeStaleFile(t, volDir, "state.txt", "v1")

			fake := newFakeMultiContainerDocker()
			fake.addContainer("web", volDir, "nginx:1.27", "sha256:web-v1", []string{"nginx@" + runnerTestDigestA})
			srv := httptest.NewServer(fake.handler())
			t.Cleanup(srv.Close)
			bindFakeDocker(t, srv)

			r, d := newTestRunner(t)
			var destID int64
			if remote {
				wdRoot := t.TempDir()
				wdSrv := httptest.NewServer(&webdav.Handler{
					FileSystem: webdav.Dir(wdRoot),
					LockSystem: webdav.NewMemLS(),
				})
				t.Cleanup(wdSrv.Close)
				wdCfg, _ := json.Marshal(map[string]any{"url": wdSrv.URL})
				var err error
				destID, err = d.CreateStorageDestination(db.StorageDestination{
					Name: "webdav-toctou", Type: "webdav", Config: string(wdCfg),
				})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				destID = createLocalDest(t, d, t.TempDir()).ID
			}

			jobID, err := d.CreateJob(db.Job{
				Name:                     "toctou",
				StorageDestID:            destID,
				BackupTypeChain:          "incremental",
				Enabled:                  true,
				Compression:              "none",
				Encryption:               "none",
				ContainerMode:            "one_by_one",
				ContainerImageDigestOnly: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			itemSettings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false})
			if _, err := d.AddJobItem(db.JobItem{
				JobID: jobID, ItemType: "container", ItemName: "web", ItemID: "web-id", Settings: string(itemSettings),
			}); err != nil {
				t.Fatal(err)
			}

			// Run 1: digest-only Full Backup.
			r.RunJob(jobID)
			rpsBefore := listRPsOldestFirst(t, d, jobID)
			if len(rpsBefore) != 1 || rpsBefore[0].ItemImageFormats()["web"] != db.ImageFormatDigest {
				t.Fatalf("Run 1 RPs = %+v", rpsBefore)
			}

			// Inject TOCTOU race: on the next run, pre-flight inspect sees digest (matching RP1),
			// then immediately before capture inspect the container mutates to digest-less archive!
			mutated := false
			fake.mu.Lock()
			baseCount := fake.inspectCounts["web"]
			fake.onInspect = func(cname string, count int, spec *fakeContainerSpec) {
				if cname == "web" && count == baseCount+2 {
					mutated = true
					spec.imageTag = "my-local:dev"
					spec.runningImageID = "sha256:local-race"
					fake.tags["my-local:dev"] = "sha256:local-race"
					fake.repoDigests["sha256:local-race"] = nil
				}
			}
			fake.mu.Unlock()

			r.RunJob(jobID)

			if !mutated {
				t.Fatal("TOCTOU inspect hook did not fire")
			}

			// Must NEVER have persisted a cross-format Restore Point linking archive onto digest RP1!
			rpsAfter := listRPsOldestFirst(t, d, jobID)
			if len(rpsAfter) != 1 {
				t.Fatalf("TOCTOU race persisted cross-format RP: %+v", rpsAfter)
			}
			runs, _ := d.GetJobRuns(jobID, 1)
			if len(runs) != 1 || runs[0].Status != "failed" {
				t.Fatalf("TOCTOU run = %+v, want failed (refused cross-format link)", runs)
			}
		})
	}
}

// TestRunner_FanoutDigestOnlyChainBoundariesAndImageOnlyUpdates verifies
// multi-destination fan-out (#875 / ADR 0014 + ADR 0018):
//   - Pre-flight evaluates each classic target independently against its own
//     ParentRP while leaving Deduplicated Destinations unaffected.
//   - Toggling or diverging classic targets promotes the transitioning target
//     to Full Backup (ParentRestorePointID = 0).
//   - Image-only digest changes on an incremental classic+classic fan-out stay
//     incremental on both destinations, pass SettingPrevImageDigest, record the
//     new digest on both, and restore the pinned digest cleanly.
func TestRunner_FanoutDigestOnlyChainBoundariesAndImageOnlyUpdates(t *testing.T) {
	t.Run("classic targets promote independently while dedup target stays unaffected", func(t *testing.T) {
		volDir := t.TempDir()
		writeStaleFile(t, volDir, "data.txt", "fanout-v1")

		digestA := "docker.io/library/nginx@" + runnerTestDigestA
		fake := newFakeMultiContainerDocker()
		fake.addContainer("web", volDir, "nginx:1.27", "sha256:fan-v1", []string{"nginx@" + runnerTestDigestA})
		srv := httptest.NewServer(fake.handler())
		t.Cleanup(srv.Close)
		bindFakeDocker(t, srv)

		r, d := newTestRunner(t)
		r.serverKey = make([]byte, 32)

		classicPrimary := createLocalDest(t, d, t.TempDir())
		secClassicDir := t.TempDir()
		secClassicCfg, _ := json.Marshal(map[string]string{"path": secClassicDir})
		secClassicID, err := d.CreateStorageDestination(db.StorageDestination{
			Name: "secondary-classic", Type: "local", Config: string(secClassicCfg),
		})
		if err != nil {
			t.Fatal(err)
		}
		secDedupDir := t.TempDir()
		secDedupCfg, _ := json.Marshal(map[string]string{"path": secDedupDir})
		secDedupID, err := d.CreateStorageDestination(db.StorageDestination{
			Name: "secondary-dedup", Type: "local", Config: string(secDedupCfg), DedupEnabled: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		job := db.Job{
			Name:                     "fanout-chain-boundary",
			StorageDestID:            classicPrimary.ID,
			BackupTypeChain:          "incremental",
			Enabled:                  true,
			Compression:              "none",
			Encryption:               "none",
			ContainerMode:            "one_by_one",
			VerifyBackup:             true,
			ContainerImageDigestOnly: false,
		}
		jobID, err := d.CreateJob(job)
		if err != nil {
			t.Fatal(err)
		}
		job.ID = jobID
		if err := d.SetJobDestinations(t.Context(), jobID, []db.JobDestination{
			{StorageDestID: secClassicID, InheritRetention: true},
			{StorageDestID: secDedupID, InheritRetention: true},
		}); err != nil {
			t.Fatal(err)
		}
		itemSettings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false})
		if _, err := d.AddJobItem(db.JobItem{
			JobID: jobID, ItemType: "container", ItemName: "web", ItemID: "web-id", Settings: string(itemSettings),
		}); err != nil {
			t.Fatal(err)
		}

		// Run 1 (archive): all 3 destinations take initial Full Backup.
		r.RunJob(jobID)

		// Toggle archive -> digest-only: Run 2 MUST promote classic primary & secondary to Full Backup.
		job.ContainerImageDigestOnly = true
		if err := d.UpdateJob(job); err != nil {
			t.Fatal(err)
		}
		r.RunJob(jobID)

		runs, err := d.GetJobRuns(jobID, 1)
		if err != nil || len(runs) != 1 || runs[0].Status != "completed" || runs[0].BackupType != "full" {
			t.Fatalf("fanout Run 2 = %+v (err=%v), want completed full", runs, err)
		}

		for label, destID := range map[string]int64{
			"primary-classic":   classicPrimary.ID,
			"secondary-classic": secClassicID,
		} {
			rps := listRPsForDestOldestFirst(t, d, jobID, destID)
			if len(rps) != 2 {
				t.Fatalf("%s: got %d RPs, want 2", label, len(rps))
			}
			if rps[0].ItemImageFormats()["web"] != db.ImageFormatArchive {
				t.Fatalf("%s RP1 format = %q, want archive", label, rps[0].ItemImageFormats()["web"])
			}
			if rps[1].BackupType != "full" || rps[1].ParentRestorePointID != 0 {
				t.Fatalf("%s RP2 = %+v, want full parent=0", label, rps[1])
			}
			if rps[1].ItemImageFormats()["web"] != db.ImageFormatDigest || rps[1].ItemImageDigests()["web"] != digestA {
				t.Fatalf("%s RP2 formats=%v digests=%v", label, rps[1].ItemImageFormats(), rps[1].ItemImageDigests())
			}
		}

		// Deduplicated destination must stay unaffected (no classic item_image_formats).
		dedupRPs := listRPsForDestOldestFirst(t, d, jobID, secDedupID)
		if len(dedupRPs) != 2 {
			t.Fatalf("dedup RPs = %d, want 2", len(dedupRPs))
		}
		if len(dedupRPs[1].ItemImageFormats()) != 0 {
			t.Fatalf("dedup RP2 should not record classic item_image_formats: %v", dedupRPs[1].ItemImageFormats())
		}
	})

	t.Run("classic+classic fanout passes prev digest on image-only change and stays incremental", func(t *testing.T) {
		volDir := t.TempDir()
		writeStaleFile(t, volDir, "data.txt", "steady-vol")

		digestA := "docker.io/library/nginx@" + runnerTestDigestA
		digestB := "docker.io/library/nginx@" + runnerTestDigestB
		fake := newFakeMultiContainerDocker()
		spec := fake.addContainer("web", volDir, "nginx:1.27", "sha256:ff-v1", []string{"nginx@" + runnerTestDigestA})
		srv := httptest.NewServer(fake.handler())
		t.Cleanup(srv.Close)
		bindFakeDocker(t, srv)

		r, d := newTestRunner(t)
		primary := createLocalDest(t, d, t.TempDir())
		secDir := t.TempDir()
		secCfg, _ := json.Marshal(map[string]string{"path": secDir})
		secID, err := d.CreateStorageDestination(db.StorageDestination{
			Name: "secondary-classic", Type: "local", Config: string(secCfg),
		})
		if err != nil {
			t.Fatal(err)
		}

		jobID, err := d.CreateJob(db.Job{
			Name:                     "fanout-image-only",
			StorageDestID:            primary.ID,
			BackupTypeChain:          "incremental",
			Enabled:                  true,
			Compression:              "none",
			Encryption:               "none",
			ContainerMode:            "one_by_one",
			VerifyBackup:             true,
			ContainerImageDigestOnly: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.SetJobDestinations(t.Context(), jobID, []db.JobDestination{
			{StorageDestID: secID, InheritRetention: true},
		}); err != nil {
			t.Fatal(err)
		}
		itemSettings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false})
		if _, err := d.AddJobItem(db.JobItem{
			JobID: jobID, ItemType: "container", ItemName: "web", ItemID: "web-id", Settings: string(itemSettings),
		}); err != nil {
			t.Fatal(err)
		}

		// Run 1: Full on both destinations (digestA).
		r.RunJob(jobID)

		// Change ONLY image digest (digestA -> digestB), volume untouched.
		fake.mu.Lock()
		spec.runningImageID = "sha256:ff-v2"
		fake.tags["nginx:1.27"] = "sha256:ff-v2"
		fake.repoDigests["sha256:ff-v2"] = []string{"nginx@" + runnerTestDigestB}
		fake.mu.Unlock()

		// Run 2: MUST stay incremental on BOTH classic destinations and NOT be marked unchanged.
		r.RunJob(jobID)
		runs, err := d.GetJobRuns(jobID, 1)
		if err != nil || len(runs) != 1 || runs[0].Status != "completed" || runs[0].BackupType != "incremental" {
			t.Fatalf("fanout Run 2 = %+v (err=%v), want completed incremental", runs, err)
		}
		if unchanged, _ := runItemResultByName(t, runs[0], "web")["unchanged"].(bool); unchanged {
			t.Fatal("fanout Run 2 (image-only digest change) was marked unchanged, want changed")
		}

		for label, destID := range map[string]int64{"primary": primary.ID, "secondary": secID} {
			rps := listRPsForDestOldestFirst(t, d, jobID, destID)
			if len(rps) != 2 {
				t.Fatalf("%s: got %d RPs, want 2", label, len(rps))
			}
			if rps[0].ItemImageDigests()["web"] != digestA {
				t.Fatalf("%s RP1 digest = %q, want %q", label, rps[0].ItemImageDigests()["web"], digestA)
			}
			if rps[1].BackupType != "incremental" || rps[1].ParentRestorePointID != rps[0].ID {
				t.Fatalf("%s RP2 = %+v, want incremental parent=%d", label, rps[1], rps[0].ID)
			}
			if rps[1].ItemImageDigests()["web"] != digestB {
				t.Fatalf("%s RP2 digest = %q, want %q", label, rps[1].ItemImageDigests()["web"], digestB)
			}
		}

		// Restore from secondary's RP2 after moving tag away -> must pin digestB!
		fake.mu.Lock()
		fake.tags = map[string]string{"nginx:1.27": "sha256:ff-v99"}
		fake.repoDigests = map[string][]string{"sha256:ff-v99": nil}
		fake.remote[digestB] = "sha256:ff-v2"
		fake.remoteDigests[digestB] = []string{"nginx@" + runnerTestDigestB}
		fake.mu.Unlock()

		secRPs := listRPsForDestOldestFirst(t, d, jobID, secID)
		restoreDest := t.TempDir()
		r.RunRestore(secRPs[1], []RestoreTarget{{Name: "web", Type: "container"}}, restoreDest, "")
		if imgs := fake.createdImages["web"]; len(imgs) != 1 || imgs[0] != "sha256:ff-v2" {
			t.Fatalf("restored secondary RP2 images = %v, want [sha256:ff-v2]", imgs)
		}
	})

	t.Run("fanout TOCTOU defense-in-depth refuses cross-format incremental delivery", func(t *testing.T) {
		volDir := t.TempDir()
		writeStaleFile(t, volDir, "data.txt", "steady-vol")

		fake := newFakeMultiContainerDocker()
		fake.addContainer("web", volDir, "nginx:1.27", "sha256:ft-v1", []string{"nginx@" + runnerTestDigestA})
		srv := httptest.NewServer(fake.handler())
		t.Cleanup(srv.Close)
		bindFakeDocker(t, srv)

		r, d := newTestRunner(t)
		primary := createLocalDest(t, d, t.TempDir())
		secCfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
		secID, err := d.CreateStorageDestination(db.StorageDestination{
			Name: "secondary-classic", Type: "local", Config: string(secCfg),
		})
		if err != nil {
			t.Fatal(err)
		}
		jobID, err := d.CreateJob(db.Job{
			Name:                     "fanout-toctou",
			StorageDestID:            primary.ID,
			BackupTypeChain:          "incremental",
			Enabled:                  true,
			Compression:              "none",
			Encryption:               "none",
			ContainerMode:            "one_by_one",
			ContainerImageDigestOnly: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.SetJobDestinations(t.Context(), jobID, []db.JobDestination{
			{StorageDestID: secID, InheritRetention: true},
		}); err != nil {
			t.Fatal(err)
		}
		itemSettings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false})
		if _, err := d.AddJobItem(db.JobItem{
			JobID: jobID, ItemType: "container", ItemName: "web", ItemID: "web-id", Settings: string(itemSettings),
		}); err != nil {
			t.Fatal(err)
		}

		// Run 1: Full digest-only on both destinations.
		r.RunJob(jobID)

		// Inject TOCTOU race on Run 2: pre-flight sees digest, capture sees local archive.
		mutated := false
		fake.mu.Lock()
		baseCount := fake.inspectCounts["web"]
		fake.onInspect = func(cname string, count int, spec *fakeContainerSpec) {
			if cname == "web" && count == baseCount+2 {
				mutated = true
				spec.imageTag = "my-local:dev"
				spec.runningImageID = "sha256:ft-local"
				fake.tags["my-local:dev"] = "sha256:ft-local"
				fake.repoDigests["sha256:ft-local"] = nil
			}
		}
		fake.mu.Unlock()

		r.RunJob(jobID)

		if !mutated {
			t.Fatal("fanout TOCTOU inspect hook did not fire")
		}
		for label, destID := range map[string]int64{"primary": primary.ID, "secondary": secID} {
			if rps := listRPsForDestOldestFirst(t, d, jobID, destID); len(rps) != 1 {
				t.Fatalf("%s persisted cross-format RP on TOCTOU race: %+v", label, rps)
			}
		}
	})
}

// TestContainerImageChainHelpers exercises boundary and error branches of the
// shared chain-boundary helpers in container_image_chain.go.
func TestContainerImageChainHelpers(t *testing.T) {
	t.Parallel()

	t.Run("resolveEffectiveContainerImageFormats handles empty, docker error, non-resolver, and inspect error", func(t *testing.T) {
		t.Parallel()
		r, _ := newTestRunner(t)
		job := db.Job{ID: 1, ContainerImageDigestOnly: true}
		ctx := context.Background()

		// No container items (or only coordinate-only containers) -> nil.
		if got := r.resolveEffectiveContainerImageFormats(ctx, job, []db.JobItem{
			{ItemType: "folder", ItemName: "docs"},
			{ItemType: "container", ItemName: "coord", Settings: `{"group":"app","skip_backup":true}`},
		}); got != nil {
			t.Fatalf("no backed-up containers: got %v, want nil", got)
		}
		// Docker client creation error -> nil.
		r.containerBackupHandler = func() (engine.Handler, error) {
			return nil, errors.New("docker down")
		}
		items := []db.JobItem{{ItemType: "container", ItemName: "web", ItemID: "web-id"}}
		if got := r.resolveEffectiveContainerImageFormats(ctx, job, items); got != nil {
			t.Fatalf("docker error: got %v, want nil", got)
		}
		// Non-resolver handler -> nil.
		r.containerBackupHandler = func() (engine.Handler, error) {
			return &fakeSingleCaptureContainerHandler{}, nil
		}
		if got := r.resolveEffectiveContainerImageFormats(ctx, job, items); got != nil {
			t.Fatalf("non-resolver handler: got %v, want nil", got)
		}
		// Resolver where container inspect returns inspectOK=false -> skipped.
		r.containerBackupHandler = func() (engine.Handler, error) {
			return &fakeDigestResolverHandler{inspectOK: false}, nil
		}
		if got := r.resolveEffectiveContainerImageFormats(ctx, job, items); len(got) != 0 {
			t.Fatalf("inspectOK=false: got %v, want empty map", got)
		}
	})

	t.Run("chainImageFormatTransition handles nil, empty, broken chain, and empty wantFmt", func(t *testing.T) {
		t.Parallel()
		r, _ := newTestRunner(t)
		if promoted, _ := r.chainImageFormatTransition(nil, map[string]string{"web": db.ImageFormatDigest}); promoted {
			t.Fatal("nil parentRP must not promote")
		}
		// Broken parent chain (points to nonexistent parent ID) -> safe promotion to full.
		broken := &db.RestorePoint{ID: 99, ParentRestorePointID: 99999}
		if promoted, reason := r.chainImageFormatTransition(broken, map[string]string{"web": db.ImageFormatDigest}); !promoted || reason == "" {
			t.Fatalf("broken parent chain: promoted=%v reason=%q, want true with reason", promoted, reason)
		}
		// Empty wantFmt entry is skipped.
		valid := &db.RestorePoint{ID: 1, BackupType: "full", Metadata: `{"item_image_formats":{"web":"digest"}}`}
		if promoted, _ := r.chainImageFormatTransition(valid, map[string]string{"web": ""}); promoted {
			t.Fatal("empty wantFmt must not promote")
		}
	})

	t.Run("capturedContainerImageFormat defaults to archive", func(t *testing.T) {
		t.Parallel()
		if got := capturedContainerImageFormat(nil); got != db.ImageFormatArchive {
			t.Fatalf("nil result = %q, want archive", got)
		}
		if got := capturedContainerImageFormat(&engine.BackupResult{}); got != db.ImageFormatArchive {
			t.Fatalf("empty meta = %q, want archive", got)
		}
	})

	t.Run("sharedClassicFanoutParentDigest handles dedup, nil parent, empty, mismatch, and match", func(t *testing.T) {
		t.Parallel()
		digestA := "docker.io/library/nginx@" + runnerTestDigestA
		digestB := "docker.io/library/nginx@" + runnerTestDigestB

		mkTarget := func(dedup bool, parent *db.RestorePoint) *fanoutTarget {
			return &fanoutTarget{
				dest: db.StorageDestination{DedupEnabled: dedup},
				bt:   backupTypeResult{ParentRP: parent},
			}
		}
		rpA := &db.RestorePoint{Metadata: `{"item_image_digests":{"web":"` + digestA + `"}}`}
		rpB := &db.RestorePoint{Metadata: `{"item_image_digests":{"web":"` + digestB + `"}}`}
		rpEmpty := &db.RestorePoint{Metadata: `{}`}

		if got, ok := sharedClassicFanoutParentDigest([]*fanoutTarget{mkTarget(true, nil), mkTarget(false, rpA)}, "web"); !ok || got != digestA {
			t.Fatalf("dedup+classic = (%q, %v), want (%q, true)", got, ok, digestA)
		}
		if _, ok := sharedClassicFanoutParentDigest([]*fanoutTarget{mkTarget(false, nil)}, "web"); ok {
			t.Fatal("nil parentRP must return false")
		}
		if _, ok := sharedClassicFanoutParentDigest([]*fanoutTarget{mkTarget(false, rpEmpty)}, "web"); ok {
			t.Fatal("empty parent digest must return false")
		}
		if _, ok := sharedClassicFanoutParentDigest([]*fanoutTarget{mkTarget(false, rpA), mkTarget(false, rpB)}, "web"); ok {
			t.Fatal("disagreeing classic targets must return false")
		}
		if got, ok := sharedClassicFanoutParentDigest([]*fanoutTarget{mkTarget(false, rpA), mkTarget(false, rpA)}, "web"); !ok || got != digestA {
			t.Fatalf("agreeing classic targets = (%q, %v), want (%q, true)", got, ok, digestA)
		}
	})
}

type fakeDigestResolverHandler struct {
	fakeSingleCaptureContainerHandler
	inspectOK bool
	digestRef string
}

func (f *fakeDigestResolverHandler) ResolveRunningImageDigest(_ context.Context, _, _ string) (string, string, string, bool) {
	return "nginx:1.27", f.digestRef, "", f.inspectOK
}
