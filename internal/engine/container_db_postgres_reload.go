package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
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

// pgRollbackTimeout bounds putting the databases back, also after a cancel.
const pgRollbackTimeout = 5 * time.Minute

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
}

// pgAside is a database that was set aside, or is about to be.
type pgAside struct {
	name, old string
	renamed   bool
}

// reloadPostgres loads the pg_dumpall script that open returns.
func (h *ContainerHandler) reloadPostgres(ctx context.Context, containerID, itemName string, creds dbCredentials, open func() (io.Reader, func(), error)) error {
	p := &pgReload{h: h, containerID: containerID, itemName: itemName, creds: creds}
	if err := p.load(ctx, open); err != nil {
		undo, cancel := context.WithTimeout(context.WithoutCancel(ctx), pgRollbackTimeout)
		defer cancel()
		if undoErr := p.putBack(undo); undoErr != nil {
			return errors.Join(err, fmt.Errorf("putting the restored databases back: %w", undoErr))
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

func (p *pgReload) load(ctx context.Context, open func() (io.Reader, func(), error)) error {
	databases, err := p.names(ctx, "SELECT datname FROM pg_database WHERE datallowconn AND datname NOT IN ('template0', 'template1')")
	if err != nil {
		return fmt.Errorf("listing the databases: %w", err)
	}
	roles, err := p.names(ctx, "SELECT rolname FROM pg_roles")
	if err != nil {
		return fmt.Errorf("listing the roles: %w", err)
	}
	tablespaces, err := p.names(ctx, "SELECT spcname FROM pg_tablespace")
	if err != nil {
		return fmt.Errorf("listing the tablespaces: %w", err)
	}

	script, done, err := open()
	if err != nil {
		return err
	}
	dumped, err := pgDumpedDatabases(script, databases)
	done()
	if err != nil {
		return fmt.Errorf("reading the dump: %w", err)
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

	script, done, err = open()
	if err != nil {
		return err
	}
	defer done()
	cmd, env := restoreCommand(DatabasePostgres, p.creds)
	return p.h.execInContainer(ctx, p.containerID, cmd, env, newPGReloadFilter(script, roles, tablespaces), io.Discard)
}

// setAside renames a database, after it has ended every connection to it.
func (p *pgReload) setAside(ctx context.Context, name string) error {
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	p.aside = append(p.aside, pgAside{name: name, old: "vault_before_reload_" + hex.EncodeToString(rnd[:])})
	d := &p.aside[len(p.aside)-1]
	if err := p.close(ctx, name); err != nil {
		return err
	}
	if err := p.exec(ctx, "ALTER DATABASE "+pgQuoteIdent(name)+" RENAME TO "+d.old); err != nil {
		return err
	}
	d.renamed = true
	return nil
}

// putBack undoes setAside. It tries every database and reports every failure.
func (p *pgReload) putBack(ctx context.Context) error {
	var errs []error
	for _, d := range p.aside {
		if d.renamed {
			if err := p.drop(ctx, d.name); err != nil {
				errs = append(errs, err)
				continue
			}
			if err := p.exec(ctx, "ALTER DATABASE "+d.old+" RENAME TO "+pgQuoteIdent(d.name)); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if err := p.exec(ctx, "ALTER DATABASE "+pgQuoteIdent(d.name)+" WITH ALLOW_CONNECTIONS true"); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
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

// pgDumpedDatabases returns which of the databases a pg_dumpall script holds.
func pgDumpedDatabases(script io.Reader, databases []string) ([]string, error) {
	starts := map[string]string{"\\connect postgres": "postgres"}
	for _, name := range databases {
		if name == "postgres" {
			continue
		}
		for _, form := range pgIdentForms(name) {
			starts["CREATE DATABASE "+form] = name
		}
	}
	found := map[string]bool{}
	f := newPGReloadFilter(script, nil, nil)
	f.statement = func(line string) {
		for start, name := range starts {
			if rest, ok := strings.CutPrefix(line, start); ok && (rest == "" || rest[0] == ' ' || rest[0] == ';') {
				found[name] = true
			}
		}
	}
	if _, err := io.Copy(io.Discard, f); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(databases), func(name string) bool { return !found[name] }), nil
}
