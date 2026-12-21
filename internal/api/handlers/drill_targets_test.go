package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// A Drill Target (#856) is added only with an explicit confirmation, never
// for a backed-up container, only after Docker's checks pass, and appears on
// the Restore Drills card until it is removed.
func TestDrillTargetEndpoints(t *testing.T) {
	e := newDrillEnv(t)
	if _, err := e.db.AddJobItem(db.JobItem{JobID: e.jobID, ItemType: "container", ItemName: "nextcloud-db", ItemID: "x"}); err != nil {
		t.Fatal(err)
	}
	var checked []string
	e.h.SetDrillTargetChecker(func(_ context.Context, name string, kind engine.DatabaseKind, jobContainers engine.BackedUpContainers) (engine.DrillTargetInfo, error) {
		checked = append(checked, name+"/"+strings.Join(jobContainers.Names(), ","))
		if name == "host-pg" {
			return engine.DrillTargetInfo{}, errors.New("it uses the host network mode")
		}
		return engine.DrillTargetInfo{ID: "id-" + name, Name: name, Kind: kind}, nil
	})
	changes := 0
	e.h.SetConfigChangeHook(func() { changes++ })
	post := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		e.h.AddDrillTarget(w, newReq("POST", "/", []byte(body)))
		return w
	}
	for _, tc := range []struct {
		body     string
		code     int
		contains string
	}{
		{`{"container_name":"pg-drill","db_kind":"postgres"}`, http.StatusBadRequest, "confirm"},
		{`{"container_name":"pg-drill","db_kind":"postgres","confirm":false}`, http.StatusBadRequest, "confirm"},
		{`{"container_name":"../x","db_kind":"postgres","confirm":true}`, http.StatusBadRequest, "container name"},
		{`{"container_name":"pg-drill","db_kind":"sqlite","confirm":true}`, http.StatusBadRequest, "db_kind"},
		{`not json`, http.StatusBadRequest, "invalid"},
		{`{"container_name":"nextcloud-db","db_kind":"postgres","confirm":true}`, http.StatusConflict, "a Job backs it up"},
		{`{"container_name":"host-pg","db_kind":"postgres","confirm":true}`, http.StatusUnprocessableEntity, "host network mode"},
	} {
		if w := post(tc.body); w.Code != tc.code || !strings.Contains(w.Body.String(), tc.contains) {
			t.Errorf("%s = %d %s; want %d containing %q", tc.body, w.Code, w.Body, tc.code, tc.contains)
		}
	}
	if targets, _ := e.db.ListDrillTargets(t.Context()); len(targets) != 0 || changes != 0 {
		t.Fatalf("refused requests recorded %+v (changes %d)", targets, changes)
	}
	w := post(`{"container_name":"pg-drill","db_kind":"postgres","confirm":true}`)
	var got db.DrillTarget
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID == 0 || got.ContainerID != "id-pg-drill" || got.ConfirmedAt.IsZero() || got.CreatedAt.IsZero() {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}
	if checked[len(checked)-1] != "pg-drill/nextcloud-db" || changes != 1 {
		t.Fatalf("checked = %v, changes = %d", checked, changes)
	}
	if w := post(`{"container_name":"pg-drill","db_kind":"postgres","confirm":true}`); w.Code != http.StatusConflict {
		t.Fatalf("second add = %d %s", w.Code, w.Body)
	}
	var card struct {
		Targets []db.DrillTarget `json:"drill_targets"`
	}
	if w := e.call(e.h.RecoveryDrills, "GET", "/"); json.Unmarshal(w.Body.Bytes(), &card) != nil || len(card.Targets) != 1 || card.Targets[0].ContainerName != "pg-drill" {
		t.Fatalf("card = %s", w.Body)
	}
	id := strconv.FormatInt(got.ID, 10)
	// A drill holding the target keeps it designated until it finishes.
	_, release, err := e.svc.HoldDrillTarget(t.Context(), "pg-drill", "id-pg-drill", engine.DatabasePostgres)
	if err != nil {
		t.Fatal(err)
	}
	if w := e.call(e.h.DeleteDrillTarget, "DELETE", "/", "id", id); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "using this drill target") || changes != 1 {
		t.Fatalf("delete while held = %d %s", w.Code, w.Body)
	}
	release()
	if w := e.call(e.h.DeleteDrillTarget, "DELETE", "/", "id", id); w.Code != http.StatusNoContent || changes != 2 {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	if w := e.call(e.h.DeleteDrillTarget, "DELETE", "/", "id", id); w.Code != http.StatusNotFound {
		t.Fatalf("second delete = %d %s", w.Code, w.Body)
	}
}

// Without Docker no target can be checked, so none is added.
func TestAddDrillTargetWithoutDocker(t *testing.T) {
	e := newDrillEnv(t)
	w := httptest.NewRecorder()
	e.h.AddDrillTarget(w, newReq("POST", "/", []byte(`{"container_name":"pg","db_kind":"postgres","confirm":true}`)))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}
}

// The picker's candidates come from Docker, checked with the backed-up
// containers, and an existing target is marked as one (#856).
func TestDrillTargetCandidatesEndpoint(t *testing.T) {
	e := newDrillEnv(t)
	w := e.call(e.h.DrillTargetCandidates, "GET", "/")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"available":false`) || !strings.Contains(w.Body.String(), `"candidates":[]`) {
		t.Fatalf("without Docker = %d %s", w.Code, w.Body)
	}
	if _, err := e.db.AddJobItem(db.JobItem{JobID: e.jobID, ItemType: "container", ItemName: "nextcloud-db", ItemID: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.AddDrillTarget(t.Context(), db.DrillTarget{ContainerName: "pg-drill", ContainerID: "id", DBKind: "postgres", ConfirmedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	var gotJobs []string
	e.h.SetDrillTargetLister(func(_ context.Context, jobContainers engine.BackedUpContainers) ([]engine.DrillTargetCandidate, error) {
		gotJobs = jobContainers.Names()
		return []engine.DrillTargetCandidate{
			{Name: "nextcloud-db", Kind: engine.DatabasePostgres, Reason: "a Job backs it up; a drill would replace data that is being backed up"},
			{Name: "pg-drill", Kind: engine.DatabasePostgres, Eligible: true},
			{Name: "pg-spare", Kind: engine.DatabasePostgres, Eligible: true},
		}, nil
	})
	w = e.call(e.h.DrillTargetCandidates, "GET", "/")
	var body struct {
		Available  bool `json:"available"`
		Candidates []struct {
			ContainerName string `json:"container_name"`
			DBKind        string `json:"db_kind"`
			Eligible      bool   `json:"eligible"`
			Reason        string `json:"reason"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK || !body.Available || len(body.Candidates) != 3 {
		t.Fatalf("candidates = %d %s", w.Code, w.Body)
	}
	if !slices.Equal(gotJobs, []string{"nextcloud-db"}) {
		t.Errorf("job containers = %v", gotJobs)
	}
	if c := body.Candidates[1]; c.ContainerName != "pg-drill" || c.Eligible || c.Reason != "it is already a drill target" {
		t.Errorf("existing target = %+v", c)
	}
	if c := body.Candidates[2]; !c.Eligible || c.Reason != "" || c.DBKind != "postgres" {
		t.Errorf("eligible = %+v", c)
	}
	e.h.SetDrillTargetLister(func(context.Context, engine.BackedUpContainers) ([]engine.DrillTargetCandidate, error) {
		return nil, errors.New("Cannot connect to the Docker daemon")
	})
	if w := e.call(e.h.DrillTargetCandidates, "GET", "/"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("Docker down = %d %s", w.Code, w.Body)
	}
}

// A database error answers 500 on every Drill Target endpoint, and a bad id
// or container name is refused before anything is read (#856).
func TestDrillTargetEndpointsErrors(t *testing.T) {
	e := newDrillEnv(t)
	e.h.SetDrillTargetChecker(func(context.Context, string, engine.DatabaseKind, engine.BackedUpContainers) (engine.DrillTargetInfo, error) {
		return engine.DrillTargetInfo{ID: "id"}, nil
	})
	e.h.SetDrillTargetLister(func(context.Context, engine.BackedUpContainers) ([]engine.DrillTargetCandidate, error) {
		return nil, nil
	})
	if w := e.call(e.h.DeleteDrillTarget, "DELETE", "/", "id", "x"); w.Code != http.StatusBadRequest {
		t.Errorf("bad id = %d", w.Code)
	}
	if validContainerName(strings.Repeat("a", 256)) || validContainerName("") {
		t.Error("an empty or over-long name was accepted")
	}
	_ = e.db.Close()
	post := httptest.NewRecorder()
	e.h.AddDrillTarget(post, newReq("POST", "/", []byte(`{"container_name":"pg-drill","db_kind":"postgres","confirm":true}`)))
	for name, code := range map[string]int{
		"add":        post.Code,
		"candidates": e.call(e.h.DrillTargetCandidates, "GET", "/").Code,
		"delete":     e.call(e.h.DeleteDrillTarget, "DELETE", "/", "id", "1").Code,
		"card":       e.call(e.h.RecoveryDrills, "GET", "/").Code,
	} {
		if code != http.StatusInternalServerError {
			t.Errorf("%s on a closed database = %d", name, code)
		}
	}
}

// A target with a pending recovery record is not removed: start-up would
// still put the container back from it (#856).
func TestDeleteDrillTargetWithPendingRecovery(t *testing.T) {
	e := newDrillEnv(t)
	cid := strings.Repeat("a", 64)
	id, err := e.db.AddDrillTarget(t.Context(), db.DrillTarget{ContainerName: "pg-drill", ContainerID: cid, DBKind: "postgres", ConfirmedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	e.svc.SetDrillTargetJournalDir(t.TempDir())
	if err := e.svc.BeginDrillTargetRecovery(t.Context(), engine.DrillTargetRecovery{ContainerID: cid, ContainerName: "pg-drill"}); err != nil {
		t.Fatal(err)
	}
	w := e.call(e.h.DeleteDrillTarget, "DELETE", "/", "id", strconv.FormatInt(id, 10))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "did not finish putting this container back") {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	if err := e.svc.EndDrillTargetRecovery(t.Context(), cid); err != nil {
		t.Fatal(err)
	}
	if w := e.call(e.h.DeleteDrillTarget, "DELETE", "/", "id", strconv.FormatInt(id, 10)); w.Code != http.StatusNoContent {
		t.Fatalf("delete after recovery = %d %s", w.Code, w.Body)
	}
}

// The Docker checks finish inside the routes' write deadline (#856).
func TestDrillTargetWriteTimeoutCoversTheDockerCheck(t *testing.T) {
	if DrillTargetWriteTimeout <= drillTargetCheckTimeout+5*time.Second {
		t.Fatalf("write timeout %v does not cover the %v check", DrillTargetWriteTimeout, drillTargetCheckTimeout)
	}
}

// A Job that adopts the container while Docker is checked wins: the
// designation is refused with 409, not recorded beside it (#856).
func TestAddDrillTargetLosesToAJobDuringTheCheck(t *testing.T) {
	e := newDrillEnv(t)
	e.h.SetDrillTargetChecker(func(_ context.Context, name string, kind engine.DatabaseKind, _ engine.BackedUpContainers) (engine.DrillTargetInfo, error) {
		if _, err := e.db.AddJobItem(db.JobItem{JobID: e.jobID, ItemType: "container", ItemName: name, ItemID: "x"}); err != nil {
			t.Error(err)
		}
		return engine.DrillTargetInfo{ID: "id-" + name, Name: name, Kind: kind}, nil
	})
	w := httptest.NewRecorder()
	e.h.AddDrillTarget(w, newReq("POST", "/", []byte(`{"container_name":"pg-drill","db_kind":"postgres","confirm":true}`)))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "a Job backs it up") {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}
	if targets, _ := e.db.ListDrillTargets(t.Context()); len(targets) != 0 {
		t.Fatalf("recorded %+v", targets)
	}
}
