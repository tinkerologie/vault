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
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/format"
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
	// DrillImage is the custom drill image the Job item names (#855), used
	// instead of the recorded image; empty for the recorded one.
	DrillImage string `json:"drill_image,omitempty"`
	// DrillTarget names the Drill Target (#856) the Job item replays its
	// Database Dump into, instead of a throwaway Drill Container.
	DrillTarget string `json:"drill_target,omitempty"`
	// target is DrillTarget's designation; its ID is empty when the
	// container is no longer designated.
	target db.DrillTarget
	// jobContainers names every container any Job backs up.
	jobContainers engine.BackedUpContainers
}

// Listing is what the backup recorded for one Backup Item: its files at the
// Restore Point (the whole chain merged for an incremental), read from the
// backup's own file lists or deduplicated manifest, never from the restored
// files. Container paths are container-internal ("/config/app.db"); folder
// paths are relative to the folder.
type Listing struct {
	Files []engine.TarIndexEntry
	// DownloadBytes is what the restore downloads before extracting: the
	// classic archives of every chain step that holds the item. For a classic
	// container item this excludes the saved image and unused sidecars; when
	// DownloadSteps is populated, DownloadBytesFor narrows it further to the
	// volume archives that hold the planned paths. A deduplicated restore
	// streams chunks and downloads nothing first.
	DownloadBytes int64
	// DownloadSteps records each classic container chain step's downloadable
	// files (always-fetched metadata/base bytes, per-volume archives and their listings) so
	// DownloadBytesFor budgets only the archives selected for the drill (#858).
	DownloadSteps []StepDownload
	// Dump is the item's Database Dump artefact as the backup recorded it,
	// for a container whose dump a throwaway server replays (#794); nil
	// when the point holds none.
	Dump *DumpRecord
}

// StepDownload is one classic container chain step's drill download breakdown.
type StepDownload struct {
	// BaseBytes is the size of files the drill always fetches for this step
	// (config.json, volumes.json, other metadata, Database Dumps, and any
	// volume archive not mapped by volumes.json, with its listing if the merge
	// needs it).
	BaseBytes int64
	// MergeBytes is the subset of BaseBytes that MergeContainerChainStagingSelected
	// writes to staging/merged during a selective chain merge (config.json,
	// template.xml, volumes.json sidecars and unmapped volume archives — never
	// Database Dump files, which selective merge skips).
	MergeBytes int64
	// AllDestinations lists every mount destination in the step's volumes.json
	// so nested mounts route paths to the deepest containing destination.
	AllDestinations []string
	// Volumes lists each mapped volume archive, and the listings that the drill
	// fetches with them, with the stored size.
	Volumes []VolumeDownload
}

// VolumeDownload is one mapped volume archive, or the listing beside it, in a classic container step.
type VolumeDownload struct {
	// Destinations are the mounts that the backup restores from the archive: more
	// than one when a source is mounted twice, and none for one that no mount needs.
	Destinations []string
	Size         int64
}

// DumpRecord is what the backup recorded about an item's Database Dump: the
// artefact (database.sql, database.archive, database.rdb) and the image of
// the container that produced it.
type DumpRecord struct {
	// Kind is the engine recorded in the dump's metadata (database.meta.json
	// or __dbdump_meta__).
	Kind string
	// Bytes is the dump's uncompressed size: what the drill stages.
	Bytes int64
	// Oplog: a MongoDB archive that carries the oplog.
	Oplog bool
	// Image is the image the container ran at backup time.
	Image engine.DrillImage
}

// ErrNoListing reports a backup with no file list. A drill cannot tell which
// databases such a backup holds, so it does not drill it.
var ErrNoListing = errors.New("this backup has no file list, so a Restore Drill cannot tell which databases it holds")

// Plan is what one kind needs from a Backup Item, decided from the Listing.
type Plan struct {
	// Paths are the listed files to extract: databases and their sidecars.
	Paths []string
	// Expected are the listed databases the kind must find and check.
	Expected []engine.TarIndexEntry
	// Omitted counts listed candidates left out of Expected by a bound. An
	// item with omissions is never recorded as passed.
	Omitted int
	// Dump asks for the item's Database Dump artefact (Listing.Dump) to be
	// restored into Workspace.DumpPath.
	Dump bool
	// StageBytes is the staging the kind needs beyond the restored files,
	// such as a throwaway server's data directory. It counts toward the
	// item's size bound and free-space check.
	StageBytes int64
	// Problem, when set, is why the kind applies but has nothing it can
	// test; the item fails with it.
	Problem string
}

// Workspace is one Backup Item extracted for a drill.
type Workspace struct {
	// Dir is the mode-0700 directory the planned files were restored into.
	// Vault created it and removes it after every kind has run. Nothing
	// outside it may be written.
	Dir          string
	Item         Candidate
	RestorePoint db.RestorePoint
	// DumpPath is the restored, uncompressed Database Dump when a plan
	// asked for it (Plan.Dump), inside the drill's staging.
	DumpPath string
	// Dump is the listing's record of that dump.
	Dump *DumpRecord
	// ServerDir is an empty directory inside the drill's staging, for a
	// throwaway database server's data.
	ServerDir string

	// holdTarget and targetJournal hold the item's Drill Target and keep
	// its recovery record (#856); nil outside a Service run.
	holdTarget    func(ctx context.Context, name, id string, kind engine.DatabaseKind) (engine.BackedUpContainers, func(), error)
	targetJournal engine.DrillTargetJournal
}

// Result is one kind's outcome on one Backup Item. Status is one of the
// db.DrillItem* values.
type Result struct {
	Status          string
	ImageRef        string
	UsedTagFallback bool
	// CustomImage: the kind ran, or tried, the item's custom drill image.
	CustomImage bool
	OOMKilled   bool
	// ProbeDetail says what was tested, for the operator ("2 SQLite
	// databases passed: ..."). It must name paths relative to Workspace.Dir.
	ProbeDetail string
	// Error is the reason for a failed, incomplete, skipped or cancelled
	// result. The service strips the staging path and bounds it.
	Error string
	// DesignatedContainer names the Drill Target the kind ran, or tried to
	// run, in (#856).
	DesignatedContainer string
	// TargetChanged: the drill emptied that Drill Target's data.
	TargetChanged bool
	// TargetCleanupFailed: the Drill Target was not put back; the result
	// stays failed whatever else stops the drill.
	TargetCleanupFailed bool
}

// Kind is a drill kind: how one database engine is proven restorable.
//
// Implementations must keep every rule of ADR 0016: read and write only under
// Workspace.Dir, never start a container or VM from drilled data with access
// to the network, production data or host devices, honour ctx, and return
// within the service's time limit.
//
// Which kinds run on an item is decided from what the backup recorded, never
// from what happens to be on disk: a kind applies when its Plan says so. The
// item is proven restorable only when every applicable kind passed; a kind
// that applies but reports no status fails the item.
type Kind interface {
	// Engine is the db_engine recorded on the kind's results, such as "sqlite".
	Engine() string
	// Plan reports whether the kind applies to c, from c's recorded Database
	// Dump and the item's Listing, and which listed files it needs.
	Plan(c Candidate, l Listing) (Plan, bool)
	// Drill tests the files the plan named, restored under ws.Dir. It must
	// return a status.
	Drill(ctx context.Context, ws Workspace, p Plan) Result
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
	lacks := rp.Lacks()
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
		if lacks(name) {
			continue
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
// passed, failed when results failed and none passed, skipped when nothing
// was tested (no results, or every one skipped), and partial otherwise: an
// incomplete result (some databases checked, not all) is never passed.
func Rollup(items []db.RestoreDrillItem, stopped bool) (string, db.RestoreDrillCounts) {
	var c db.RestoreDrillCounts
	cancelled := stopped
	incomplete := 0
	for _, it := range items {
		c.Total++
		switch it.Status {
		case db.DrillItemPassed:
			c.Passed++
		case db.DrillItemFailed:
			c.Failed++
		case db.DrillItemCancelled:
			cancelled = true
		case db.DrillItemIncomplete:
			// Some databases checked, not all: never passed, counted with
			// the skipped ones.
			incomplete++
			c.Skipped++
		default:
			c.Skipped++
		}
	}
	switch {
	case cancelled:
		return db.DrillStatusCancelled, c
	case c.Total == 0 || (c.Skipped == c.Total && incomplete == 0):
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
	return format.Truncate(text, maxErrorBytes, "…")
}

// Errors returned when a drill cannot start.
var (
	// ErrBusy: another Restore Drill is running on this host.
	ErrBusy = errors.New("a Restore Drill is already running")
	// ErrNoDatabaseDumps: the Restore Point holds no DB-backed Backup Item.
	ErrNoDatabaseDumps = errors.New("this Restore Point has no Database Dumps to drill")
	// ErrLegacyRestorePoint: imported history cannot be drilled (ADR 0013).
	ErrLegacyRestorePoint = errors.New("imported AppData Backup history cannot be drilled")
	// ErrDisabled: Restore Drills are turned off (restore_drills_enabled,
	// #855). Schedules are kept and resume when they are turned on.
	ErrDisabled = errors.New("the Restore Drills switch is off, so Restore Drills are turned off; turn them on in Disaster Recovery, Drill settings")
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
