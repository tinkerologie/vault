// Package pbstest runs a Proxmox Backup Server in memory for tests.
//
// It speaks the same protocols as the real server: the REST calls that Vault
// uses, and the backup and reader sessions over an upgraded HTTP/2 connection.
// It checks what the real server checks, and answers refusals with the status
// and text that PBS 4.2.16 gave. It is not built on the PXAR library, so that a
// mistake in the library cannot hide in both ends.
//
// Like the real server, it lists a snapshot while its session runs, without the
// manifest, and refuses to remove it or to open it. One group takes one session
// at a time.
package pbstest

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Role is what a token may do on the datastore.
type Role int

const (
	NoAccess  Role = iota // every call is refused with HTTP 403
	Backup                // DatastoreBackup: back up and read its own groups
	PowerUser             // DatastorePowerUser: also remove its own snapshots
	// PowerReader is PowerUser with DatastoreReader: it also lists and reads the
	// groups of other logins, but changes only its own.
	PowerReader
)

// Server is a running fake with one datastore.
type Server struct {
	Host        string
	Port        int
	Fingerprint string // of the certificate, as PBS shows it
	Datastore   string
	TokenID     string // a PowerUser token
	TokenSecret string
	CACert      string // PEM of the certificate, which signs itself

	http *httptest.Server

	mu         sync.Mutex
	hook       func(http.ResponseWriter, *http.Request) bool
	tokens     map[string]token
	users      map[string]user
	tickets    map[string]ticket
	ticketLife time.Duration
	logins     map[string]int // tickets given, by "password" or "ticket"
	namespaces map[string]bool
	groups     map[groupKey]*group
	chunks     map[string][]byte // digest in hex to the stored blob
	uploads    int
	conns      map[net.Conn]*writer // nil for a reader
	loseFinish bool
}

type token struct {
	secret string
	role   Role
}

// user is a login with a password.
type user struct {
	password  string
	role      Role
	twoFactor bool
}

type ticket struct {
	user   string
	csrf   string
	issued time.Time
}

type groupKey struct{ ns, kind, id string }

type group struct {
	owner     string
	snapshots map[int64]*snapshot
}

type snapshot struct {
	files     map[string][]byte
	notes     string
	protected bool
}

// New starts a server that stops with the test.
func New(t testing.TB) *Server {
	t.Helper()
	s := &Server{
		Datastore:   "store",
		TokenID:     "vault@pbs!test",
		TokenSecret: "fake-secret/with%signs",
		tokens:      map[string]token{},
		users:       map[string]user{},
		tickets:     map[string]ticket{},
		ticketLife:  2 * time.Hour,
		logins:      map[string]int{},
		namespaces:  map[string]bool{"": true},
		groups:      map[groupKey]*group{},
		chunks:      map[string][]byte{},
		conns:       map[net.Conn]*writer{},
	}
	s.AddToken(s.TokenID, s.TokenSecret, PowerUser)
	s.http = httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	s.http.Config.ErrorLog = log.New(io.Discard, "", 0) // refused certificates
	s.http.StartTLS()
	addr := s.http.Listener.Addr().(*net.TCPAddr)
	s.Host, s.Port = addr.IP.String(), addr.Port
	sum := sha256.Sum256(s.http.Certificate().Raw)
	s.Fingerprint = strings.ReplaceAll(fmt.Sprintf("% x", sum[:]), " ", ":")
	s.CACert = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.http.Certificate().Raw}))
	t.Cleanup(func() {
		s.DropSessions()
		s.http.Close()
	})
	return s
}

// AddToken adds a login, or changes it.
func (s *Server) AddToken(id, secret string, role Role) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[id] = token{secret, role}
}

// AddUser adds a user with a password, or changes it. A user with twoFactor gets
// a ticket that only starts the second step.
func (s *Server) AddUser(id, password string, role Role, twoFactor bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.users[id] = user{password, role, twoFactor}
}

// SetTicketLife changes how long a ticket is valid, also for the ones that
// clients have. PBS gives them two hours.
func (s *Server) SetTicketLife(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ticketLife = d
}

// DropTickets ends every ticket, as a server does that gets a new key.
func (s *Server) DropTickets() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, t := range s.tickets {
		t.issued = time.Time{}
		s.tickets[id] = t
	}
}

// Logins counts the tickets given for a password, and the ones given for an
// older ticket.
func (s *Server) Logins() (password, renewed int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.logins["password"], s.logins["ticket"]
}

// AddNamespace creates a namespace.
func (s *Server) AddNamespace(ns string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.namespaces[ns] = true
}

// Protect sets the protection of a snapshot.
func (s *Server) Protect(ns, kind, id string, at int64, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.groups[groupKey{ns, kind, id}].snapshots[at].protected = on
}

// SetHook sees each request first, REST and session, and can answer it: it then
// returns true. It runs on several goroutines at once. nil removes it.
func (s *Server) SetHook(hook func(http.ResponseWriter, *http.Request) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hook = hook
}

// ChunkUploads counts the chunks that clients have sent since the start.
func (s *Server) ChunkUploads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.uploads
}

// Sessions counts the open backup and reader sessions.
func (s *Server) Sessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// Stored returns every byte that the server keeps: the files of all snapshots,
// the chunks and the notes. Compressed parts are unpacked.
func (s *Server) Stored() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all bytes.Buffer
	add := func(raw []byte) {
		all.Write(raw)
		if data, err := decodeBlob(raw); err == nil {
			all.Write(data)
		}
	}
	for _, g := range s.groups {
		for _, snap := range g.snapshots {
			all.WriteString(snap.notes)
			for name, raw := range snap.files {
				all.WriteString(name)
				add(raw)
			}
		}
	}
	for _, raw := range s.chunks {
		add(raw)
	}
	return all.Bytes()
}

// Rewrite changes what the server keeps, as an attacker on the server can.
// change gets the name of a snapshot file, or "chunk", and its stored blob.
func (s *Server) Rewrite(change func(file string, raw []byte) []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range s.groups {
		for _, snap := range g.snapshots {
			for name, raw := range snap.files {
				snap.files[name] = change(name, raw)
			}
		}
	}
	for digest, raw := range s.chunks {
		s.chunks[digest] = change("chunk", raw)
	}
}

// Copy puts the files of one snapshot of a group in the place of another one.
// The namespace is the root, and the backup type is host.
func (s *Server) Copy(id string, from, to int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.groups[groupKey{"", "host", id}]
	g.snapshots[to] = &snapshot{files: maps.Clone(g.snapshots[from].files)}
}

// Put stores a snapshot with the small files of blobs, as another client can,
// and an empty index for each archive. The manifest of PBS matches them.
func (s *Server) Put(login, ns, id string, at int64, archives []string, blobs map[string][]byte) {
	files := map[string][]byte{}
	var list []map[string]any
	add := func(name string, raw []byte, size int, sum [32]byte) {
		files[name] = raw
		list = append(list, map[string]any{"filename": name, "crypt-mode": "none", "size": size, "csum": hex.EncodeToString(sum[:])})
	}
	for name, content := range blobs {
		raw := plainBlob(content)
		add(name+".blob", raw, len(raw), sha256.Sum256(raw))
	}
	for _, name := range archives {
		for _, suffix := range []string{".mpxar.didx", ".ppxar.didx"} {
			add(name+suffix, append(slices.Clone(indexMagic), make([]byte, indexHeaderSize-len(indexMagic))...), 0, sha256.Sum256(nil))
		}
	}
	manifest, _ := json.Marshal(map[string]any{"backup-type": "host", "backup-id": id, "backup-time": at, "files": list, "unprotected": map[string]any{}})
	files[manifestName] = plainBlob(manifest)
	s.mu.Lock()
	defer s.mu.Unlock()
	key := groupKey{ns, "host", id}
	if s.groups[key] == nil {
		s.groups[key] = &group{owner: login, snapshots: map[int64]*snapshot{}}
	}
	s.groups[key].snapshots[at] = &snapshot{files: files}
}

// plainBlob stores a large content compressed, as every client does.
func plainBlob(content []byte) []byte {
	magic := plainMagic
	if len(content) > 1<<20 {
		enc, _ := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
		magic, content = compressedMagic, enc.EncodeAll(content, nil)
	}
	raw := append(slices.Clone(magic), 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(raw[8:], crc32.ChecksumIEEE(content))
	return append(raw, content...)
}

// DropSessions cuts every open session, as a network failure does.
func (s *Server) DropSessions() {
	s.mu.Lock()
	open := slices.Collect(maps.Keys(s.conns))
	s.mu.Unlock()
	for _, c := range open {
		_ = c.Close()
	}
}

// LoseFinish cuts the connection of the next commit after the snapshot is made,
// so the client gets no answer.
func (s *Server) LoseFinish() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loseFinish = true
}

// refusal is an answer with a status and a text.
type refusal struct {
	status int
	text   string
}

func (r *refusal) Error() string { return r.text }

func bad(format string, args ...any) error {
	return &refusal{http.StatusBadRequest, fmt.Sprintf(format, args...)}
}

func denied(what, path string) error {
	return &refusal{http.StatusForbidden, "permission check failed - missing " + what + " on " + path}
}

var errNotFound = bad("ENOENT: No such file or directory")

// reply sends raw bytes, or a value as {"data": value}, or a refusal.
func reply(w http.ResponseWriter, value any, err error) {
	if err != nil {
		refused := &refusal{http.StatusBadRequest, err.Error()}
		_ = errors.As(err, &refused)
		w.WriteHeader(refused.status)
		_, _ = io.WriteString(w, refused.text)
		return
	}
	if raw, ok := value.([]byte); ok {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(raw) // #nosec G705 -- a test server for Vault's client, not for browsers
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": value})
}

func (s *Server) hooked(w http.ResponseWriter, r *http.Request) bool {
	s.mu.Lock()
	hook := s.hook
	s.mu.Unlock()
	return hook != nil && hook(w, r)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if s.hooked(w, r) {
		return
	}
	if r.Method+" "+r.URL.Path == "POST /api2/json/access/ticket" {
		value, err := s.giveTicket(r)
		reply(w, value, err)
		return
	}
	login, role, err := s.login(r)
	if err != nil {
		reply(w, nil, err)
		return
	}
	q := r.URL.Query()
	switch path := strings.TrimPrefix(r.URL.Path, "/api2/json/"); path {
	case "backup", "reader":
		s.upgrade(w, r, path, login, role, q)
	default:
		store, call, _ := strings.Cut(strings.TrimPrefix(path, "admin/datastore/"), "/")
		value, err := s.rest(r, store, call, login, role, q)
		reply(w, value, err)
	}
}

func refusedLogin(text string) error { return &refusal{http.StatusUnauthorized, text} }

// giveTicket logs a user in with the password or with a ticket that is valid.
func (s *Server) giveTicket(r *http.Request) (any, error) {
	var in struct{ Username, Password string }
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		return nil, bad("invalid JSON")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	known, ok := s.users[in.Username]
	kind := "password"
	if old, renew := s.ticket(in.Password); renew && old.user == in.Username {
		kind = "ticket"
	} else if !ok || known.password != in.Password {
		return nil, refusedLogin("permission check failed.")
	}
	if known.twoFactor {
		return map[string]string{"username": in.Username, "CSRFPreventionToken": "invalid", "ticket": `PBS:!tfa!{"totp"%3Atrue}:6B346801::c2ln`}, nil
	}
	s.logins[kind]++
	serial := len(s.tickets)
	id := fmt.Sprintf("PBS:%s:%08X::c2ln+/%d==", in.Username, serial, serial)
	csrf := fmt.Sprintf("%08X:csrf/%d", serial, serial)
	s.tickets[id] = ticket{in.Username, csrf, time.Now()}
	return map[string]string{"username": in.Username, "CSRFPreventionToken": csrf, "ticket": id}, nil
}

// ticket returns a ticket that is still valid. The caller holds mu.
func (s *Server) ticket(id string) (ticket, bool) {
	t, ok := s.tickets[id]
	return t, ok && time.Since(t.issued) < s.ticketLife
}

func (s *Server) login(r *http.Request) (string, Role, error) {
	failed := refusedLogin("authentication failed")
	s.mu.Lock()
	defer s.mu.Unlock()
	if cookie, err := r.Cookie("PBSAuthCookie"); err == nil {
		id, err := url.PathUnescape(cookie.Value)
		t, ok := s.ticket(id)
		if err != nil || !ok || r.Method != http.MethodGet && r.Header.Get("CSRFPreventionToken") != t.csrf {
			return "", 0, failed
		}
		return t.user, s.users[t.user].role, nil
	}
	auth, ok := strings.CutPrefix(r.Header.Get("Authorization"), "PBSAPIToken ")
	if !ok {
		return "", 0, failed
	}
	id, encoded, _ := strings.Cut(auth, ":")
	secret, err := url.PathUnescape(encoded)
	known, ok := s.tokens[id]
	if err != nil || !ok || known.secret != secret {
		return "", 0, failed
	}
	return id, known.role, nil
}

// owns reports whether login may use a group. A user may also use the groups of
// its own tokens, but a token may not use the groups of its user.
func owns(login, owner string) bool {
	return login == owner || !strings.Contains(login, "!") && strings.HasPrefix(owner, login+"!")
}

func (s *Server) rest(r *http.Request, store, call, login string, role Role, q url.Values) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A token with rights on one datastore cannot learn which others exist.
	if role == NoAccess || store != s.Datastore {
		return nil, denied("Datastore.Audit|Datastore.Backup", "/datastore/"+store)
	}
	ns := q.Get("ns")
	switch r.Method + " " + call {
	case "GET status":
		return map[string]int{"total": 1000, "used": 400, "avail": 600}, nil
	case "GET groups", "GET snapshots":
		if !s.namespaces[ns] {
			return nil, errNotFound
		}
		return s.list(ns, login, role, call, q), nil
	case "GET files":
		_, snap, err := s.findToRead(login, role, q)
		if err != nil {
			return nil, err
		}
		return snap.listFiles(), nil
	case "GET download":
		_, snap, err := s.findToRead(login, role, q)
		if err != nil {
			return nil, err
		}
		raw := snap.files[q.Get("file-name")]
		if raw == nil {
			return nil, errNotFound
		}
		return raw, nil
	case "DELETE snapshots":
		if role != PowerUser && role != PowerReader {
			return nil, denied("Datastore.Modify|Datastore.Prune", "/datastore/"+store)
		}
		for _, b := range s.conns {
			if b != nil && b.key == keyFrom(q) && b.at == number(q, "backup-time") && !s.committed(b) {
				return nil, bad(`failed to delete snapshot - while destroying snapshot "x": unable to acquire snapshot lock "x"`)
			}
		}
		g, snap, err := s.find(login, q)
		if errors.Is(err, errNotFound) {
			return nil, bad(`failed to delete snapshot - removing backup snapshot "x" failed - No such file or directory (os error 2)`)
		}
		if err != nil {
			return nil, err
		}
		if snap.protected {
			return nil, bad("failed to delete snapshot - cannot remove protected snapshot")
		}
		delete(g.snapshots, number(q, "backup-time"))
		if len(g.snapshots) == 0 {
			delete(s.groups, keyFrom(q))
		}
		return nil, nil
	case "PUT notes":
		var in struct {
			NS    string `json:"ns"`
			Type  string `json:"backup-type"`
			ID    string `json:"backup-id"`
			Time  int64  `json:"backup-time"`
			Notes string `json:"notes"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			return nil, err
		}
		_, snap, err := s.find(login, url.Values{
			"ns": {in.NS}, "backup-type": {in.Type}, "backup-id": {in.ID}, "backup-time": {strconv.FormatInt(in.Time, 10)},
		})
		if errors.Is(err, errNotFound) {
			return nil, bad(`unable to update manifest blob - unable to load missing manifest '"x/index.json.blob"'`)
		}
		if err != nil {
			return nil, err
		}
		snap.notes = in.Notes
		return nil, nil
	}
	return nil, &refusal{http.StatusNotFound, "Path '" + r.URL.Path + "' not found."}
}

func number(q url.Values, key string) int64 {
	n, _ := strconv.ParseInt(q.Get(key), 10, 64)
	return n
}

func keyFrom(q url.Values) groupKey {
	return groupKey{q.Get("ns"), q.Get("backup-type"), q.Get("backup-id")}
}

// findToRead is find for a call that only reads.
func (s *Server) findToRead(login string, role Role, q url.Values) (*group, *snapshot, error) {
	if g := s.groups[keyFrom(q)]; g != nil && role == PowerReader {
		login = g.owner
	}
	return s.find(login, q)
}

// find returns a snapshot that login owns. The caller holds mu.
func (s *Server) find(login string, q url.Values) (*group, *snapshot, error) {
	g := s.groups[keyFrom(q)]
	if g == nil {
		return nil, nil, bad(`unable to read "/store/x/owner" - No such file or directory (os error 2)`)
	}
	if !owns(login, g.owner) {
		return nil, nil, bad("backup owner check failed (%s != %s)", login, g.owner)
	}
	snap := g.snapshots[number(q, "backup-time")]
	if snap == nil {
		return nil, nil, errNotFound
	}
	return g, snap, nil
}

// list leaves out groups of other owners without a word, as PBS does.
func (s *Server) list(ns, login string, role Role, call string, q url.Values) []map[string]any {
	rows := []map[string]any{}
	for key, g := range s.groups {
		if key.ns != ns || !owns(login, g.owner) && role != PowerReader ||
			q.Has("backup-id") && key.id != q.Get("backup-id") ||
			q.Has("backup-type") && key.kind != q.Get("backup-type") {
			continue
		}
		if call == "groups" {
			rows = append(rows, map[string]any{
				"backup-type": key.kind, "backup-id": key.id, "owner": g.owner, "backup-count": len(g.snapshots),
			})
			continue
		}
		for at, snap := range g.snapshots {
			size := 0
			for _, f := range snap.listFiles() {
				size += int(f["size"].(float64))
			}
			row := map[string]any{
				"backup-type": key.kind, "backup-id": key.id, "backup-time": at, "owner": g.owner,
				"protected": snap.protected, "size": size, "files": snap.listFiles(),
			}
			if snap.notes != "" {
				row["comment"], _, _ = strings.Cut(snap.notes, "\n")
			}
			rows = append(rows, row)
		}
	}
	for _, b := range s.conns {
		if call == "groups" || b == nil || b.key.ns != ns || b.login != login && role != PowerReader || s.committed(b) ||
			q.Has("backup-id") && b.key.id != q.Get("backup-id") ||
			q.Has("backup-type") && b.key.kind != q.Get("backup-type") {
			continue
		}
		rows = append(rows, map[string]any{
			"backup-type": b.key.kind, "backup-id": b.key.id, "backup-time": b.at, "owner": b.login,
			"protected": false, "size": 0, "files": []any{},
		})
	}
	return rows
}

// running reports whether an open backup session that match accepts writes to a
// group. The caller holds mu.
func (s *Server) running(key groupKey, match func(*writer) bool) bool {
	for _, b := range s.conns {
		if b != nil && b.key == key && !s.committed(b) && match(b) {
			return true
		}
	}
	return false
}

// committed reports whether a backup session made its snapshot. The caller holds mu.
func (s *Server) committed(b *writer) bool {
	g := s.groups[b.key]
	return g != nil && g.snapshots[b.at] != nil
}

// listFiles reads the manifest, which a commit has checked.
func (snap *snapshot) listFiles() []map[string]any {
	raw := snap.files[manifestName]
	data, _ := decodeBlob(raw)
	var manifest struct {
		Files []map[string]any `json:"files"`
	}
	_ = json.Unmarshal(data, &manifest)
	for _, f := range manifest.Files {
		delete(f, "csum")
	}
	return append(manifest.Files, map[string]any{"filename": manifestName, "crypt-mode": "none", "size": float64(len(raw))})
}

const manifestName = "index.json.blob"

// upgrade starts a session. The connection then speaks HTTP/2.
func (s *Server) upgrade(w http.ResponseWriter, r *http.Request, kind, login string, role Role, q url.Values) {
	handler, backup, err := s.startSession(kind, login, role, q)
	if err != nil {
		reply(w, nil, err)
		return
	}
	protocol := map[string]string{"backup": "proxmox-backup-protocol-v1", "reader": "proxmox-backup-reader-protocol-v1"}[kind]
	if r.Header.Get("Upgrade") != protocol {
		reply(w, nil, bad("invalid protocol name"))
		return
	}
	raw, buffered, err := w.(http.Hijacker).Hijack()
	if err != nil {
		reply(w, nil, err)
		return
	}
	_, _ = fmt.Fprintf(raw, "HTTP/1.1 101 Switching Protocols\r\nConnection: upgrade\r\nUpgrade: %s\r\n\r\n", protocol)
	conn := &sessionConn{Conn: raw, r: buffered, s: s}
	s.mu.Lock()
	s.conns[conn] = backup
	s.mu.Unlock()
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{Protocols: protocols, ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.hooked(w, r) {
			return
		}
		value, err := handler(r)
		s.mu.Lock()
		lose := s.loseFinish && err == nil && r.URL.Path == "/finish"
		s.loseFinish = s.loseFinish && !lose
		s.mu.Unlock()
		if lose {
			_ = conn.Close()
			return
		}
		reply(w, value, err)
	})}
	_ = server.Serve(&oneConn{conn: conn}) // returns at once; the session goes on
}

// sessionConn hides the TLS type from the HTTP/2 server, and replays what the
// HTTP/1.1 server read ahead.
type sessionConn struct {
	net.Conn
	r io.Reader
	s *Server
}

func (c *sessionConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func (c *sessionConn) Close() error {
	c.s.mu.Lock()
	delete(c.s.conns, c)
	c.s.mu.Unlock()
	return c.Conn.Close()
}

// oneConn is a listener that yields one connection.
type oneConn struct{ conn net.Conn }

func (l *oneConn) Accept() (net.Conn, error) {
	if l.conn == nil {
		return nil, io.EOF
	}
	c := l.conn
	l.conn = nil
	return c, nil
}
func (l *oneConn) Close() error   { return nil }
func (l *oneConn) Addr() net.Addr { return &net.TCPAddr{} }

func (s *Server) startSession(kind, login string, role Role, q url.Values) (func(*http.Request) (any, error), *writer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	store := q.Get("store")
	key, at := keyFrom(q), number(q, "backup-time")
	g := s.groups[key]
	if kind == "reader" {
		if role == NoAccess || store != s.Datastore {
			return nil, nil, bad("no permissions on /datastore/%s", store)
		}
		if g == nil && !s.running(key, func(*writer) bool { return true }) {
			return nil, nil, bad(`unable to read "/store/x/owner" - No such file or directory (os error 2)`)
		}
		if g == nil {
			g = &group{owner: login}
		}
		if !owns(login, g.owner) && role != PowerReader {
			return nil, nil, bad("backup owner check failed!")
		}
		snap := g.snapshots[at]
		if s.running(key, func(b *writer) bool { return b.at == at }) {
			return nil, nil, bad(`while reading snapshot "%s/%s/%d"`, key.kind, key.id, at)
		}
		if snap == nil {
			return nil, nil, bad(`snapshot "%s/%s/%d" does not exist.`, key.kind, key.id, at)
		}
		return (&reader{s: s, snap: snap, allowed: map[string]bool{}}).serve, nil, nil
	}
	if role == NoAccess || store != s.Datastore {
		return nil, nil, &refusal{http.StatusForbidden, "missing permissions 'Datastore.Backup' on '/datastore/" + store + "'"}
	}
	if !s.namespaces[key.ns] {
		return nil, nil, &refusal{http.StatusNotFound, "namespace not found"}
	}
	if s.running(key, func(*writer) bool { return true }) {
		return nil, nil, bad(`unable to acquire backup group lock "/run/x" while creating locked backup group "%s/%s"`, key.kind, key.id)
	}
	b := &writer{
		s: s, key: key, at: at, login: login,
		files: map[string][]byte{}, known: map[string]int64{}, open: map[int64]*index{},
	}
	if g != nil {
		if !owns(login, g.owner) {
			return nil, nil, bad("backup owner check failed (%s != %s)", login, g.owner)
		}
		if len(g.snapshots) > 0 {
			last := slices.Max(slices.Collect(maps.Keys(g.snapshots)))
			if at <= last {
				return nil, nil, bad("backup timestamp is older than last backup.")
			}
			b.previous = g.snapshots[last]
		}
	}
	return b.serve, b, nil
}

// writer is a backup session.
type writer struct {
	s        *Server
	key      groupKey
	at       int64
	login    string
	previous *snapshot

	mu       sync.Mutex
	files    map[string][]byte
	known    map[string]int64 // chunks this session may name, with their size
	open     map[int64]*index
	lastID   int64
	finished bool
}

type index struct {
	name    string
	size    int64
	entries bytes.Buffer
	count   int64
}

func (b *writer) serve(r *http.Request) (any, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished {
		return nil, bad("backup already marked as finished.")
	}
	q := r.URL.Query()
	switch r.Method + " " + r.URL.Path {
	case "GET /previous":
		return b.sendPrevious(q.Get("archive-name"))
	case "POST /dynamic_index":
		name := q.Get("archive-name")
		if b.files[name] != nil {
			return nil, bad("backup already contains %s", name)
		}
		b.lastID++
		b.open[b.lastID] = &index{name: name}
		return b.lastID, nil
	case "POST /dynamic_chunk":
		return nil, b.addChunk(q, body)
	case "PUT /dynamic_index":
		return nil, b.appendIndex(body)
	case "POST /dynamic_close":
		return nil, b.closeIndex(q)
	case "POST /blob":
		if _, err := decodeBlob(body); err != nil || number(q, "encoded-size") != int64(len(body)) {
			return nil, bad("invalid blob")
		}
		if q.Get("file-name") == manifestName && encrypted(body) {
			return nil, bad("invalid blob") // PBS has to read it
		}
		b.files[q.Get("file-name")] = body
		return nil, nil
	case "POST /finish":
		return nil, b.finish()
	}
	return nil, &refusal{http.StatusNotFound, "Path '" + r.URL.Path + "' not found."}
}

func (b *writer) sendPrevious(name string) (any, error) {
	if b.previous == nil {
		return nil, bad("no valid previous backup")
	}
	raw := b.previous.files[name]
	if raw == nil {
		return nil, errNotFound
	}
	var start int64
	for end, digest := range indexEntries(raw) {
		b.known[digest] = end - start
		start = end
	}
	return raw, nil
}

func (b *writer) addChunk(q url.Values, body []byte) error {
	if b.open[number(q, "wid")] == nil {
		return bad("dynamic writer '%s' not registered", q.Get("wid"))
	}
	data, err := decodeBlob(body)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	digest := q.Get("digest")
	// PBS cannot check the digest and the size of an encrypted chunk either.
	if !encrypted(body) && (hex.EncodeToString(sum[:]) != digest || number(q, "size") != int64(len(data))) ||
		number(q, "encoded-size") != int64(len(body)) || len(digest) != 2*sha256.Size || number(q, "size") < 1 {
		return bad("chunk does not match its description")
	}
	b.known[digest] = number(q, "size")
	b.s.mu.Lock()
	defer b.s.mu.Unlock()
	b.s.chunks[digest] = body
	b.s.uploads++
	return nil
}

func (b *writer) appendIndex(body []byte) error {
	var in struct {
		WID     int64    `json:"wid"`
		Digests []string `json:"digest-list"`
		Offsets []int64  `json:"offset-list"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return err
	}
	idx := b.open[in.WID]
	if idx == nil || len(in.Digests) != len(in.Offsets) {
		return bad("dynamic writer '%d' not registered", in.WID)
	}
	for i, digest := range in.Digests {
		size, ok := b.known[digest]
		if !ok {
			return bad("no such chunk %s", digest)
		}
		if in.Offsets[i] != idx.size {
			return bad("dynamic writer '%s' append chunk failed - got strange chunk offset (%d != %d)", idx.name, idx.size, in.Offsets[i])
		}
		idx.size += size
		idx.count++
		raw, _ := hex.DecodeString(digest)
		_ = binary.Write(&idx.entries, binary.LittleEndian, uint64(idx.size))
		idx.entries.Write(raw)
	}
	return nil
}

func (b *writer) closeIndex(q url.Values) error {
	id := number(q, "wid")
	idx := b.open[id]
	if idx == nil {
		return bad("dynamic writer '%d' not registered", id)
	}
	if number(q, "chunk-count") < 1 || number(q, "size") < 1 {
		return bad("parameter verification failed: - 'chunk-count': value must have a minimum value of 1")
	}
	sum := sha256.Sum256(idx.entries.Bytes())
	if number(q, "chunk-count") != idx.count || number(q, "size") != idx.size || q.Get("csum") != hex.EncodeToString(sum[:]) {
		return bad("dynamic writer '%s' close failed - unexpected chunk count, size or checksum", idx.name)
	}
	delete(b.open, id)
	head := make([]byte, indexHeaderSize)
	copy(head, indexMagic)
	copy(head[32:], sum[:])
	b.files[idx.name] = append(head, idx.entries.Bytes()...)
	return nil
}

func (b *writer) finish() error {
	if len(b.open) > 0 {
		return bad("found open index writer - unable to finish backup")
	}
	if b.files[manifestName] == nil {
		return bad("backup does not contain a manifest")
	}
	b.finished = true
	b.s.mu.Lock()
	defer b.s.mu.Unlock()
	g := b.s.groups[b.key]
	if g == nil {
		g = &group{owner: b.login, snapshots: map[int64]*snapshot{}}
		b.s.groups[b.key] = g
	}
	g.snapshots[b.at] = &snapshot{files: b.files}
	return nil
}

// reader is a session that reads one snapshot.
type reader struct {
	s    *Server
	snap *snapshot

	mu      sync.Mutex
	allowed map[string]bool // chunks of the indexes that were downloaded
}

func (d *reader) serve(r *http.Request) (any, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	q := r.URL.Query()
	switch r.Method + " " + r.URL.Path {
	case "GET /download":
		name := q.Get("file-name")
		raw := d.snap.files[name]
		if raw == nil {
			return nil, errNotFound
		}
		if strings.HasSuffix(name, ".didx") {
			for _, digest := range indexEntries(raw) {
				d.allowed[digest] = true
			}
		}
		return raw, nil
	case "GET /chunk":
		digest := q.Get("digest")
		if !d.allowed[digest] {
			return nil, bad("download chunk %s not allowed", digest)
		}
		d.s.mu.Lock()
		defer d.s.mu.Unlock()
		return d.s.chunks[digest], nil
	}
	return nil, &refusal{http.StatusNotFound, "Path '" + r.URL.Path + "' not found."}
}

const indexHeaderSize = 4096

var (
	indexMagic      = []byte{28, 145, 78, 165, 25, 186, 179, 205}
	plainMagic      = []byte{66, 171, 56, 7, 190, 131, 112, 161}
	compressedMagic = []byte{49, 185, 88, 66, 111, 182, 163, 127}

	encryptedMagic           = []byte{123, 103, 133, 190, 34, 45, 76, 240}
	encryptedCompressedMagic = []byte{230, 89, 27, 191, 11, 191, 216, 11}
)

// indexEntries yields the end offset and the digest of each chunk.
func indexEntries(raw []byte) func(func(int64, string) bool) {
	return func(yield func(int64, string) bool) {
		for entry := range slices.Chunk(raw[min(len(raw), indexHeaderSize):], 40) {
			if !yield(int64(binary.LittleEndian.Uint64(entry)), hex.EncodeToString(entry[8:])) {
				return
			}
		}
	}
}

func encrypted(raw []byte) bool {
	return bytes.HasPrefix(raw, encryptedMagic) || bytes.HasPrefix(raw, encryptedCompressedMagic)
}

// decodeBlob returns nil for an encrypted blob, after the checks that PBS makes.
func decodeBlob(raw []byte) ([]byte, error) {
	if encrypted(raw) {
		if len(raw) < 44 || crc32.ChecksumIEEE(raw[44:]) != binary.LittleEndian.Uint32(raw[8:]) {
			return nil, bad("blob crc check failed")
		}
		return nil, nil
	}
	if len(raw) < 12 || crc32.ChecksumIEEE(raw[12:]) != binary.LittleEndian.Uint32(raw[8:]) {
		return nil, bad("blob crc check failed")
	}
	switch {
	case bytes.HasPrefix(raw, plainMagic):
		return raw[12:], nil
	case bytes.HasPrefix(raw, compressedMagic):
		dec, err := zstd.NewReader(nil)
		if err != nil {
			return nil, err
		}
		defer dec.Close()
		return dec.DecodeAll(raw[12:], nil)
	}
	return nil, bad("unknown blob type")
}
