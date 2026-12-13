package runner

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// fakeDockerForDrill serves one running container whose /config is a bind
// mount of source. Once drilling is set, any request that would change a
// container or image fails the test: a drill never stops, creates, starts or
// removes a container and never loads an image.
type fakeDockerForDrill struct {
	t        *testing.T
	drilling atomic.Bool
	mu       sync.Mutex
	seen     []string
}

func (f *fakeDockerForDrill) serve(name, source string) http.Handler {
	inspect := map[string]any{
		"Id":     name + "-id",
		"Name":   "/" + name,
		"Image":  "sha256:" + strings.Repeat("a", 64),
		"Config": map[string]any{"Image": "fake/app:latest", "Labels": map[string]string{}},
		"HostConfig": map[string]any{
			"Binds": []string{source + ":/config"},
		},
		"Mounts": []map[string]any{{"Type": "bind", "Source": source, "Destination": "/config", "RW": true}},
		"State":  map[string]any{"Running": true, "Status": "running"},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.seen = append(f.seen, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		w.Header().Set("Api-Version", "1.47")
		w.Header().Set("Content-Type", "application/json")
		if f.drilling.Load() && r.Method != http.MethodGet && r.Method != http.MethodHead {
			f.t.Errorf("the drill changed Docker state: %s %s", r.Method, r.URL.Path)
			http.Error(w, "refused", http.StatusForbidden)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			_, _ = w.Write([]byte("OK"))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": name + "-id", "Names": []string{"/" + name}, "State": "running", "Image": "fake/app:latest"}})
		case strings.HasSuffix(r.URL.Path, "/containers/"+name+"/json"), strings.HasSuffix(r.URL.Path, "/containers/"+name+"-id/json"):
			_ = json.NewEncoder(w).Encode(inspect)
		case strings.HasSuffix(r.URL.Path, "/images/get"):
			// An empty image archive: two zero blocks.
			w.Header().Set("Content-Type", "application/x-tar")
			_, _ = w.Write(make([]byte, 1024))
		case strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:" + strings.Repeat("a", 64), "RepoTags": []string{"fake/app:latest"}})
		default:
			http.NotFound(w, r)
		}
	})
}

// runSQLiteContainerJob backs up a container whose appdata holds SQLite
// databases, through the real container engine against a fake Docker.
func runSQLiteContainerJob(t *testing.T, fake *fakeDockerForDrill, source string, dedupDest bool) (db.JobRun, *db.DB) {
	t.Helper()
	srv := httptest.NewServer(fake.serve("plex", source))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_API_VERSION", "")

	r, d := newTestRunner(t)
	r.serverKey = make([]byte, 32)
	cfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "ct-" + nextUniqueRunner(t), Type: "local", Config: string(cfg), DedupEnabled: dedupDest})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "ct-" + nextUniqueRunner(t), StorageDestID: destID, BackupTypeChain: "full",
		Enabled: true, Compression: "none", Encryption: "none", ContainerMode: "one_by_one"})
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false, engine.SettingSQLiteOnlineBackup: true})
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: "plex", ItemID: "plex", Settings: string(settings)}); err != nil {
		t.Fatal(err)
	}
	r.RunJob(jobID)
	runs, err := d.GetJobRuns(jobID, 1)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	if runs[0].Status != "completed" {
		t.Fatalf("backup = %+v", runs[0])
	}
	return runs[0], d
}

// A container drill goes through the real container restore in isolated
// drill mode: only the databases are restored, into the drill's staging,
// and Docker is never asked to change anything (#793 review).
func TestSQLiteRestoreDrillOfAContainer(t *testing.T) {
	for _, dedupDest := range []bool{false, true} {
		t.Run(fmt.Sprintf("dedup=%v", dedupDest), func(t *testing.T) {
			src := t.TempDir()
			writeSQLiteDB791(t, filepath.Join(src, "library.db"))
			if err := os.Mkdir(filepath.Join(src, "plugins"), 0o750); err != nil {
				t.Fatal(err)
			}
			writeSQLiteDB791(t, filepath.Join(src, "plugins", "state.sqlite"))
			if err := os.WriteFile(filepath.Join(src, "Preferences.xml"), []byte("<Preferences/>"), 0o600); err != nil {
				t.Fatal(err)
			}
			fake := &fakeDockerForDrill{t: t}
			backup, d := runSQLiteContainerJob(t, fake, src, dedupDest)
			before := snapshotTree(t, src)

			fake.drilling.Store(true)
			run, staged := drillRunStaged(t, d, backup)
			if run.Status != db.DrillStatusPassed || len(run.Items) != 1 {
				t.Fatalf("drill = %+v", run)
			}
			// Only the databases were restored, never Preferences.xml.
			if len(staged) != 2 || strings.Contains(strings.Join(staged, ","), "Preferences.xml") {
				t.Fatalf("restored %v", staged)
			}
			it := run.Items[0]
			if it.ItemName != "plex" || !strings.Contains(it.ProbeDetail, "2 of 2 SQLite databases passed") ||
				!strings.Contains(it.ProbeDetail, "config/library.db") || !strings.Contains(it.ProbeDetail, "config/plugins/state.sqlite") {
				t.Fatalf("item = %+v", it)
			}
			if after := snapshotTree(t, src); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Fatal("the container's appdata changed during the drill")
			}
		})
	}
}
