// Package drill runs Restore Drills (#793, ADR 0016): it restores the
// Database Dumps of one Restore Point into throwaway staging that Vault creates
// and owns, proves each one loads, records the outcome and removes the staging
// on every path.
//
// A drill never writes to a production location, never starts a container or
// VM from drilled data, only reads from the Destination, and is bounded in
// disk space, time and concurrency (one drill per host).
//
// Drill kinds are the extension point. A Kind decides which Backup Items it
// proves (by the kind of Database Dump the backup recorded) and tests what the
// extraction staged. The SQLite kind ships here; the Docker drill kinds
// (PostgreSQL, MySQL/MariaDB, MongoDB, Redis/Valkey, #794) are added by
// passing them to NewService next to it.
package drill

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/tinkerologie/vault/internal/db"
)

// Candidate is a DB-backed Backup Item of a Restore Point: one whose backup
// recorded a Database Dump (any engine, SQLite included).
type Candidate struct {
	Name string `json:"name"`
	// Type is the Backup Item type: "container" or "folder".
	Type string `json:"type"`
	// DumpKind is the engine.DatabaseKind the backup recorded ("sqlite",
	// "postgres", "mysql", "mariadb", "mongodb", "redis", "valkey").
	DumpKind string `json:"dump_kind"`
	// Captured is false when the backup's dump failed (a Partial Backup):
	// the raw files were archived, and the drill still tests them.
	Captured bool `json:"captured"`
}

// Workspace is one Backup Item extracted for a drill.
type Workspace struct {
	// Dir is the mode-0700 staging directory Vault created for this item and
	// removes after every kind has run. Nothing outside it may be written.
	Dir          string
	Item         Candidate
	RestorePoint db.RestorePoint
}

// Result is one kind's outcome on one Backup Item. Status is one of the
// db.DrillItem* values.
type Result struct {
	Status          string
	ImageRef        string
	UsedTagFallback bool
	OOMKilled       bool
	// ProbeDetail says what was tested, for the operator ("2 SQLite
	// databases passed: ..."). It must name paths relative to Workspace.Dir.
	ProbeDetail string
	// Error is the reason for a failed, skipped or cancelled result. The
	// service strips the staging path and bounds it before storing.
	Error string
}

// Kind is a drill kind: how one database engine is proven restorable.
//
// Implementations must keep every rule of ADR 0016: read and write only under
// Workspace.Dir, never start a container or VM from drilled data with access
// to the network, production data or host devices, honour ctx, and return
// within the service's time limit.
type Kind interface {
	// Engine is the db_engine recorded on the kind's results, such as "sqlite".
	Engine() string
	// Wants reports whether this kind proves c's recorded Database Dump. An
	// item is extracted only when some kind wants it; an item no kind wants
	// is recorded as skipped without being extracted.
	Wants(c Candidate) bool
	// Drill tests the extracted item. Every kind runs on every extracted
	// item; ok=false means the item holds nothing for this kind and no result
	// is recorded. A kind that wants the item must return a result.
	Drill(ctx context.Context, ws Workspace) (res Result, ok bool)
}

// maxCandidates bounds the Backup Items of one drill.
const maxCandidates = 256

// CandidatesFromRunLog returns the DB-backed Backup Items of rp from the item
// results its Backup Run recorded (job_runs.log): the items whose result
// carries a database_dump entry with a kind. Items the point does not hold,
// and item types that cannot carry a dump, are left out. A log that is not
// item results (an older or failed run) yields none.
func CandidatesFromRunLog(runLog string, rp db.RestorePoint) []Candidate {
	var entries []map[string]any
	if json.Unmarshal([]byte(runLog), &entries) != nil {
		return nil
	}
	members, known := rp.BackedUpItems()
	seen := map[string]bool{}
	var out []Candidate
	for _, e := range entries {
		name, _ := e["name"].(string)
		typ, _ := e["type"].(string)
		dump, _ := e["database_dump"].(map[string]any)
		kind, _ := dump["kind"].(string)
		if name == "" || kind == "" || seen[name] || (typ != "container" && typ != "folder") {
			continue
		}
		if known {
			if _, ok := members[name]; !ok {
				continue
			}
		}
		captured, _ := dump["captured"].(bool)
		seen[name] = true
		out = append(out, Candidate{Name: name, Type: typ, DumpKind: kind, Captured: captured})
		if len(out) == maxCandidates {
			break
		}
	}
	return out
}

// Rollup computes a drill's status and counts from its item results. A drill
// stopped part-way is cancelled. Otherwise it passed when every result
// passed, failed when results failed and none passed, partial when some
// passed and others failed or were skipped, and skipped when nothing was
// tested (no results, or every one skipped).
func Rollup(items []db.RestoreDrillItem, stopped bool) (string, db.RestoreDrillCounts) {
	var c db.RestoreDrillCounts
	cancelled := stopped
	for _, it := range items {
		c.Total++
		switch it.Status {
		case db.DrillItemPassed:
			c.Passed++
		case db.DrillItemFailed:
			c.Failed++
		case db.DrillItemCancelled:
			cancelled = true
		default:
			c.Skipped++
		}
	}
	switch {
	case cancelled:
		return db.DrillStatusCancelled, c
	case c.Total == 0 || c.Skipped == c.Total:
		return db.DrillStatusSkipped, c
	case c.Passed == c.Total:
		return db.DrillStatusPassed, c
	case c.Passed == 0 && c.Failed > 0:
		return db.DrillStatusFailed, c
	default:
		return db.DrillStatusPartial, c
	}
}

// maxErrorBytes bounds one stored error before the database's own bound.
const maxErrorBytes = 1024

// sanitize prepares text for storage and display: the staging path becomes
// "<staging>", control characters become spaces, and the result is bounded.
func sanitize(text string, staging ...string) string {
	for _, s := range staging {
		if s != "" {
			text = strings.ReplaceAll(text, s, "<staging>")
		}
	}
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text)
	text = strings.TrimSpace(text)
	if len(text) > maxErrorBytes {
		cut := maxErrorBytes
		for cut > 0 && (text[cut]&0xC0) == 0x80 {
			cut--
		}
		text = text[:cut] + "…"
	}
	return text
}

// Errors returned when a drill cannot start.
var (
	// ErrBusy: another Restore Drill is running on this host.
	ErrBusy = errors.New("a Restore Drill is already running")
	// ErrNoDatabaseDumps: the Restore Point holds no DB-backed Backup Item.
	ErrNoDatabaseDumps = errors.New("this Restore Point has no Database Dumps to drill")
	// ErrLegacyRestorePoint: imported history cannot be drilled (ADR 0013).
	ErrLegacyRestorePoint = errors.New("imported AppData Backup history cannot be drilled")
	// ErrWrongJob: the Restore Point belongs to another Job.
	ErrWrongJob = errors.New("the Restore Point does not belong to this Job")
)

// knownTrigger reports whether t is a recorded trigger.
func knownTrigger(t string) bool {
	return slices.Contains([]string{db.DrillTriggerManual, db.DrillTriggerScheduled}, t)
}

// elapsedMS is d in whole milliseconds, never negative.
func elapsedMS(d time.Duration) int64 {
	return max(d.Milliseconds(), 0)
}
