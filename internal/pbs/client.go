// Package pbs is Vault's client for Proxmox Backup Server (ADR 0023). It is
// the only package that knows the PBS protocols and the PXAR archive format.
//
// A [Client] holds one server, datastore and login. Its methods are short REST
// calls. [Client.StartBackup] opens a [Backup], the session that writes one
// snapshot, and [Client.OpenSnapshot] opens a [Snapshot], the session that
// reads one.
//
// Refused requests return errors that match the causes in errors.go. No error
// or printed value contains the token secret or the password.
package pbs

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/bounded"
)

// DefaultPort is the port PBS listens on.
const DefaultPort = 8007

// restTimeout bounds one REST call, from the connection to the last byte.
const restTimeout = 2 * time.Minute

// Config names a server, a datastore and a login.
type Config struct {
	Host string
	Port int // 0 means DefaultPort
	// Datastore is the PBS datastore. A namespace is part of a Group instead,
	// because one Destination can read snapshots from several namespaces.
	Datastore string
	// The login is an API token, such as "vault@pbs!unraid", or a user with its
	// realm, such as "vault@pbs".
	TokenID     string
	TokenSecret string `json:"-"`
	Username    string
	Password    string `json:"-"`
	// At most one of the next three replaces the check of the server
	// certificate by the system's certificate authorities.
	//
	// Fingerprint is the SHA-256 fingerprint of the only accepted certificate.
	Fingerprint string
	// CACert is the PEM of the only accepted authorities. The certificate must
	// also be for Host.
	CACert string
	// SkipVerify accepts every certificate. Whoever controls the network can
	// then read the login and the backups.
	SkipVerify bool
	// Keyfile is the content of a PBS keyfile. With it, every new snapshot is
	// encrypted and signed, and encrypted ones can be read. Empty means none.
	Keyfile string `json:"-"`
	// KeyPassphrase opens a keyfile that is protected by one.
	KeyPassphrase string `json:"-"`
	// Limiter, when not nil, paces the data of all sessions of the client.
	Limiter Limiter
}

// Limiter paces transfers. It is shared by requests that run at the same time.
type Limiter interface {
	// Rate is the fixed limit in bytes per second, or 0 without one.
	Rate() float64
	// WaitN returns when n more bytes may move, or with the error of ctx.
	WaitN(ctx context.Context, n int, upload bool) error
}

// String leaves out the secret.
func (c Config) String() string {
	return fmt.Sprintf("%s on %s:%d as %s", c.Datastore, c.Host, cmp.Or(c.Port, DefaultPort), cmp.Or(c.TokenID, c.Username))
}

// GoString leaves out the secret.
func (c Config) GoString() string { return "pbs.Config{" + c.String() + "}" }

// Client talks to one datastore with one login. It is safe for concurrent use.
type Client struct {
	addr      string // host:port
	datastore string
	tls       *tls.Config
	rest      *http.Client
	// login is the only place that knows the kind of login. It is a function so
	// that printing a Client cannot show the secret.
	login    func() login
	limiter  Limiter
	customCA bool
	// key opens the keyfile. It returns nil when there is none.
	key func() (*key, error)
}

var (
	safeID = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	// A name from a directory service can hold an @ itself.
	userName  = regexp.MustCompile(`^[^\s:/![:cntrl:]]+@[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	tokenName = regexp.MustCompile(`^[^\s:/!@[:cntrl:]]+@[A-Za-z0-9_][A-Za-z0-9._-]*![A-Za-z0-9_][A-Za-z0-9._-]*$`)
	hostName  = regexp.MustCompile(`^[A-Za-z0-9._:%-]+$`)
)

// New checks cfg and returns a client. It does not connect, and does not open
// the keyfile: KeyFingerprint does that, and so does the start of a session.
func New(cfg Config) (*Client, error) {
	host := strings.TrimSuffix(strings.TrimPrefix(cfg.Host, "["), "]")
	port := cmp.Or(cfg.Port, DefaultPort)
	switch {
	case !hostName.MatchString(host):
		return nil, errors.New("the host must be a host name or an IP address")
	case port < 1 || port > 65535:
		return nil, fmt.Errorf("port %d is out of range", port)
	case !safeID.MatchString(cfg.Datastore):
		return nil, errors.New("the datastore name is not valid")
	case cfg.TokenID != "" && cfg.Username != "":
		return nil, errors.New("use an API token or a user with a password, not both")
	case cfg.Username != "" && !userName.MatchString(cfg.Username):
		return nil, errors.New("the user name must have its realm, such as user@pbs")
	case cfg.Username != "" && cfg.Password == "":
		return nil, errors.New("the password is required")
	case cfg.Username == "" && !tokenName.MatchString(cfg.TokenID):
		return nil, errors.New("the API token name must look like user@realm!token")
	case cfg.Username == "" && cfg.TokenSecret == "":
		return nil, errors.New("the API token secret is required")
	}
	tlsConfig, err := newTLSConfig(host, cfg)
	if err != nil {
		return nil, err
	}
	openKey, err := keyOpener(cfg.Keyfile, cfg.KeyPassphrase)
	if err != nil {
		return nil, err
	}
	c := &Client{
		addr:      net.JoinHostPort(host, strconv.Itoa(port)),
		datastore: cfg.Datastore,
		tls:       tlsConfig,
		rest: &http.Client{
			Timeout:   restTimeout,
			Transport: &http.Transport{TLSClientConfig: tlsConfig.Clone(), IdleConnTimeout: time.Minute, MaxIdleConnsPerHost: 16},
			// A redirect could carry the login to another server.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		limiter:  cfg.Limiter,
		customCA: cfg.CACert != "",
		key:      openKey,
	}
	var l login = tokenLogin("PBSAPIToken " + cfg.TokenID + ":" + url.PathEscape(cfg.TokenSecret))
	if cfg.Username != "" {
		l = newTicketLogin(cfg.Username, cfg.Password, c.requestTicket)
	}
	c.login = func() login { return l }
	return c, nil
}

// Close drops idle connections. Open sessions are not affected.
func (c *Client) Close() { c.rest.CloseIdleConnections() }

// call makes one REST request below the datastore. in, when not nil, is sent
// as JSON. out, when not nil, receives the "data" field of the answer.
func (c *Client) call(ctx context.Context, method, path string, query url.Values, in, out any, missing error) error {
	target := c.target(path, query)
	return c.authorized(ctx, func(auth http.Header) error {
		return c.send(ctx, method, target, auth, in, out, missing)
	})
}

// target is the address of a call below the datastore.
func (c *Client) target(path string, query url.Values) string {
	target := "admin/datastore/" + c.datastore + "/" + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	return target
}

// send makes one REST request with the headers of a login.
func (c *Client) send(ctx context.Context, method, target string, auth http.Header, in, out any, missing error) error {
	resp, err := c.open(ctx, method, target, auth, in, missing)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	envelope := struct {
		Data any `json:"data"`
	}{out}
	if err := bounded.DecodeJSON(resp.Body, bounded.ManifestBytes, &envelope); err != nil {
		return fmt.Errorf("reading the answer of Proxmox Backup Server: %w", err)
	}
	return nil
}

// open is send for a caller that reads the answer, which PBS has accepted.
func (c *Client) open(ctx context.Context, method, target string, auth http.Header, in any, missing error) (*http.Response, error) {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, fmt.Errorf("encoding the request: %w", err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+c.addr+"/api2/json/"+target, body)
	if err != nil {
		return nil, fmt.Errorf("building the request: %w", err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	maps.Copy(req.Header, auth)
	resp, err := c.rest.Do(req)
	if err != nil {
		return nil, c.connectionError(err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, serverError(resp, missing)
	}
	return resp, nil
}

// Status is the space of the datastore in bytes. All fields are zero when the
// token has rights on a namespace only: PBS then hides the numbers.
type Status struct {
	Total uint64 `json:"total"`
	Used  uint64 `json:"used"`
	Avail uint64 `json:"avail"`
}

// Status reports the space of the datastore.
func (c *Client) Status(ctx context.Context) (Status, error) {
	var s Status
	err := c.call(ctx, http.MethodGet, "status", nil, nil, &s, ErrDatastoreMissing)
	return s, err
}

// CheckNamespace reports whether the namespace exists and the token may use
// it. The empty namespace is the root.
//
// It lists the groups, because the namespace call of PBS also answers for a
// namespace that does not exist.
func (c *Client) CheckNamespace(ctx context.Context, namespace string) error {
	g := Group{Namespace: namespace}
	if err := g.checkNamespace(); err != nil {
		return err
	}
	return c.call(ctx, http.MethodGet, "groups", g.namespaceQuery(), nil, nil, ErrNamespaceMissing)
}

// Group names a PBS Backup Group.
type Group struct {
	Namespace string // empty means the root namespace
	Type      string // "host", "vm" or "ct"; empty means "host"
	ID        string
}

var errGroup = errors.New("the backup group name is not valid")

func (g Group) checkNamespace() error { return CheckNamespaceName(g.Namespace) }

// CheckNamespaceName reports whether namespace could be the name of one. It
// does not ask the server. The empty namespace is the root.
func CheckNamespaceName(namespace string) error {
	if namespace == "" {
		return nil
	}
	parts := strings.Split(namespace, "/")
	if len(parts) > 7 {
		return errors.New("a namespace can have at most 7 levels")
	}
	for _, p := range parts {
		if !safeID.MatchString(p) {
			return errors.New("the namespace is not valid")
		}
	}
	return nil
}

func (g Group) check() error {
	switch g.Type {
	case "", "host", "vm", "ct":
	default:
		return errGroup
	}
	if !safeID.MatchString(g.ID) {
		return errGroup
	}
	return g.checkNamespace()
}

func (g Group) namespaceQuery() url.Values {
	q := url.Values{}
	if g.Namespace != "" {
		q.Set("ns", g.Namespace)
	}
	return q
}

// Ref names one snapshot.
type Ref struct {
	Group
	Time int64 // Unix seconds, the snapshot's name in PBS
}

// String is the name PBS shows, with the namespace in front.
func (r Ref) String() string {
	name := cmp.Or(r.Type, "host") + "/" + r.ID + "/" + time.Unix(r.Time, 0).UTC().Format(time.RFC3339)
	if r.Namespace != "" {
		return r.Namespace + ":" + name
	}
	return name
}

func (r Ref) query() url.Values {
	q := r.namespaceQuery()
	q.Set("backup-type", cmp.Or(r.Type, "host"))
	q.Set("backup-id", r.ID)
	q.Set("backup-time", strconv.FormatInt(r.Time, 10))
	return q
}

// SnapshotInfo describes a snapshot in a listing.
type SnapshotInfo struct {
	Ref       Ref
	Size      int64  // before deduplication
	Owner     string // the user or token that created the group
	Notes     string // first line only
	Protected bool
	Files     []File
}

// Finished reports whether the snapshot is complete. PBS already lists a
// snapshot while its backup runs. The manifest is written last.
func (s SnapshotInfo) Finished() bool {
	return slices.ContainsFunc(s.Files, func(f File) bool { return f.Name == manifestName })
}

// File is one file of a snapshot.
type File struct {
	Name      string `json:"filename"`
	Size      int64  `json:"size"`
	CryptMode string `json:"crypt-mode"` // "none", "sign-only", "encrypt" or empty
}

// ListSnapshots lists the snapshots of a namespace. With g.ID set, it lists one
// group.
//
// An empty list is no proof that nothing is there. PBS answers HTTP 200 and an
// empty list when a token has rights on the datastore but the groups belong to
// another login. Only a token without any right gets [ErrPermission].
func (c *Client) ListSnapshots(ctx context.Context, g Group) ([]SnapshotInfo, error) {
	if err := g.checkNamespace(); err != nil {
		return nil, err
	}
	q := g.namespaceQuery()
	if g.ID != "" {
		if err := g.check(); err != nil {
			return nil, err
		}
		q.Set("backup-type", cmp.Or(g.Type, "host"))
		q.Set("backup-id", g.ID)
	}
	var rows []struct {
		Type      string `json:"backup-type"`
		ID        string `json:"backup-id"`
		Time      int64  `json:"backup-time"`
		Size      int64  `json:"size"`
		Owner     string `json:"owner"`
		Comment   string `json:"comment"`
		Protected bool   `json:"protected"`
		Files     []File `json:"files"`
	}
	if err := c.call(ctx, http.MethodGet, "snapshots", q, nil, &rows, ErrNamespaceMissing); err != nil {
		return nil, err
	}
	list := make([]SnapshotInfo, len(rows))
	for i, r := range rows {
		list[i] = SnapshotInfo{
			Ref:  Ref{Group: Group{Namespace: g.Namespace, Type: r.Type, ID: r.ID}, Time: r.Time},
			Size: r.Size, Owner: r.Owner, Notes: r.Comment, Protected: r.Protected, Files: r.Files,
		}
	}
	return list, nil
}

// Files lists the files of one snapshot.
func (c *Client) Files(ctx context.Context, ref Ref) ([]File, error) {
	if err := ref.check(); err != nil {
		return nil, err
	}
	var files []File
	err := c.call(ctx, http.MethodGet, "files", ref.query(), nil, &files, ErrSnapshotMissing)
	return files, err
}

// Forget removes one snapshot. It never removes a group: PBS keeps an empty one.
func (c *Client) Forget(ctx context.Context, ref Ref) error {
	if err := ref.check(); err != nil {
		return err
	}
	return c.call(ctx, http.MethodDelete, "snapshots", ref.query(), nil, nil, ErrSnapshotMissing)
}

// SetNotes replaces the notes of one snapshot.
func (c *Client) SetNotes(ctx context.Context, ref Ref, notes string) error {
	if err := ref.check(); err != nil {
		return err
	}
	in := map[string]any{"backup-type": cmp.Or(ref.Type, "host"), "backup-id": ref.ID, "backup-time": ref.Time, "notes": notes}
	if ref.Namespace != "" {
		in["ns"] = ref.Namespace
	}
	return c.call(ctx, http.MethodPut, "notes", nil, in, nil, ErrSnapshotMissing)
}
