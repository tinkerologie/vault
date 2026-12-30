package pbs_test

import (
	"errors"
	"io"
	"io/fs"
	"testing"

	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
)

// Look reads the small files of a snapshot, but no archive, without a reader
// session, also with a password login whose ticket just ended.
func TestLook(t *testing.T) {
	srv := pbstest.New(t)
	srv.Put("vault@pbs", "", "tower-job-1", 1000, []string{"docs"}, map[string][]byte{"note": []byte("hello")})
	srv.AddUser("vault@pbs", "pw", pbstest.PowerUser, false)
	c, err := pbs.New(pbs.Config{Host: srv.Host, Port: srv.Port, Datastore: srv.Datastore, Fingerprint: srv.Fingerprint, Username: "vault@pbs", Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ref := pbs.Ref{Group: pbs.Group{Type: "host", ID: "tower-job-1"}, Time: 1000}
	if _, err := c.ListSnapshots(t.Context(), ref.Group); err != nil {
		t.Fatal(err)
	}
	srv.DropTickets()
	s, err := c.Look(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if raw, err := s.ReadBlob(t.Context(), "note", 1<<20); err != nil || string(raw) != "hello" {
		t.Errorf("blob = %q, %v", raw, err)
	}
	if _, err := s.ReadBlob(t.Context(), "other", 1<<20); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a blob that is not there: %v", err)
	}
	archive, err := s.OpenArchive(t.Context(), "docs")
	if err == nil {
		err = archive.Walk(t.Context(), func(pbs.Entry, io.Reader) error { return nil })
	}
	if err == nil {
		t.Error("an archive was read without a reader session")
	}
	for what, wrong := range map[string]pbs.Ref{"no name": {}, "gone": {Group: ref.Group, Time: 1001}} {
		if _, err := c.Look(t.Context(), wrong); err == nil || what == "gone" && !errors.Is(err, pbs.ErrSnapshotMissing) {
			t.Errorf("%s: %v", what, err)
		}
	}
}

func TestParseName(t *testing.T) {
	want := pbs.Ref{Group: pbs.Group{Namespace: "a/b", Type: "host", ID: "x-job-1"}, Time: 1000}
	if got, err := pbs.ParseName("a/b", want.Name()); err != nil || got != want {
		t.Errorf("got %v, %v", got, err)
	}
	for _, name := range []string{"", "host/x", "host/x/now", "host/../1970-01-01T00:16:40Z", "disk/x/1970-01-01T00:16:40Z", "host/x/1970-01-01T01:16:40+01:00", "host/x/1960-01-01T00:00:00Z"} {
		if ref, err := pbs.ParseName("", name); err == nil {
			t.Errorf("%q = %v", name, ref)
		}
	}
}
