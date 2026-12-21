package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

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
	e.h.SetDrillTargetChecker(func(_ context.Context, name string, kind engine.DatabaseKind, jobContainers []string) (engine.DrillTargetInfo, error) {
		checked = append(checked, name+"/"+strings.Join(jobContainers, ","))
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
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID == 0 || got.ContainerID != "id-pg-drill" || got.ConfirmedAt.IsZero() {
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
