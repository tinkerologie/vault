package runner

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

const (
	runnerTestDigestA = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	runnerTestDigestB = "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

// fakeDockerDigestServer is a stateful fake Docker daemon over HTTP that
// supports full Runner backup + restore tests for Digest-Only Container Backups.
type fakeDockerDigestServer struct {
	mu             sync.Mutex
	name           string
	volSource      string
	imageTag       string
	runningImageID string
	tags           map[string]string   // ref (tag or repo@digest) -> image ID
	repoDigests    map[string][]string // image ID -> RepoDigests
	remote         map[string]string   // pullable ref -> image ID
	remoteDigests  map[string][]string // pullable ref -> RepoDigests
	imageSaveCalls int
	pullCalls      []string
	createdImages  []string
	createdIDs     int
	containerImg   map[string]string // container ID -> image ID
	mounts         []map[string]any  // instead of volSource at /config
	networkMode    string
	created        string // when the container was created
	loaded         []byte // the body of the last image load
}

func newFakeDockerDigestServer(name, volSource, imageTag, runningID string, repoDigests []string) *fakeDockerDigestServer {
	s := &fakeDockerDigestServer{
		name:           name,
		volSource:      volSource,
		imageTag:       imageTag,
		runningImageID: runningID,
		tags: map[string]string{
			imageTag: runningID,
		},
		repoDigests: map[string][]string{
			runningID: repoDigests,
		},
		remote:        map[string]string{},
		remoteDigests: map[string][]string{},
		containerImg:  map[string]string{},
	}
	return s
}

func (s *fakeDockerDigestServer) handler() http.Handler {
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
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"Id":    s.name + "-id",
				"Names": []string{"/" + s.name},
				"State": "running",
				"Image": s.imageTag,
			}})
		case r.Method == http.MethodGet && strings.Contains(p, "/containers/") && strings.HasSuffix(p, "/json"):
			// Could be inspecting original container or newly created restored container.
			parts := strings.Split(strings.TrimSuffix(p, "/json"), "/containers/")
			cid := ""
			if len(parts) == 2 {
				cid = parts[1]
			}
			if imgID, ok := s.containerImg[cid]; ok {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Id":     cid,
					"Name":   "/" + s.name,
					"Image":  imgID,
					"Config": map[string]any{"Image": s.imageTag, "Labels": map[string]string{}},
					"State":  map[string]any{"Running": true, "Status": "running"},
				})
				return
			}
			mounts := s.mounts
			if mounts == nil {
				mounts = []map[string]any{{"Type": "bind", "Source": s.volSource, "Destination": "/config", "RW": true}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":      s.name + "-id",
				"Name":    "/" + s.name,
				"Image":   s.runningImageID,
				"Created": s.created,
				"Config":  map[string]any{"Image": s.imageTag, "Labels": map[string]string{}},
				"HostConfig": map[string]any{
					"Binds":       []string{s.volSource + ":/config"},
					"NetworkMode": s.networkMode,
				},
				"Mounts": mounts,
				"State":  map[string]any{"Running": true, "Status": "running"},
			})
		case r.Method == http.MethodPost && strings.Contains(p, "/containers/create"):
			var body struct {
				Image string `json:"Image"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			resolvedID := s.tags[body.Image]
			s.createdImages = append(s.createdImages, resolvedID)
			s.createdIDs++
			cid := "restored-cid-" + string(rune('0'+s.createdIDs))
			s.containerImg[cid] = resolvedID
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": cid})
		case r.Method == http.MethodPost && strings.Contains(p, "/containers/") && (strings.HasSuffix(p, "/stop") || strings.HasSuffix(p, "/start")):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.Contains(p, "/containers/"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/images/get"):
			s.imageSaveCalls++
			w.Header().Set("Content-Type", "application/x-tar")
			_, _ = w.Write(make([]byte, 1024))
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/images/load"):
			s.loaded, _ = io.ReadAll(r.Body)
			s.tags[s.imageTag] = s.runningImageID
			_, _ = w.Write([]byte(`{"stream":"Loaded image: ` + s.imageTag + `\n"}` + "\n"))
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
				"RepoTags":    []string{s.imageTag},
				"RepoDigests": s.repoDigests[imgID],
			})
		default:
			http.NotFound(w, r)
		}
	})
}

func bindFakeDocker(t *testing.T, srv *httptest.Server) {
	t.Helper()
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_API_VERSION", "")
}

func TestRunner_ClassicDigestOnlyBackupAndPinnedRestore(t *testing.T) {
	volDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(volDir, "state.txt"), []byte("v1-state"), 0600); err != nil {
		t.Fatal(err)
	}
	wantDigest := "docker.io/library/nginx@" + runnerTestDigestA
	fake := newFakeDockerDigestServer("web", volDir, "nginx:1.27", "sha256:img-v1", []string{"nginx@" + runnerTestDigestA})
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	bindFakeDocker(t, srv)

	r, d := newTestRunner(t)
	r.serverKey = make([]byte, 32)
	storageDir := t.TempDir()
	cfg, _ := json.Marshal(map[string]string{"path": storageDir})
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "classic-dest", Type: "local", Config: string(cfg),
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{
		Name:                     "digest-classic",
		StorageDestID:            destID,
		BackupTypeChain:          "full",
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

	r.RunJob(jobID)

	runs, err := d.GetJobRuns(jobID, 1)
	if err != nil || len(runs) != 1 || runs[0].Status != "completed" {
		t.Fatalf("runs = %+v, err = %v; want completed", runs, err)
	}
	if fake.imageSaveCalls != 0 {
		t.Fatalf("ImageSave calls = %d, want 0", fake.imageSaveCalls)
	}

	rps, err := d.ListRestorePoints(jobID)
	if err != nil || len(rps) != 1 {
		t.Fatalf("rps = %+v, err = %v", rps, err)
	}
	rp := rps[0]
	if got := rp.ItemImageFormats()["web"]; got != db.ImageFormatDigest {
		t.Fatalf("rp.ItemImageFormats()[web] = %q, want %q (meta=%s)", got, db.ImageFormatDigest, rp.Metadata)
	}
	if got := rp.ItemImageDigests()["web"]; got != wantDigest {
		t.Fatalf("rp.ItemImageDigests()[web] = %q, want %q", got, wantDigest)
	}

	// Storage must hold image_ref.json and NO image.tar.
	itemDir := filepath.Join(storageDir, rp.StoragePath, "web")
	if _, err := os.Stat(filepath.Join(itemDir, engine.ContainerImageRefFile)); err != nil {
		t.Fatalf("expected %s in storage: %v", engine.ContainerImageRefFile, err)
	}
	if _, err := os.Stat(filepath.Join(itemDir, "image.tar")); !os.IsNotExist(err) {
		t.Fatalf("unexpected image.tar in digest-only storage: stat err = %v", err)
	}

	// Manifest portable job metadata records container_image_digest_only=true.
	manifestRaw, err := os.ReadFile(filepath.Join(storageDir, rp.StoragePath, "manifest.json"))
	if err != nil {
		t.Fatalf("reading manifest.json: %v", err)
	}
	var manifestMap map[string]any
	if err := json.Unmarshal(manifestRaw, &manifestMap); err != nil {
		t.Fatalf("parsing manifest.json: %v", err)
	}
	if v, _ := manifestMap["container_image_digest_only"].(bool); !v {
		t.Fatalf("manifest container_image_digest_only = %v, want true", manifestMap["container_image_digest_only"])
	}

	// Move nginx:1.27 to a newer image v2 and remove v1 from local cache;
	// make v1 digest pullable from remote.
	fake.mu.Lock()
	fake.tags["nginx:1.27"] = "sha256:img-v2"
	delete(fake.repoDigests, "sha256:img-v1")
	fake.repoDigests["sha256:img-v2"] = []string{"nginx@" + runnerTestDigestB}
	fake.remote[wantDigest] = "sha256:img-v1"
	fake.remoteDigests[wantDigest] = []string{"nginx@" + runnerTestDigestA}
	fake.mu.Unlock()

	restoreDest := t.TempDir()
	r.RunRestore(rp, []RestoreTarget{{Name: "web", Type: "container"}}, restoreDest, "")
	restoreRuns, err := d.GetJobRuns(jobID, 5)
	if err != nil {
		t.Fatal(err)
	}
	if restoreRuns[0].RunType != "restore" || restoreRuns[0].Status != "completed" {
		t.Fatalf("pinned restore run = %+v, want completed", restoreRuns[0])
	}
	if len(fake.createdImages) != 1 || fake.createdImages[0] != "sha256:img-v1" {
		t.Fatalf("container created with images %v, want [sha256:img-v1]", fake.createdImages)
	}
	gotVol, err := os.ReadFile(filepath.Join(restoreDest, filepath.Base(volDir), "state.txt"))
	if err != nil || string(gotVol) != "v1-state" {
		t.Fatalf("restored volume = %q (err=%v), want v1-state", gotVol, err)
	}

	// Now make the backup-time digest unavailable both locally and remotely:
	// restore must fail before mutating workload or creating a container,
	// and succeed once approved with AllowUnpinnedImage.
	fake.mu.Lock()
	delete(fake.tags, wantDigest)
	delete(fake.remote, wantDigest)
	fake.tags["nginx:1.27"] = "sha256:img-v2"
	fake.remote["nginx:1.27"] = "sha256:img-v2"
	createdBeforeRefusal := len(fake.createdImages)
	fake.mu.Unlock()

	refusalDest := t.TempDir()
	marker := filepath.Join(refusalDest, filepath.Base(volDir), "state.txt")
	if err := os.MkdirAll(filepath.Dir(marker), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("live-untouched"), 0600); err != nil {
		t.Fatal(err)
	}

	r.RunRestore(rp, []RestoreTarget{{Name: "web", Type: "container"}}, refusalDest, "")
	runsAfterRefusal, _ := d.GetJobRuns(jobID, 5)
	if runsAfterRefusal[0].Status != "failed" || !strings.Contains(runsAfterRefusal[0].Log, "allow_unpinned_image") {
		t.Fatalf("refused restore run = %+v, want failed mentioning allow_unpinned_image", runsAfterRefusal[0])
	}
	if len(fake.createdImages) != createdBeforeRefusal {
		t.Fatalf("container was created despite unpinned refusal")
	}
	if got, _ := os.ReadFile(marker); string(got) != "live-untouched" {
		t.Fatalf("workload marker modified on refusal: %q", got)
	}

	// With explicit AllowUnpinnedImage approval, restore succeeds.
	r.RunRestore(rp, []RestoreTarget{{Name: "web", Type: "container", AllowUnpinnedImage: true}}, refusalDest, "")
	runsAfterApproval, _ := d.GetJobRuns(jobID, 5)
	if runsAfterApproval[0].Status != "completed" {
		t.Fatalf("approved unpinned restore run = %+v, want completed", runsAfterApproval[0])
	}
	if got, _ := os.ReadFile(marker); string(got) != "v1-state" {
		t.Fatalf("approved restored workload = %q, want v1-state", got)
	}
}

func TestRunner_ClassicDigestOnlyLocalFallbackCompletesWithWarning(t *testing.T) {
	volDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(volDir, "local.txt"), []byte("local-data"), 0600); err != nil {
		t.Fatal(err)
	}
	// Digest-less locally built image (RepoDigests is nil).
	fake := newFakeDockerDigestServer("localapp", volDir, "my-custom:dev", "sha256:local-only", nil)
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	bindFakeDocker(t, srv)

	r, d := newTestRunner(t)
	r.serverKey = make([]byte, 32)
	storageDir := t.TempDir()
	cfg, _ := json.Marshal(map[string]string{"path": storageDir})
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "classic-fallback", Type: "local", Config: string(cfg),
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{
		Name:                     "digest-fallback",
		StorageDestID:            destID,
		BackupTypeChain:          "full",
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

	r.RunJob(jobID)

	runs, err := d.GetJobRuns(jobID, 1)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %+v, err = %v", runs, err)
	}
	// Must finish as completed — NOT partial!
	if runs[0].Status != "completed" {
		t.Fatalf("fallback run status = %q, want completed (log=%s)", runs[0].Status, runs[0].Log)
	}
	if !strings.Contains(runs[0].Log, "image_fallback_warning") {
		t.Fatalf("expected image_fallback_warning in run log, got: %s", runs[0].Log)
	}
	if fake.imageSaveCalls != 1 {
		t.Fatalf("ImageSave calls = %d, want 1", fake.imageSaveCalls)
	}

	rps, err := d.ListRestorePoints(jobID)
	if err != nil || len(rps) != 1 {
		t.Fatalf("rps = %+v, err = %v", rps, err)
	}
	if got := rps[0].ItemImageFormats()["localapp"]; got != db.ImageFormatArchive {
		t.Fatalf("rp.ItemImageFormats()[localapp] = %q, want %q", got, db.ImageFormatArchive)
	}
	itemDir := filepath.Join(storageDir, rps[0].StoragePath, "localapp")
	if _, err := os.Stat(filepath.Join(itemDir, "image.tar")); err != nil {
		t.Fatalf("expected image.tar on fallback: %v", err)
	}
	if _, err := os.Stat(filepath.Join(itemDir, engine.ContainerImageRefFile)); !os.IsNotExist(err) {
		t.Fatalf("unexpected image_ref.json on fallback")
	}

	// Warning must also be logged in job_run_logs.
	logs, err := d.ListRunLogEntries(t.Context(), runs[0].ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var sawWarn bool
	for _, entry := range logs {
		if entry.Level == runLogLevelWarn && strings.Contains(entry.Message, "localapp") {
			sawWarn = true
		}
	}
	if !sawWarn {
		t.Fatalf("expected warn log entry for localapp fallback, got %+v", logs)
	}
}

func TestRunner_EncryptedClassicDigestOnlyBackupAndRestore(t *testing.T) {
	volDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(volDir, "secret.txt"), []byte("confidential"), 0600); err != nil {
		t.Fatal(err)
	}
	wantDigest := "docker.io/library/nginx@" + runnerTestDigestA
	fake := newFakeDockerDigestServer("encweb", volDir, "nginx:1.27", "sha256:enc-v1", []string{"nginx@" + runnerTestDigestA})
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	bindFakeDocker(t, srv)

	r, d := newTestRunner(t)
	r.serverKey = make([]byte, 32)
	const passphrase = "test-vault-passphrase-874"
	if err := d.SetSetting("encryption_passphrase", passphrase); err != nil {
		t.Fatal(err)
	}

	storageDir := t.TempDir()
	cfg, _ := json.Marshal(map[string]string{"path": storageDir})
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "classic-enc", Type: "local", Config: string(cfg),
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{
		Name:                     "digest-encrypted",
		StorageDestID:            destID,
		BackupTypeChain:          "full",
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
		JobID: jobID, ItemType: "container", ItemName: "encweb", ItemID: "encweb-id", Settings: string(itemSettings),
	}); err != nil {
		t.Fatal(err)
	}

	r.RunJob(jobID)

	runs, err := d.GetJobRuns(jobID, 1)
	if err != nil || len(runs) != 1 || runs[0].Status != "completed" {
		t.Fatalf("encrypted backup runs = %+v, err = %v", runs, err)
	}
	rps, err := d.ListRestorePoints(jobID)
	if err != nil || len(rps) != 1 {
		t.Fatalf("rps = %+v, err = %v", rps, err)
	}
	rp := rps[0]
	if rp.ItemImageFormats()["encweb"] != db.ImageFormatDigest {
		t.Fatalf("ItemImageFormats = %v, want digest", rp.ItemImageFormats())
	}

	// Stored sidecar must be age-encrypted (.age), not plaintext image_ref.json.
	itemDir := filepath.Join(storageDir, rp.StoragePath, "encweb")
	encRefBytes, err := os.ReadFile(filepath.Join(itemDir, engine.ContainerImageRefFile+".age"))
	if err != nil {
		t.Fatalf("expected encrypted %s.age: %v", engine.ContainerImageRefFile, err)
	}
	if strings.Contains(string(encRefBytes), runnerTestDigestA) {
		t.Fatal("image_ref.json.age leaked plaintext digest on disk")
	}
	if _, err := os.Stat(filepath.Join(itemDir, engine.ContainerImageRefFile)); !os.IsNotExist(err) {
		t.Fatal("unexpected unencrypted image_ref.json on encrypted job")
	}

	// Restore using passphrase decrypts image_ref.json.age and pins backup-time digest.
	fake.mu.Lock()
	fake.tags["nginx:1.27"] = "sha256:enc-v2"
	fake.tags[wantDigest] = "sha256:enc-v1" // cached locally
	fake.mu.Unlock()

	restoreDest := t.TempDir()
	r.RunRestore(rp, []RestoreTarget{{Name: "encweb", Type: "container"}}, restoreDest, passphrase)
	restoreRuns, _ := d.GetJobRuns(jobID, 5)
	if restoreRuns[0].Status != "completed" {
		t.Fatalf("encrypted restore run = %+v, want completed", restoreRuns[0])
	}
	if len(fake.createdImages) != 1 || fake.createdImages[0] != "sha256:enc-v1" {
		t.Fatalf("createdImages = %v, want [sha256:enc-v1]", fake.createdImages)
	}
	gotVol, err := os.ReadFile(filepath.Join(restoreDest, filepath.Base(volDir), "secret.txt"))
	if err != nil || string(gotVol) != "confidential" {
		t.Fatalf("decrypted restored volume = %q (err=%v), want confidential", gotVol, err)
	}
}

func TestRunner_FanoutDigestOnlyClassicAndDedupDestinations(t *testing.T) {
	volDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(volDir, "fan.txt"), []byte("fanout-data"), 0600); err != nil {
		t.Fatal(err)
	}
	wantDigest := "docker.io/library/nginx@" + runnerTestDigestA
	fake := newFakeDockerDigestServer("fanweb", volDir, "nginx:1.27", "sha256:fan-v1", []string{"nginx@" + runnerTestDigestA})
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	bindFakeDocker(t, srv)

	r, d := newTestRunner(t)
	r.serverKey = make([]byte, 32)
	classicDir := t.TempDir()
	classicCfg, _ := json.Marshal(map[string]string{"path": classicDir})
	classicDestID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "classic-primary", Type: "local", Config: string(classicCfg), DedupEnabled: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	dedupDir := t.TempDir()
	dedupCfg, _ := json.Marshal(map[string]string{"path": dedupDir})
	dedupDestID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "dedup-secondary", Type: "local", Config: string(dedupCfg), DedupEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	jobID, err := d.CreateJob(db.Job{
		Name:                     "fanout-digest-job",
		StorageDestID:            classicDestID,
		BackupTypeChain:          "full",
		Enabled:                  true,
		Compression:              "none",
		Encryption:               "none",
		ContainerMode:            "one_by_one",
		ContainerImageDigestOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetJobDestinations(t.Context(), jobID, []db.JobDestination{{StorageDestID: dedupDestID, InheritRetention: true}}); err != nil {
		t.Fatal(err)
	}
	itemSettings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false})
	if _, err := d.AddJobItem(db.JobItem{
		JobID: jobID, ItemType: "container", ItemName: "fanweb", ItemID: "fanweb-id", Settings: string(itemSettings),
	}); err != nil {
		t.Fatal(err)
	}

	r.RunJob(jobID)

	runs, err := d.GetJobRuns(jobID, 1)
	if err != nil || len(runs) != 1 || runs[0].Status != "completed" {
		t.Fatalf("fanout runs = %+v, err = %v", runs, err)
	}
	rps, err := d.ListRestorePoints(jobID)
	if err != nil || len(rps) != 2 {
		t.Fatalf("expected 2 restore points (classic + dedup), got %d (%v)", len(rps), err)
	}

	var classicRP, dedupRP *db.RestorePoint
	for i := range rps {
		if rps[i].StorageDestID == classicDestID {
			classicRP = &rps[i]
		} else if rps[i].StorageDestID == dedupDestID {
			dedupRP = &rps[i]
		}
	}
	if classicRP == nil || dedupRP == nil {
		t.Fatalf("missing classic or dedup RP: %+v", rps)
	}

	// Classic target records digest format + digest, uploads image_ref.json (no image.tar).
	if classicRP.ItemImageFormats()["fanweb"] != db.ImageFormatDigest {
		t.Fatalf("classicRP ItemImageFormats = %v, want digest", classicRP.ItemImageFormats())
	}
	if classicRP.ItemImageDigests()["fanweb"] != wantDigest {
		t.Fatalf("classicRP ItemImageDigests = %v, want %s", classicRP.ItemImageDigests(), wantDigest)
	}
	if _, err := os.Stat(filepath.Join(classicDir, classicRP.StoragePath, "fanweb", engine.ContainerImageRefFile)); err != nil {
		t.Fatalf("classic target missing %s: %v", engine.ContainerImageRefFile, err)
	}

	// Dedup target remains unaffected (no item_image_formats) and still has its chunked manifest.
	if len(dedupRP.ItemImageFormats()) != 0 {
		t.Fatalf("dedupRP should not record classic item_image_formats, got %v", dedupRP.ItemImageFormats())
	}
	if len(dedupRP.ManifestID) != 32 {
		t.Fatalf("dedupRP missing chunked ManifestID")
	}
}

func TestRunner_ImportBackupsPreservesContainerImageDigestOnly(t *testing.T) {
	r, d := newTestRunner(t)
	storageDir := t.TempDir()
	cfg, _ := json.Marshal(map[string]string{"path": storageDir})
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "import-dest", Type: "local", Config: string(cfg),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Write two manifests: one with container_image_digest_only=true, one legacy omitting it.
	for _, tc := range []struct {
		dir      string
		manifest map[string]any
	}{
		{
			dir: "imported-digest/2026-01-01T00-00-00",
			manifest: map[string]any{
				"version":                     2,
				"job_name":                    "imported-digest",
				"run_id":                      1,
				"backup_type":                 "full",
				"backup_type_chain":           "full",
				"container_image_digest_only": true,
				"timestamp":                   "2026-01-01T00-00-00",
				"created_at":                  "2026-01-01T00:00:00Z",
				"items":                       []map[string]any{{"name": "web", "type": "container", "id": "c1"}},
				"items_done":                  1,
			},
		},
		{
			dir: "imported-legacy/2026-01-01T00-00-00",
			manifest: map[string]any{
				"version":           2,
				"job_name":          "imported-legacy",
				"run_id":            2,
				"backup_type":       "full",
				"backup_type_chain": "full",
				"timestamp":         "2026-01-01T00-00-00",
				"created_at":        "2026-01-01T00:00:00Z",
				"items":             []map[string]any{{"name": "web", "type": "container", "id": "c2"}},
				"items_done":        1,
			},
		},
	} {
		fullDir := filepath.Join(storageDir, tc.dir)
		if err := os.MkdirAll(fullDir, 0750); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(tc.manifest)
		if err := os.WriteFile(filepath.Join(fullDir, "manifest.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}

	dest, err := d.GetStorageDestination(destID)
	if err != nil {
		t.Fatal(err)
	}
	scanned, err := r.ScanStorageManifests(dest)
	if err != nil {
		t.Fatalf("ScanStorageManifests error = %v", err)
	}
	imported, err := importCount(r, destID, scanned)
	if err != nil {
		t.Fatalf("ImportBackups error = %v", err)
	}
	if imported != 2 {
		t.Fatalf("imported = %d, want 2", imported)
	}

	jDigest, err := d.GetJobByName("imported-digest")
	if err != nil {
		t.Fatal(err)
	}
	if !jDigest.ContainerImageDigestOnly {
		t.Fatalf("imported-digest ContainerImageDigestOnly = false, want true")
	}
	jLegacy, err := d.GetJobByName("imported-legacy")
	if err != nil {
		t.Fatal(err)
	}
	if jLegacy.ContainerImageDigestOnly {
		t.Fatalf("imported-legacy ContainerImageDigestOnly = true, want false")
	}
}

func TestRunner_StagedClassicDigestOnlyRecordsMetadata(t *testing.T) {
	volDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(volDir, "d.txt"), []byte("staged-data"), 0600); err != nil {
		t.Fatal(err)
	}
	wantDigest := "docker.io/library/nginx@" + runnerTestDigestA
	fake := newFakeDockerDigestServer("defweb", volDir, "nginx:1.27", "sha256:def-v1", []string{"nginx@" + runnerTestDigestA})
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	bindFakeDocker(t, srv)

	r, d := newTestRunner(t)
	r.serverKey = make([]byte, 32)
	storageDir := t.TempDir()
	cfg, _ := json.Marshal(map[string]string{"path": storageDir})
	destID, err := d.CreateStorageDestination(db.StorageDestination{
		Name: "classic-staged", Type: "local", Config: string(cfg),
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{
		Name:                     "digest-staged",
		StorageDestID:            destID,
		BackupTypeChain:          "full",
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
		JobID: jobID, ItemType: "container", ItemName: "defweb", ItemID: "defweb-id", Settings: string(itemSettings),
	}); err != nil {
		t.Fatal(err)
	}

	r.RunJob(jobID)

	runs, err := d.GetJobRuns(jobID, 1)
	if err != nil || len(runs) != 1 || runs[0].Status != "completed" {
		t.Fatalf("staged runs = %+v, err = %v", runs, err)
	}
	rps, err := d.ListRestorePoints(jobID)
	if err != nil || len(rps) != 1 {
		t.Fatalf("rps = %+v, err = %v", rps, err)
	}
	if rps[0].ItemImageFormats()["defweb"] != db.ImageFormatDigest {
		t.Fatalf("staged ItemImageFormats = %v, want digest", rps[0].ItemImageFormats())
	}
	if rps[0].ItemImageDigests()["defweb"] != wantDigest {
		t.Fatalf("staged ItemImageDigests = %v, want %s", rps[0].ItemImageDigests(), wantDigest)
	}
}
