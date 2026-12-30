package pbs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/bounded"
)

// Look opens a snapshot to read its small files only, for a caller that looks
// at many snapshots. It uses REST calls, because PBS writes a task log for each
// reader session. The checks are those of OpenSnapshot. Archives can be listed
// but not opened.
func (c *Client) Look(ctx context.Context, ref Ref) (*Snapshot, error) {
	if err := ref.check(); err != nil {
		return nil, err
	}
	key, err := c.key()
	if err != nil {
		return nil, err
	}
	s := &Snapshot{conn: &restSource{c: c, ref: ref}}
	if err := s.loadManifest(ctx, ref, key); err != nil {
		return nil, fmt.Errorf("reading the PBS manifest: %w", err)
	}
	return s, nil
}

// restSource downloads the files of one snapshot over REST.
type restSource struct {
	c   *Client
	ref Ref
}

func (r *restSource) close() {}

func (r *restSource) get(ctx context.Context, path string, query url.Values, limit int64, missing error) ([]byte, error) {
	if path != "download" {
		return nil, errors.New("the contents of an archive need a reader session")
	}
	q := r.ref.query()
	q.Set("file-name", query.Get("file-name"))
	if q.Get("file-name") == manifestName {
		missing = ErrSnapshotMissing // every snapshot has this file
	}
	var raw []byte
	err := r.c.authorized(ctx, func(auth http.Header) error {
		resp, err := r.c.open(ctx, http.MethodGet, r.c.target(path, q), auth, nil, missing)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if raw, err = bounded.ReadAll(resp.Body, limit); err != nil {
			return fmt.Errorf("downloading from Proxmox Backup Server: %w", err)
		}
		return nil
	})
	return raw, err
}

// Name is the name of the snapshot inside its namespace, as PBS shows it.
func (r Ref) Name() string {
	r.Namespace = ""
	return r.String()
}

// ParseName reads what [Ref.Name] returns.
func ParseName(namespace, name string) (Ref, error) {
	bad := errors.New("the snapshot name is not valid")
	parts := strings.Split(name, "/")
	if len(parts) != 3 {
		return Ref{}, bad
	}
	at, err := time.Parse(time.RFC3339, parts[2])
	if err != nil || at.Unix() <= 0 {
		return Ref{}, bad
	}
	ref := Ref{Group: Group{Namespace: namespace, Type: parts[0], ID: parts[1]}, Time: at.Unix()}
	if err := ref.check(); err != nil || ref.Name() != name {
		return Ref{}, bad
	}
	return ref, nil
}
