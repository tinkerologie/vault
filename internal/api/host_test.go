package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// recordingHost answers every Host question and records which were asked.
type recordingHost struct {
	asked map[string]bool
	err   error
}

func (h *recordingHost) list(what, typ string) ([]engine.BackupItem, error) {
	h.asked[what] = true
	if h.err != nil {
		return nil, h.err
	}
	return []engine.BackupItem{{Name: "from-host-" + what, Type: typ, Settings: map[string]any{}}}, nil
}

func (h *recordingHost) VMs() ([]engine.BackupItem, error)     { return h.list("vms", "vm") }
func (h *recordingHost) Folders() ([]engine.BackupItem, error) { return h.list("folders", "folder") }
func (h *recordingHost) Plugins() ([]engine.BackupItem, error) { return h.list("plugins", "plugin") }
func (h *recordingHost) ZFSDatasets() ([]engine.BackupItem, error) {
	return h.list("zfs", "zfs")
}

func (h *recordingHost) PathCandidates() []string {
	h.asked["paths"] = true
	return []string{"/mnt/from-host"}
}

func (h *recordingHost) Inventory() engine.LiveInventory {
	h.asked["inventory"] = true
	return engine.LiveInventory{ContainersAvailable: true, Containers: map[string]bool{}}
}

// TestSetHostReplacesTheMachine checks that every endpoint that would read
// the machine (discovery and the stale-item scan) asks the Host instead, so
// the endpoint contract is the same on every OS (#963).
func TestSetHostReplacesTheMachine(t *testing.T) {
	database := testDB(t)
	dest, err := database.CreateStorageDestination(db.StorageDestination{Name: "d", Type: "local", Config: `{"path":"/tmp"}`})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := database.CreateJob(db.Job{Name: "j", Enabled: true, StorageDestID: dest})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: "gone", Settings: `{}`}); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(database, ServerConfig{Addr: ":0"})
	host := &recordingHost{asked: map[string]bool{}}
	srv.SetHost(host)

	for _, what := range []string{"vms", "folders", "plugins", "zfs"} {
		w := serve(srv, asLocal(httptest.NewRequest(http.MethodGet, "/api/v1/"+what, nil)))
		var body struct {
			Available bool `json:"available"`
			Items     []struct {
				Name string `json:"name"`
			} `json:"items"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK {
			t.Fatalf("GET /%s: %d %s", what, w.Code, w.Body)
		}
		if !body.Available || len(body.Items) != 1 || body.Items[0].Name != "from-host-"+what {
			t.Errorf("GET /%s = %s, want the host's item", what, w.Body)
		}
	}
	w := serve(srv, asLocal(httptest.NewRequest(http.MethodGet, "/api/v1/recovery/path-audit", nil)))
	var audit struct {
		Candidates []string `json:"candidates"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &audit); err != nil || len(audit.Candidates) != 1 || audit.Candidates[0] != "/mnt/from-host" {
		t.Errorf("GET path-audit = %d %s, want the host's candidates", w.Code, w.Body)
	}
	w = serve(srv, asLocal(httptest.NewRequest(http.MethodGet, "/api/v1/jobs/1/stale-items", nil)))
	if w.Code != http.StatusOK || !host.asked["inventory"] {
		t.Fatalf("GET stale-items: %d %s, inventory asked: %v", w.Code, w.Body, host.asked["inventory"])
	}
	var stale struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &stale); err != nil || stale.Count != 1 {
		t.Errorf("stale-items = %s, want the container the host lacks", w.Body)
	}
}

// TestSetHostReportsAnUnavailableHost checks a Host error is reported as an
// unavailable service, as the machine's own errors are.
func TestSetHostReportsAnUnavailableHost(t *testing.T) {
	srv := NewServer(testDB(t), ServerConfig{Addr: ":0"})
	srv.SetHost(&recordingHost{asked: map[string]bool{}, err: errors.New("libvirt is down")})
	for _, what := range []string{"vms", "folders", "plugins", "zfs"} {
		w := serve(srv, asLocal(httptest.NewRequest(http.MethodGet, "/api/v1/"+what, nil)))
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["available"] != false || body["error"] != "libvirt is down" {
			t.Errorf("GET /%s = %s, want unavailable with the host's error", what, w.Body)
		}
	}
}

// TestSetHostOnAReplica checks a read-only replica, which serves no
// discovery, still takes a Host for its stale-item scan.
func TestSetHostOnAReplica(t *testing.T) {
	srv := NewServer(testDB(t), ServerConfig{Addr: ":0", ReadOnly: true})
	srv.SetHost(&recordingHost{asked: map[string]bool{}})
	if srv.discoverHandler != nil {
		t.Fatal("a replica serves no discovery")
	}
}
