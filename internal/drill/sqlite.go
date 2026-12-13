package drill

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// SQLite proves SQLite databases restorable on the host, with no container:
// every database the extraction staged is opened read-only and checked with
// PRAGMA integrity_check (quick_check above 1 GiB) under a 5-minute timeout
// each (engine.CheckSQLiteIntegrity, #791). Databases are checked one at a
// time.
type SQLite struct {
	// Check is the integrity check; nil means engine.CheckSQLiteIntegrity.
	Check func(ctx context.Context, path string) (engine.SQLiteCheck, error)
}

// SQLite discovery bounds, matching the backup side (#791).
const (
	maxSQLiteDatabases  = 128
	maxSQLiteCandidates = 1024
	// maxProblemsShown bounds the integrity findings stored per database.
	maxProblemsShown = 3
)

// sqliteExtensions are the names that make a file a candidate, as in backup
// discovery; a file with an adjacent -wal is one too.
var sqliteExtensions = []string{".db", ".sqlite", ".sqlite3", ".db3"}

// Engine is "sqlite".
func (SQLite) Engine() string { return string(engine.DatabaseSQLite) }

// Wants an item whose backup recorded SQLite databases.
func (SQLite) Wants(c Candidate) bool { return c.DumpKind == string(engine.DatabaseSQLite) }

// Drill checks every SQLite database under ws.Dir.
func (k SQLite) Drill(ctx context.Context, ws Workspace) (Result, bool) {
	check := k.Check
	if check == nil {
		check = engine.CheckSQLiteIntegrity
	}
	dbs, more, err := discoverSQLite(ctx, ws.Dir)
	if err != nil {
		if ctx.Err() != nil {
			return Result{Status: db.DrillItemCancelled, Error: "Restore Drill cancelled while looking for SQLite databases"}, true
		}
		return Result{Status: db.DrillItemFailed, Error: "Could not read the restored files: " + err.Error()}, true
	}
	if len(dbs) == 0 {
		if k.Wants(ws.Item) {
			return Result{Status: db.DrillItemFailed, Error: "The backup recorded SQLite databases for this item, but none were found in the restored files"}, true
		}
		return Result{}, false
	}

	var passed, failed []string
	for _, rel := range dbs {
		if ctx.Err() != nil {
			return Result{Status: db.DrillItemCancelled, ProbeDetail: probeDetail(passed, failed, 0),
				Error: fmt.Sprintf("Restore Drill cancelled after %d of %d SQLite databases", len(passed)+len(failed), len(dbs))}, true
		}
		abs := filepath.Join(ws.Dir, filepath.FromSlash(rel))
		if err := dropLinkedSidecars(abs); err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", rel, err))
			continue
		}
		res, err := check(ctx, abs)
		switch {
		case err != nil && ctx.Err() != nil && !errors.Is(err, context.DeadlineExceeded):
			return Result{Status: db.DrillItemCancelled, ProbeDetail: probeDetail(passed, failed, 0),
				Error: fmt.Sprintf("Restore Drill cancelled after %d of %d SQLite databases", len(passed)+len(failed), len(dbs))}, true
		case err != nil:
			failed = append(failed, fmt.Sprintf("%s: %v", rel, err))
		case !res.OK:
			problems := res.Problems
			extra := ""
			if len(problems) > maxProblemsShown {
				extra = fmt.Sprintf(" (+%d more)", len(problems)-maxProblemsShown)
				problems = problems[:maxProblemsShown]
			}
			failed = append(failed, fmt.Sprintf("%s: %s failed: %s%s", rel, res.Mode, strings.Join(problems, "; "), extra))
		default:
			passed = append(passed, fmt.Sprintf("%s (%s, %s)", rel, res.Mode, humanBytes(res.Bytes)))
		}
	}
	out := Result{Status: db.DrillItemPassed, ProbeDetail: probeDetail(passed, failed, more)}
	if len(failed) > 0 {
		out.Status = db.DrillItemFailed
		out.Error = strings.Join(failed, "\n")
	}
	return out, true
}

func probeDetail(passed, failed []string, more int) string {
	var b strings.Builder
	total := len(passed) + len(failed)
	fmt.Fprintf(&b, "%d of %d SQLite %s passed", len(passed), total, plural(total, "database", "databases"))
	if len(passed) > 0 {
		b.WriteString(": ")
		b.WriteString(strings.Join(passed, "; "))
	}
	if more > 0 {
		fmt.Fprintf(&b, ". %d more not checked (limit %d per item)", more, maxSQLiteDatabases)
	}
	return b.String()
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// discoverSQLite returns the SQLite databases under dir, slash-separated and
// relative to it, sorted, at most maxSQLiteDatabases, and how many more there
// were. Links are never followed and never count as databases: WalkDir does
// not descend into a linked directory, and only regular files are candidates.
func discoverSQLite(ctx context.Context, dir string) ([]string, int, error) {
	candidates := map[string]bool{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if p == dir {
				return walkErr
			}
			return nil // an unreadable subdirectory holds nothing we can check
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !d.Type().IsRegular() || len(candidates) >= maxSQLiteCandidates {
			return nil
		}
		name := d.Name()
		if base, ok := strings.CutSuffix(name, "-wal"); ok && base != "" {
			candidates[filepath.Join(filepath.Dir(p), base)] = true
			return nil
		}
		ext := strings.ToLower(filepath.Ext(name))
		for _, want := range sqliteExtensions {
			if ext == want {
				candidates[p] = true
				break
			}
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	var dbs []string
	for p := range candidates {
		info, err := os.Lstat(p)
		if err != nil || !info.Mode().IsRegular() || !engine.IsSQLiteDatabaseFile(p) {
			continue
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			continue
		}
		dbs = append(dbs, filepath.ToSlash(rel))
	}
	sort.Strings(dbs)
	more := 0
	if len(dbs) > maxSQLiteDatabases {
		more = len(dbs) - maxSQLiteDatabases
		dbs = dbs[:maxSQLiteDatabases]
	}
	return dbs, more, nil
}

// dropLinkedSidecars removes a restored -wal, -shm or -journal beside db that
// is not a regular file. The backup may hold links there, and SQLite would
// follow one to a live file; removing it only changes the drill's staging.
func dropLinkedSidecars(db string) error {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		p := db + suffix
		info, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspecting %s: %w", filepath.Base(p), err)
		}
		if info.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(p); err != nil {
			return fmt.Errorf("removing the restored %s, which is not a regular file: %w", filepath.Base(p), err)
		}
	}
	return nil
}

// humanBytes renders n in binary units for probe details.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
