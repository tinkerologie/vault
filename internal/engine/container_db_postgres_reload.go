package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"regexp"
	"slices"
	"strings"
	"time"
)

// PostgreSQL reload (#1098).
//
// A pg_dumpall script only adds. Loaded over the databases that the volume
// restore brought back, it stores every row of a table without a unique key a
// second time. So the databases that the dump holds are set aside under another
// name, the dump is loaded into empty ones and stops at the first error, and only
// then are the old ones dropped. When the load fails they get their name back.

// pgRollbackTimeout bounds putting the databases back, also after a cancel, and
// pgRollbackPoll is the wait between attempts: a load that runs the server out of
// memory or disk makes it restart, and it refuses connections until it recovered.
var (
	pgRollbackTimeout = 3 * time.Minute
	pgRollbackPoll    = 2 * time.Second
)

// pgAppName marks the reload's own connections.
const pgAppName = "vault-reload"

// The comments that end a pg_dumpall script and each pg_dump part of it.
const (
	pgClusterDumpEnd = "-- PostgreSQL database cluster dump complete"
	pgDatabaseEnd    = "-- PostgreSQL database dump complete"
)

// pgQuotedValue is a value that PostgreSQL quotes at the end of an error, as in
// invalid input syntax for type integer: "abc".
var pgQuotedValue = regexp.MustCompile(`: ".*`)

// reloadUndoneError is a reload that failed and left the databases as the volume
// restore wrote them.
type reloadUndoneError struct{ err error }

func (e *reloadUndoneError) Error() string { return e.err.Error() }
func (e *reloadUndoneError) Unwrap() error { return e.err }

// pgReload is one reload into a restored PostgreSQL server.
type pgReload struct {
	h           *ContainerHandler
	containerID string
	itemName    string
	creds       dbCredentials
	aside       []pgAside
	before      []string // every database, before the reload changed anything
	closed      []string // those of them that refused connections
	roles       []string // every role, before the load
	started     bool     // the load has started
}

// pgAside is a database that was set aside, or is about to be.
type pgAside struct{ name, old string }

type pgScriptOpener func() (io.Reader, func(), error)

// reloadPostgres loads the pg_dumpall script that open returns.
func (h *ContainerHandler) reloadPostgres(ctx context.Context, containerID, itemName string, creds dbCredentials, open pgScriptOpener) error {
	p := &pgReload{h: h, containerID: containerID, itemName: itemName, creds: creds}
	if err := p.load(ctx, open); err != nil {
		// Without row values: the error goes to logs and warnings.
		err = errors.New(pgQuotedValue.ReplaceAllString(summarizeDrillError(err.Error()), ""))
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), pgRollbackTimeout)
		defer cancel()
		if undoErr := p.putBack(undo, open); undoErr != nil {
			var kept []string
			for _, d := range p.aside {
				kept = append(kept, fmt.Sprintf("%s as %s", d.name, d.old))
			}
			return errors.Join(err, fmt.Errorf("putting the restored databases back failed (kept in the server: %s): %w", strings.Join(kept, ", "), undoErr))
		}
		return &reloadUndoneError{err}
	}
	for _, d := range p.aside {
		if err := p.drop(ctx, d.old); err != nil {
			log.Printf("engine: %s: WARNING could not drop %s: %v", itemName, d.old, err)
			RestoreWarningsFrom(ctx).Add(fmt.Sprintf("The database %s in %s is a leftover of the restore that Vault could not delete. You can drop it.", d.old, itemName))
		}
	}
	return nil
}

func (p *pgReload) load(ctx context.Context, open pgScriptOpener) error {
	var err error
	if p.before, err = p.names(ctx, "SELECT datname FROM pg_database"); err != nil {
		return fmt.Errorf("listing the databases: %w", err)
	}
	if p.closed, err = p.names(ctx, "SELECT datname FROM pg_database WHERE NOT datallowconn"); err != nil {
		return fmt.Errorf("listing the closed databases: %w", err)
	}
	if p.roles, err = p.names(ctx, "SELECT rolname FROM pg_roles"); err != nil {
		return fmt.Errorf("listing the roles: %w", err)
	}
	tablespaces, err := p.names(ctx, "SELECT spcname FROM pg_tablespace")
	if err != nil {
		return fmt.Errorf("listing the tablespaces: %w", err)
	}
	// template1 cannot be set aside. When it has content, that content stays.
	template, err := p.names(ctx, "SELECT 'used' WHERE EXISTS (SELECT FROM pg_class WHERE oid >= 16384) OR EXISTS (SELECT FROM pg_proc WHERE oid >= 16384)"+
		" OR EXISTS (SELECT FROM pg_type WHERE oid >= 16384) OR EXISTS (SELECT FROM pg_namespace WHERE oid >= 16384)")
	if err != nil {
		return fmt.Errorf("checking template1: %w", err)
	}

	dumped, complete, err := pgDumpHolds(open, "CREATE DATABASE ", p.before)
	if err != nil {
		return fmt.Errorf("reading the dump: %w", err)
	}
	if !complete {
		return errors.New("the dump is cut off: its end marker is missing")
	}
	for _, name := range dumped {
		if err := p.setAside(ctx, name); err != nil {
			return fmt.Errorf("setting the database %s aside: %w", name, err)
		}
	}
	// The script connects to this one and does not create it.
	if slices.Contains(dumped, "postgres") {
		if err := p.exec(ctx, "CREATE DATABASE postgres TEMPLATE template0"); err != nil {
			return fmt.Errorf("creating the database postgres: %w", err)
		}
	}

	script, done, err := open()
	if err != nil {
		return err
	}
	defer done()
	filter := newPGReloadFilter(script, p.roles, tablespaces)
	filter.dropTemplate1 = len(template) > 0
	cmd, env := restoreCommand(DatabasePostgres, p.creds)
	p.started = true
	return p.h.execInContainer(ctx, p.containerID, cmd, append(env, "PGAPPNAME="+pgAppName), filter, io.Discard)
}

// setAside renames a database, after it has ended every connection to it.
func (p *pgReload) setAside(ctx context.Context, name string) error {
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	d := pgAside{name: name, old: "vault_before_reload_" + hex.EncodeToString(rnd[:])}
	p.aside = append(p.aside, d)
	if err := p.close(ctx, name); err != nil {
		return err
	}
	return p.exec(ctx, "ALTER DATABASE "+pgQuoteIdent(name)+" RENAME TO "+d.old)
}

// putBack undoes the reload, and tries again until ctx ends.
func (p *pgReload) putBack(ctx context.Context, open pgScriptOpener) error {
	for {
		err := p.tryPutBack(ctx, open)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pgRollbackPoll):
		}
	}
}

// tryPutBack goes by the databases that exist, not by which statements reported
// success: one can take effect although its connection was lost.
func (p *pgReload) tryPutBack(ctx context.Context, open pgScriptOpener) error {
	if len(p.aside) == 0 && !p.started {
		return nil // nothing was changed
	}
	// A cancelled load can still run in the container.
	if err := p.exec(ctx, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = "+pgQuoteLiteral(pgAppName)); err != nil {
		return err
	}
	now, err := p.names(ctx, "SELECT datname FROM pg_database")
	if err != nil {
		return err
	}
	for _, d := range p.aside {
		if slices.Contains(now, d.old) {
			if err := p.drop(ctx, d.name); err != nil {
				return err
			}
			if err := p.exec(ctx, "ALTER DATABASE "+d.old+" RENAME TO "+pgQuoteIdent(d.name)); err != nil {
				return err
			}
		}
		if slices.Contains(p.closed, d.name) {
			continue
		}
		if err := p.exec(ctx, "ALTER DATABASE "+pgQuoteIdent(d.name)+" WITH ALLOW_CONNECTIONS true"); err != nil {
			return err
		}
	}
	// Databases that only the dump has are there in part.
	added := slices.DeleteFunc(now, func(name string) bool {
		return slices.Contains(p.before, name) || slices.ContainsFunc(p.aside, func(d pgAside) bool { return d.old == name })
	})
	if added, err = p.onlyInDump(open, "CREATE DATABASE ", added); err != nil {
		return err
	}
	for _, name := range added {
		if err := p.drop(ctx, name); err != nil {
			return err
		}
	}
	// So are its roles, which own nothing now.
	if added, err = p.names(ctx, "SELECT rolname FROM pg_roles"); err != nil {
		return err
	}
	added = slices.DeleteFunc(added, func(name string) bool { return slices.Contains(p.roles, name) })
	if added, err = p.onlyInDump(open, "CREATE ROLE ", added); err != nil {
		return err
	}
	for _, name := range added {
		if err := p.exec(ctx, "DROP ROLE "+pgQuoteIdent(name)); err != nil {
			return err
		}
	}
	return nil
}

// onlyInDump returns the names that the dump creates, so that nothing somebody
// else added in the meantime is dropped.
func (p *pgReload) onlyInDump(open pgScriptOpener, create string, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	held, _, err := pgDumpHolds(open, create, names)
	return held, err
}

// close refuses new connections to a database and ends the open ones.
func (p *pgReload) close(ctx context.Context, name string) error {
	if err := p.exec(ctx, "ALTER DATABASE "+pgQuoteIdent(name)+" WITH ALLOW_CONNECTIONS false"); err != nil {
		return err
	}
	return p.exec(ctx, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = "+pgQuoteLiteral(name))
}

// drop removes a database if it exists.
func (p *pgReload) drop(ctx context.Context, name string) error {
	found, err := p.names(ctx, "SELECT datname FROM pg_database WHERE datname = "+pgQuoteLiteral(name))
	if err != nil || len(found) == 0 {
		return err
	}
	// PostgreSQL does not drop a template.
	if err := p.exec(ctx, "ALTER DATABASE "+pgQuoteIdent(name)+" WITH IS_TEMPLATE false"); err != nil {
		return err
	}
	if err := p.close(ctx, name); err != nil {
		return err
	}
	return p.exec(ctx, "DROP DATABASE "+pgQuoteIdent(name))
}

func (p *pgReload) exec(ctx context.Context, sql string) error {
	_, err := p.query(ctx, sql)
	return err
}

func (p *pgReload) names(ctx context.Context, sql string) ([]string, error) {
	out, err := p.query(ctx, sql)
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(out, func(r rune) bool { return r == 0 }), nil
}

// query runs one statement in template1, which the reload never sets aside.
func (p *pgReload) query(ctx context.Context, sql string) (string, error) {
	var env []string
	if p.creds.Password != "" {
		env = append(env, "PGPASSWORD="+p.creds.Password)
	}
	var out strings.Builder
	err := p.h.execInContainer(ctx, p.containerID, []string{"psql", "-X", "-q", "-At", "-0", "-v", "ON_ERROR_STOP=1",
		"-U", p.creds.User, "-d", "template1", "-c", sql}, env, nil, &out)
	return out.String(), err
}

func pgQuoteIdent(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

// pgQuoteLiteral quotes a string whatever standard_conforming_strings says.
func pgQuoteLiteral(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `'`, `''`)
	return `E'` + s + `'`
}

// pgDumpHolds returns which of the names a pg_dumpall script creates with the
// given statement, and whether the script has its end. It fills the database
// postgres without creating it.
func pgDumpHolds(open pgScriptOpener, create string, names []string) (held []string, complete bool, err error) {
	script, done, err := open()
	if err != nil {
		return nil, false, err
	}
	defer done()
	starts := map[string]string{}
	if create == "CREATE DATABASE " {
		starts["\\connect postgres"] = "postgres"
	}
	for _, name := range names {
		for _, form := range pgIdentForms(name) {
			starts[create+form] = name
		}
	}
	found := map[string]bool{}
	f := newPGReloadFilter(script, nil, nil)
	f.statement = func(line string) {
		complete = complete || line == pgClusterDumpEnd
		for start, name := range starts {
			if rest, ok := strings.CutPrefix(line, start); ok && (rest == "" || rest[0] == ' ' || rest[0] == ';') {
				found[name] = true
			}
		}
	}
	if _, err := io.Copy(io.Discard, f); err != nil {
		return nil, false, err
	}
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !found[name] }), complete, nil
}
