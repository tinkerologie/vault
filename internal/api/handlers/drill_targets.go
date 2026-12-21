package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/engine"
)

// DrillTargetChecker checks that a container can be a Drill Target (#856)
// without changing it (engine.ContainerHandler.CheckDrillTarget).
type DrillTargetChecker func(ctx context.Context, name string, kind engine.DatabaseKind, jobContainers []string) (engine.DrillTargetInfo, error)

// SetDrillTargetChecker sets what checks a container before it becomes a
// Drill Target.
func (h *DrillHandler) SetDrillTargetChecker(fn DrillTargetChecker) { h.checkTarget = fn }

// DrillTargetLister lists the database containers that could be Drill
// Targets, each with why it cannot be one (engine.ContainerHandler.
// DrillTargetCandidates).
type DrillTargetLister func(ctx context.Context, jobContainers []string) ([]engine.DrillTargetCandidate, error)

// SetDrillTargetLister sets what lists the Drill targets picker's candidates.
func (h *DrillHandler) SetDrillTargetLister(fn DrillTargetLister) { h.listTargets = fn }

// drillTargetCandidate is one entry of the Drill targets picker.
type drillTargetCandidate struct {
	ContainerName string `json:"container_name"`
	DBKind        string `json:"db_kind"`
	Eligible      bool   `json:"eligible"`
	Reason        string `json:"reason"`
}

// DrillTargetCandidates lists the database containers on this server with
// whether each can be a Drill Target and, if not, why, so the picker offers
// only what POST /recovery/drill-targets accepts. It changes nothing.
//
//	GET /api/v1/recovery/drill-targets/candidates
func (h *DrillHandler) DrillTargetCandidates(w http.ResponseWriter, r *http.Request) {
	out := []drillTargetCandidate{}
	if h.listTargets == nil {
		respondJSON(w, http.StatusOK, map[string]any{"available": false, "candidates": out})
		return
	}
	jobContainers, err := h.jobContainers(r.Context())
	if err != nil {
		respondInternalError(w, err)
		return
	}
	targets, err := h.db.ListDrillTargets(r.Context())
	if err != nil {
		respondInternalError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), drillTargetCheckTimeout)
	defer cancel()
	found, err := h.listTargets(ctx, jobContainers)
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "Docker is not available: "+err.Error())
		return
	}
	for _, c := range found {
		e := drillTargetCandidate{ContainerName: c.Name, DBKind: string(c.Kind), Eligible: c.Eligible, Reason: c.Reason}
		if slices.ContainsFunc(targets, func(t db.DrillTarget) bool { return t.ContainerName == c.Name }) {
			e.Eligible, e.Reason = false, "it is already a drill target"
		}
		out = append(out, e)
	}
	respondJSON(w, http.StatusOK, map[string]any{"available": true, "candidates": out})
}

// jobContainers names every container a Job backs up.
func (h *DrillHandler) jobContainers(ctx context.Context) ([]string, error) {
	items, err := h.db.ListJobItems(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, it := range items {
		if it.ItemType == "container" {
			out = append(out, it.ItemName)
		}
	}
	return out, nil
}

// maxDrillTargetBody bounds a Drill Target request.
const maxDrillTargetBody = 4 << 10

// drillTargetCheckTimeout bounds asking Docker about the container.
const drillTargetCheckTimeout = 30 * time.Second

// DrillTargetWriteTimeout is the write deadline of the routes that ask
// Docker (adding a target, listing candidates): longer than the check, so
// its error still reaches the caller. The web client waits longer still.
const DrillTargetWriteTimeout = 45 * time.Second

// AddDrillTarget designates a container as a Drill Target: its data is
// replaced on every Restore Drill that names it. It needs an explicit
// confirmation and is refused for a container any Job backs up, a host or
// container: network mode, another database, and data Vault cannot safely
// replace.
//
//	POST /api/v1/recovery/drill-targets  {"container_name": "pg-drill", "db_kind": "postgres", "confirm": true}
func (h *DrillHandler) AddDrillTarget(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ContainerName string `json:"container_name"`
		DBKind        string `json:"db_kind"`
		Confirm       bool   `json:"confirm"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxDrillTargetBody)).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	name, kind := strings.TrimSpace(body.ContainerName), engine.DatabaseKind(strings.TrimSpace(body.DBKind))
	switch {
	case !body.Confirm:
		respondError(w, http.StatusBadRequest, "confirm that every Restore Drill replaces this container's data (confirm: true)")
		return
	case !validContainerName(name):
		respondError(w, http.StatusBadRequest, "container_name must be a container name")
		return
	case !engine.DrillsDatabaseKind(kind):
		respondError(w, http.StatusBadRequest, "db_kind must be one of postgres, mysql, mariadb, mongodb, redis, valkey")
		return
	case h.checkTarget == nil:
		respondError(w, http.StatusServiceUnavailable, "Docker is not available on this server")
		return
	}
	jobContainers, err := h.jobContainers(r.Context())
	if err != nil {
		respondInternalError(w, err)
		return
	}
	if slices.Contains(jobContainers, name) {
		respondError(w, http.StatusConflict, name+" cannot be a drill target: a Job backs it up, and a drill would replace its data")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), drillTargetCheckTimeout)
	defer cancel()
	info, err := h.checkTarget(ctx, name, kind, jobContainers)
	if err != nil {
		respondError(w, http.StatusUnprocessableEntity, name+" cannot be a drill target: "+err.Error())
		return
	}
	target := db.DrillTarget{ContainerName: info.Name, ContainerID: info.ID, DBKind: string(info.Kind), ConfirmedAt: time.Now().UTC()}
	// The database refuses the row if a Job adopted the container while
	// Docker was checked (auto-include or a Job save).
	id, err := h.db.AddDrillTarget(r.Context(), target)
	if errors.Is(err, db.ErrDrillTargetBackedUp) {
		respondError(w, http.StatusConflict, name+" cannot be a drill target: a Job backs it up, and a drill would replace its data")
		return
	}
	if errors.Is(err, db.ErrDrillTargetExists) {
		respondError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		respondInternalError(w, err)
		return
	}
	target.ID = id
	// Answer with the row as stored, created_at included.
	if stored, err := h.db.GetDrillTargetByName(r.Context(), target.ContainerName); err == nil && stored.ID == id {
		target = stored
	}
	log.Printf("api: %s designated as a %s drill target", target.ContainerName, target.DBKind)
	if h.configChanged != nil {
		h.configChanged()
	}
	respondJSON(w, http.StatusCreated, target)
}

// DeleteDrillTarget removes a Drill Target. Job items that name it are
// skipped by later drills until it is designated again or cleared.
//
//	DELETE /api/v1/recovery/drill-targets/{id}
func (h *DrillHandler) DeleteDrillTarget(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r, "id")
	if !ok {
		return
	}
	t, err := h.db.GetDrillTarget(r.Context(), id)
	if err != nil {
		respondLookupError(w, err, "drill target not found")
		return
	}
	// A running drill holds its target: it stays designated until the
	// drill has put it back.
	err = h.drills.WithDrillTargetFree(t.ContainerName, t.ContainerID, func() error { return h.db.DeleteDrillTarget(r.Context(), id) })
	if errors.Is(err, drill.ErrDrillTargetInUse) || errors.Is(err, drill.ErrDrillTargetRecoveryPending) {
		respondError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		respondLookupError(w, err, "drill target not found")
		return
	}
	if h.configChanged != nil {
		h.configChanged()
	}
	w.WriteHeader(http.StatusNoContent)
}

// validContainerName reports whether name is a Docker container name.
func validContainerName(name string) bool {
	if name == "" || len(name) > 255 {
		return false
	}
	for i, r := range name {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || (i > 0 && strings.ContainsRune("_.-", r))
		if !ok {
			return false
		}
	}
	return true
}
