package engine

import (
	"context"
	"errors"
	"io"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

// pgServer1098 is a PostgreSQL server that knows its databases by content.
type pgServer1098 struct {
	mu          sync.Mutex
	databases   map[string]string // name -> content
	closed      map[string]bool   // refuses connections
	fail        string            // a statement holding this fails, or the "load"
	failTimes   int               // how often, 0 for always
	lost        string            // a statement holding this works but reports an error
	template1   bool              // template1 has content
	shut        bool              // app refused connections before the reload
	loads       int
	roleDropped bool
}

func init() { pgRollbackPoll, pgRollbackTimeout = time.Millisecond, 300*time.Millisecond }

var pgRename1098 = regexp.MustCompile(`^ALTER DATABASE "?([^"]+)"? RENAME TO "?([^"]+)"?$`)

func (s *pgServer1098) route(o client.ExecCreateOptions) execScript {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o.Cmd[0] != "psql" {
		return execScript{}
	}
	i := slices.Index(o.Cmd, "-c")
	if i < 0 {
		s.loads++
		s.databases["added"] = "partial"
		if s.fail == "load" {
			s.databases["app"] = "partial"
			return execScript{halfClose: true, exitCode: 3, output: muxFrame(2, "ERROR:  invalid input syntax for type integer: \"a@example.com\"\nDETAIL:  Key (email)=(a@example.com)")}
		}
		s.databases["app"], s.databases["postgres"], s.databases["added"] = "dump", "dump", "dump"
		return execScript{halfClose: true}
	}
	sql := o.Cmd[i+1]
	if s.fail != "" && s.fail != "load" && strings.Contains(sql, s.fail) {
		s.failTimes--
		if s.failTimes == 0 {
			s.fail = ""
		}
		return execFail(1, "ERROR:  refused")
	}
	out := s.run(sql)
	if s.lost != "" && strings.Contains(sql, s.lost) {
		s.lost = ""
		return execFail(2, "connection to server was lost")
	}
	return out
}

func (s *pgServer1098) run(sql string) execScript {
	name := strings.Trim(strings.TrimPrefix(strings.TrimPrefix(sql, "DROP DATABASE "), "CREATE DATABASE "), `"`)
	switch {
	case strings.HasPrefix(sql, "SELECT datname FROM pg_database WHERE datname = "):
		want := strings.TrimSuffix(strings.TrimPrefix(sql, "SELECT datname FROM pg_database WHERE datname = E'"), "'")
		if _, ok := s.databases[want]; ok {
			return execOut(want + "\x00")
		}
	case strings.HasPrefix(sql, "SELECT datname FROM pg_database WHERE NOT"):
		if s.shut {
			return execOut("app\x00")
		}
	case strings.HasPrefix(sql, "SELECT datname"):
		return execOut(strings.Join(slices.Sorted(maps.Keys(s.databases)), "\x00") + "\x00")
	case strings.HasPrefix(sql, "SELECT 'used'"):
		if s.template1 {
			return execOut("used\x00")
		}
	case strings.HasPrefix(sql, "SELECT rolname"):
		if s.loads > 0 && !s.roleDropped {
			return execOut("postgres\x00app user\x00added\x00of someone else\x00")
		}
		return execOut("postgres\x00app user\x00")
	case strings.HasPrefix(sql, "DROP ROLE"):
		s.roleDropped = sql == `DROP ROLE "added"`
	case strings.HasPrefix(sql, "SELECT spcname"):
		return execOut("pg_default\x00fast\x00")
	case strings.HasPrefix(sql, "DROP DATABASE"):
		delete(s.databases, name)
		delete(s.closed, name)
	case strings.HasPrefix(sql, "CREATE DATABASE postgres"):
		s.databases["postgres"] = "empty"
	case strings.HasSuffix(sql, "ALLOW_CONNECTIONS false"), strings.HasSuffix(sql, "ALLOW_CONNECTIONS true"):
		s.closed[strings.Split(sql, `"`)[1]] = strings.HasSuffix(sql, "false")
	default:
		if m := pgRename1098.FindStringSubmatch(sql); m != nil {
			s.databases[m[2]], s.closed[m[2]] = s.databases[m[1]], s.closed[m[1]]
			delete(s.databases, m[1])
			delete(s.closed, m[1])
		}
	}
	return execScript{}
}

const pgDump1098 = `CREATE ROLE "app user";
ALTER ROLE "app user" WITH LOGIN;
CREATE ROLE added;
ALTER ROLE added WITH LOGIN;
ALTER ROLE "app user" SET work_mem TO '1MB';
ALTER ROLE "app user" IN DATABASE app SET work_mem TO '2MB';
GRANT "app user" TO postgres WITH INHERIT TRUE GRANTED BY postgres;
GRANT "app user" TO added GRANTED BY postgres;
CREATE TABLESPACE fast OWNER postgres LOCATION '/fast';
\connect template1
\restrict a
CREATE TABLE in_template1();
COPY in_template1 FROM stdin;
row of template1
\.
--
-- PostgreSQL database dump complete
--
\unrestrict a
CREATE DATABASE added WITH TEMPLATE = template0;
CREATE DATABASE app WITH TEMPLATE = template0 ENCODING = 'UTF8';
\connect app
COPY public.t (v) FROM stdin;
CREATE DATABASE other WITH
CREATE ROLE "app user";
\.
\connect postgres
CREATE TABLE t();
--
-- PostgreSQL database cluster dump complete
--
`

func restorePostgres1098(t *testing.T, s *pgServer1098, script string) (warnings *RestoreWarnings, rec *routedExec, saved string, err error) {
	t.Helper()
	fx := newRestoreFixture458(t, true)
	rewriteConfig458(t, fx.sourceDir, func(m map[string]any) {
		cfg := m["Config"].(map[string]any)
		cfg["Image"], cfg["Env"] = "postgres:19", []string{"POSTGRES_PASSWORD=pw"}
	})
	writeFile458(t, filepath.Join(fx.sourceDir, DatabaseDumpFile), script)
	writeFile458(t, filepath.Join(fx.sourceDir, DatabaseReplayMarker), "")
	s.databases = map[string]string{"app": "volume", "other": "volume", "postgres": "volume"}
	s.closed = map[string]bool{}
	f, _ := newRestoreDaemon458()
	rec = installRoutedExec(f, s.route)
	warnings = &RestoreWarnings{}
	err = (&ContainerHandler{cli: f}).Restore(WithRestoreWarnings(sameServerRestore(t), warnings), BackupItem{Name: "db"}, fx.sourceDir, func(_ string, _ int, msg string) {
		if after, ok := strings.CutPrefix(msg, "database dump saved to "); ok {
			saved = after
		}
	})
	return warnings, rec, saved, err
}

// The dump goes into empty databases, never over the restored ones, so no row is
// stored twice. A database that the dump does not hold stays as it is.
func TestPostgresReloadReplacesTheRestoredDatabases(t *testing.T) {
	t.Parallel()
	s := &pgServer1098{}
	warnings, rec, saved, err := restorePostgres1098(t, s, pgDump1098)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.databases) != 4 || s.databases["app"] != "dump" || s.databases["postgres"] != "dump" || s.databases["other"] != "volume" {
		t.Errorf("databases = %v", s.databases)
	}
	if s.closed["other"] {
		t.Error("a database outside the dump was closed")
	}
	if len(warnings.List()) != 0 || saved != "" {
		t.Errorf("warnings = %v, saved = %q", warnings.List(), saved)
	}
	var script string
	for _, c := range rec.snapshot() {
		if c.opts.Cmd[0] == "psql" && !slices.Contains(c.opts.Cmd, "-c") {
			if !slices.Contains(c.opts.Cmd, "ON_ERROR_STOP=1") {
				t.Error("the reload hides errors")
			}
			script = c.conn.stdinString()
		}
	}
	want := pgDump1098
	// The restored roles keep their logins, settings and memberships.
	for _, line := range []string{`CREATE ROLE "app user";`, `ALTER ROLE "app user" WITH LOGIN;`, `ALTER ROLE "app user" SET work_mem TO '1MB';`,
		`GRANT "app user" TO postgres WITH INHERIT TRUE GRANTED BY postgres;`, `CREATE TABLESPACE fast OWNER postgres LOCATION '/fast';`} {
		want = strings.Replace(want, line+"\n", "", 1)
	}
	if script != want {
		t.Errorf("script = %q", script)
	}
	assertNoSecretOnArgv(t, rec, "pw")
}

// A load that fails gives the restored databases back, keeps the dump and says so.
func TestPostgresReloadFailurePutsTheDatabasesBack(t *testing.T) {
	t.Parallel()
	for _, fail := range []string{"load", "SELECT 'used'", "SELECT rolname", "SELECT spcname",
		`"postgres" WITH ALLOW_CONNECTIONS false`, `"postgres" RENAME`, "CREATE DATABASE postgres"} {
		t.Run(fail, func(t *testing.T) {
			t.Parallel()
			s := &pgServer1098{fail: fail}
			warnings, _, saved, err := restorePostgres1098(t, s, pgDump1098)
			if err != nil {
				t.Fatal(err)
			}
			if len(s.databases) != 3 || s.databases["app"] != "volume" || s.databases["postgres"] != "volume" || s.databases["other"] != "volume" {
				t.Errorf("databases = %v", s.databases)
			}
			for name, closed := range s.closed {
				if closed {
					t.Errorf("%s still refuses connections", name)
				}
			}
			if fail == "load" && !s.roleDropped {
				t.Error("a role that only the dump has is left")
			}
			got := strings.Join(warnings.List(), "|")
			if !strings.Contains(got, "loading it failed") || strings.Contains(got, "a@example.com") || strings.Contains(got, "vault_before") || saved == "" {
				t.Errorf("warnings = %q, saved = %q", got, saved)
			}
		})
	}
}

// When the old databases cannot be put back, the restore fails.
func TestPostgresReloadThatCannotBeUndoneFailsTheRestore(t *testing.T) {
	t.Parallel()
	s := &pgServer1098{fail: "ALLOW_CONNECTIONS"}
	if _, _, _, err := restorePostgres1098(t, s, pgDump1098); err == nil || !strings.Contains(err.Error(), "app as vault_before_reload_") {
		t.Fatalf("err = %v", err)
	}
}

// An old copy that cannot be dropped is named, and the restore still completes.
func TestPostgresReloadNamesALeftover(t *testing.T) {
	t.Parallel()
	s := &pgServer1098{fail: "DROP DATABASE"}
	warnings, _, _, err := restorePostgres1098(t, s, pgDump1098)
	if err != nil || s.databases["app"] != "dump" {
		t.Fatalf("err = %v, databases = %v", err, s.databases)
	}
	if got := strings.Join(warnings.List(), "|"); !strings.Contains(got, "vault_before_reload_") {
		t.Errorf("warnings = %q", got)
	}
}

func TestPGQuoting(t *testing.T) {
	t.Parallel()
	if got := pgQuoteIdent(`a"b`); got != `"a""b"` {
		t.Error(got)
	}
	if got := pgQuoteLiteral(`a'\b`); got != `E'a''\\b'` {
		t.Error(got)
	}
}

// template1 cannot be set aside, so its part of the dump stays out when it has
// content.
func TestPostgresReloadLeavesTemplate1Alone(t *testing.T) {
	t.Parallel()
	s := &pgServer1098{template1: true}
	_, rec, _, err := restorePostgres1098(t, s, pgDump1098)
	if err != nil {
		t.Fatal(err)
	}
	calls := rec.snapshot()
	i := slices.IndexFunc(calls, func(c routedCall) bool { return c.opts.Cmd[0] == "psql" && !slices.Contains(c.opts.Cmd, "-c") })
	script := calls[i].conn.stdinString()
	if strings.Contains(script, "template1") || !strings.Contains(script, "\\restrict a\n--\n\\unrestrict a\nCREATE DATABASE added") || !strings.HasSuffix(script, "cluster dump complete\n--\n") {
		t.Errorf("script = %q", script)
	}
}

// A dump that was cut off is never loaded, wherever it ends.
func TestPostgresReloadRefusesACutOffDump(t *testing.T) {
	t.Parallel()
	s := &pgServer1098{}
	warnings, _, saved, err := restorePostgres1098(t, s, pgDump1098[:strings.Index(pgDump1098, "\\connect postgres")])
	if err != nil || s.loads != 0 || s.databases["app"] != "volume" || saved == "" {
		t.Errorf("err = %v, loads = %d, databases = %v", err, s.loads, s.databases)
	}
	if got := strings.Join(warnings.List(), "|"); !strings.Contains(got, "cut off") {
		t.Errorf("warnings = %q", got)
	}
}

// The undo waits for a server that restarts, and goes by what exists when an
// answer was lost.
func TestPostgresReloadUndoIsPersistent(t *testing.T) {
	t.Parallel()
	for name, s := range map[string]*pgServer1098{
		"rename took effect, answer lost": {lost: `"postgres" RENAME`},
		"undo refused at first":           {lost: "CREATE DATABASE postgres", fail: "pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name", failTimes: 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, _, _, err := restorePostgres1098(t, s, pgDump1098); err != nil {
				t.Fatal(err)
			}
			if len(s.databases) != 3 || s.databases["app"] != "volume" || s.databases["postgres"] != "volume" {
				t.Errorf("databases = %v", s.databases)
			}
		})
	}
}

// A cancelled load is undone too, and the restore ends as cancelled.
func TestPostgresReloadCancelled(t *testing.T) {
	t.Parallel()
	s := &pgServer1098{fail: "load", databases: map[string]string{"app": "volume", "postgres": "volume"}, closed: map[string]bool{}}
	dump := filepath.Join(t.TempDir(), DatabaseDumpFile)
	writeFile458(t, dump, pgDump1098)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := &fakeDocker458{}
	installRoutedExec(f, func(o client.ExecCreateOptions) execScript {
		if cmdHas(o, "CREATE DATABASE postgres") {
			cancel()
		}
		return s.route(o)
	})
	err := (&ContainerHandler{cli: f}).restoreDatabase(ctx, "cid", "db", "postgres:19", []string{"POSTGRES_PASSWORD=pw"}, dump)
	if _, undone := errors.AsType[*reloadUndoneError](err); !undone || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if len(s.databases) != 2 || s.databases["app"] != "volume" || s.databases["postgres"] != "volume" {
		t.Errorf("databases = %v", s.databases)
	}
}

// The undo does not open a database that was closed before.
func TestPostgresReloadUndoKeepsADatabaseClosed(t *testing.T) {
	t.Parallel()
	s := &pgServer1098{fail: "load", shut: true}
	if _, _, _, err := restorePostgres1098(t, s, pgDump1098); err != nil {
		t.Fatal(err)
	}
	if !s.closed["app"] || s.closed["postgres"] {
		t.Errorf("closed = %v", s.closed)
	}
}

// A dropped statement goes with all its lines, and a value of any length ends
// where it ends.
func TestPGReloadFilterFollowsValues(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 70<<10)
	in := "ALTER ROLE app SET application_name TO 'one\nCREATE ROLE app;\n" + long + "\nit''s' ;\n" +
		"ALTER ROLE other SET application_name TO '" + long + "';\n" +
		"CREATE ROLE app;\nCREATE ROLE other;\n"
	want := "ALTER ROLE other SET application_name TO '" + long + "';\nCREATE ROLE other;\n"
	got, err := io.ReadAll(newPGReloadFilter(strings.NewReader(in), []string{"app"}, nil))
	if err != nil || string(got) != want {
		t.Errorf("err = %v, got %d bytes, want %d", err, len(got), len(want))
	}
}
