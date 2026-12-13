package runner

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// An auto-include Job that runs while a Restore Drill's throwaway container
// is up never adds it, so never stops or backs it up: through the real
// container listing against a Docker that refuses any change (#794 review).
func TestAutoIncludeNeverAdoptsDrillContainers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.47")
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			t.Errorf("auto-include changed Docker state: %s %s", r.Method, r.URL.Path)
			http.Error(w, "refused", http.StatusForbidden)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			_, _ = w.Write([]byte("OK"))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "web-id", "Names": []string{"/web"}, "Image": "nginx:alpine", "State": "running"},
				{"Id": "drill-id", "Names": []string{"/vault-drill-postgres-0123456789ab"}, "Image": "sha256:abc", "State": "running",
					"Labels": map[string]string{"vault.restore_drill": "true", "vault.restore_drill.kind": "postgres", "vault.exclude": "true"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_API_VERSION", "")

	r, d := newTestRunner(t)
	jobID, err := d.CreateJob(db.Job{Name: "auto-" + nextUniqueRunner(t), StorageDestID: createTestLocalDest(t, d),
		BackupTypeChain: "full", Enabled: true, AutoIncludeContainers: true})
	if err != nil {
		t.Fatal(err)
	}
	job, _ := d.GetJob(jobID)
	var items []db.JobItem
	r.reconcileAutoIncludeContainers(job, &items)
	if len(items) != 1 || items[0].ItemName != "web" {
		t.Fatalf("items = %+v, want only web", items)
	}
	stored, _ := d.GetJobItems(jobID)
	for _, it := range stored {
		if strings.HasPrefix(it.ItemName, "vault-drill-") {
			t.Fatalf("the drill container was added to the Job: %+v", it)
		}
	}
	if inv := r.gatherInventory(); inv.Containers["vault-drill-postgres-0123456789ab"] {
		t.Fatal("the drill container is in the live inventory")
	}
}
