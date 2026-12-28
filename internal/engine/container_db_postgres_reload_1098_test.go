package engine

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/client"
)

// pgServer1098 is a PostgreSQL server that knows its databases by content.
type pgServer1098 struct {
	mu        sync.Mutex
	databases map[string]string // name -> content
	closed    map[string]bool   // refuses connections
	fail      string            // a statement or script holding this fails
	loads     int
}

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
		if s.fail == "load" {
			s.databases["app"] = "partial"
			return execScript{halfClose: true, exitCode: 3, output: muxFrame(2, "ERROR:  disk full\nDETAIL:  Key (email)=(a@example.com)")}
		}
		s.databases["app"], s.databases["postgres"] = "dump", "dump"
		return execScript{halfClose: true}
	}
	sql := o.Cmd[i+1]
	if s.fail != "" && s.fail != "load" && strings.Contains(sql, s.fail) {
		return execFail(1, "ERROR:  refused")
	}
	name := strings.Trim(strings.TrimPrefix(strings.TrimPrefix(sql, "DROP DATABASE "), "CREATE DATABASE "), `"`)
	switch {
	case strings.HasPrefix(sql, "SELECT datname FROM pg_database WHERE datname = "):
		want := strings.TrimSuffix(strings.TrimPrefix(sql, "SELECT datname FROM pg_database WHERE datname = E'"), "'")
		if _, ok := s.databases[want]; ok {
			return execOut(want + "\x00")
		}
	case strings.HasPrefix(sql, "SELECT datname"):
		return execOut("app\x00other\x00postgres\x00")
	case strings.HasPrefix(sql, "SELECT rolname"):
		return execOut("postgres\x00app user\x00")
	case strings.HasPrefix(sql, "SELECT spcname"):
		return execOut("pg_default\x00fast\x00")
	case strings.HasPrefix(sql, "DROP DATABASE"):
		delete(s.databases, name)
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
CREATE TABLESPACE fast OWNER postgres LOCATION '/fast';
\connect template1
CREATE DATABASE app WITH TEMPLATE = template0 ENCODING = 'UTF8';
\connect app
COPY public.t (v) FROM stdin;
CREATE DATABASE other WITH
CREATE ROLE "app user";
\.
\connect postgres
CREATE TABLE t();
`

func restorePostgres1098(t *testing.T, s *pgServer1098) (warnings *RestoreWarnings, rec *routedExec, saved string, err error) {
	t.Helper()
	fx := newRestoreFixture458(t, true)
	rewriteConfig458(t, fx.sourceDir, func(m map[string]any) {
		cfg := m["Config"].(map[string]any)
		cfg["Image"], cfg["Env"] = "postgres:19", []string{"POSTGRES_PASSWORD=pw"}
	})
	writeFile458(t, filepath.Join(fx.sourceDir, DatabaseDumpFile), pgDump1098)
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
	warnings, rec, saved, err := restorePostgres1098(t, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.databases) != 3 || s.databases["app"] != "dump" || s.databases["postgres"] != "dump" || s.databases["other"] != "volume" {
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
	want := strings.Replace(strings.Replace(pgDump1098, "CREATE ROLE \"app user\";\n", "", 1), "CREATE TABLESPACE fast OWNER postgres LOCATION '/fast';\n", "", 1)
	if script != want {
		t.Errorf("script = %q", script)
	}
	assertNoSecretOnArgv(t, rec, "pw")
}

// A load that fails gives the restored databases back, keeps the dump and says so.
func TestPostgresReloadFailurePutsTheDatabasesBack(t *testing.T) {
	t.Parallel()
	for _, fail := range []string{"load", "SELECT datname FROM pg_database WHERE datallowconn", "SELECT rolname", "SELECT spcname",
		`"postgres" WITH ALLOW_CONNECTIONS false`, `"postgres" RENAME`, "CREATE DATABASE postgres"} {
		t.Run(fail, func(t *testing.T) {
			t.Parallel()
			s := &pgServer1098{fail: fail}
			warnings, _, saved, err := restorePostgres1098(t, s)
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
			got := strings.Join(warnings.List(), "|")
			if !strings.Contains(got, "loading it failed") || strings.Contains(got, "a@example.com") || saved == "" {
				t.Errorf("warnings = %q, saved = %q", got, saved)
			}
		})
	}
}

// When the old databases cannot be put back, the restore fails.
func TestPostgresReloadThatCannotBeUndoneFailsTheRestore(t *testing.T) {
	t.Parallel()
	s := &pgServer1098{fail: "ALLOW_CONNECTIONS"}
	if _, _, _, err := restorePostgres1098(t, s); err == nil || !strings.Contains(err.Error(), "putting the restored databases back") {
		t.Fatalf("err = %v", err)
	}
}

// An old copy that cannot be dropped is named, and the restore still completes.
func TestPostgresReloadNamesALeftover(t *testing.T) {
	t.Parallel()
	s := &pgServer1098{fail: "DROP DATABASE"}
	warnings, _, _, err := restorePostgres1098(t, s)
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
