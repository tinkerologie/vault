package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"github.com/tinkerologie/vault/internal/safepath"
	"golang.org/x/crypto/ssh"
)

type SFTPConfig struct {
	Host           string `json:"host"`
	Port           int    `json:"port"`
	User           string `json:"user"`
	Password       string `json:"password"`
	KeyFile        string `json:"key_file"`
	BasePath       string `json:"base_path"`
	Path           string `json:"path"`             // Deprecated alias for BasePath; kept for backward compatibility.
	HostKey        string `json:"host_key"`         // SHA-256 fingerprint of host public key (OpenSSH base64 or hex)
	KnownHostsFile string `json:"known_hosts_file"` // Path to OpenSSH known_hosts file
}

// sftpPoolSize is the maximum number of concurrent SSH+SFTP connections
// the pool holds open per adapter instance.
const sftpPoolSize = 4

// Bound the request window. pkg/sftp defaults to 32 KiB packets without a packet-size option.
const sftpWriteConcurrency = 64

const sftpWriteBatchBytes = sftpWriteConcurrency * 32768

func sftpClientOptions() []sftp.ClientOption {
	return []sftp.ClientOption{
		sftp.UseConcurrentWrites(true),
		sftp.MaxConcurrentRequestsPerFile(sftpWriteConcurrency),
	}
}

// sftpConnection holds both halves of a live SSH+SFTP session so both are
// closed together when the connection is discarded from the pool. The
// existing connect() path leaked the *ssh.Client because callers only closed
// the *sftp.Client; this struct fixes that.
type sftpConnection struct {
	ssh     *ssh.Client
	sftp    *sftp.Client
	netConn net.Conn
}

// Close closes the SFTP session and the underlying SSH transport.
func (c *sftpConnection) Close() error {
	sErr := c.sftp.Close()
	if c.ssh != nil {
		_ = c.ssh.Close()
	}
	return sErr
}

type SFTPAdapter struct {
	config  SFTPConfig
	pool    *sftpPool
	hostKey ssh.HostKeyCallback
}

func NewSFTPAdapter(config SFTPConfig) (*SFTPAdapter, error) {
	if strings.TrimSpace(config.Host) == "" {
		return nil, errors.New("sftp: host is required")
	}
	if strings.TrimSpace(config.User) == "" {
		return nil, errors.New("sftp: user is required")
	}
	if config.Port == 0 {
		config.Port = 22
	}
	// Backward compatibility: accept "path" as alias for "base_path".
	if config.BasePath == "" && config.Path != "" {
		config.BasePath = config.Path
	}
	// The base is a server path: keep it '/'-separated so the containment
	// check sends the server the same base JoinRemote joins under, even when
	// Vault runs on Windows (a no-op elsewhere).
	config.BasePath = filepath.ToSlash(config.BasePath)
	hostKey, err := newHostKeyCallback(config)
	if err != nil {
		return nil, err
	}
	a := &SFTPAdapter{config: config, hostKey: hostKey}
	a.pool = newSFTPPoolContext(sftpPoolSize, func(ctx context.Context) (sftpConn, error) {
		return a.dialConnectionContext(ctx)
	})
	return a, nil
}

// Close drains the connection pool, closing every pooled ssh+sftp pair and
// unblocking any operation waiting to borrow a connection. Idempotent.
func (s *SFTPAdapter) Close() error {
	s.pool.closeAll()
	return nil
}

// validateKeyFilePath sanitises an admin-configured SSH private-key path before
// it is read from disk. It rejects path-traversal (".." components) both before
// and after normalisation and returns the cleaned absolute path. The double
// element-wise ".." check (not a substring check, so names like "id..rsa" are
// allowed) is the same sanitiser barrier used by validateSnapshotPath and is
// recognised by CodeQL's go/path-injection query.
func validateKeyFilePath(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("key file path must not be empty")
	}
	if slices.Contains(strings.Split(filepath.ToSlash(path), "/"), "..") {
		return "", fmt.Errorf("path traversal not allowed in key file path")
	}
	absPath, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("resolve key file path: %w", err)
	}
	if slices.Contains(strings.Split(filepath.ToSlash(absPath), "/"), "..") {
		return "", fmt.Errorf("path traversal not allowed in key file path")
	}
	return absPath, nil
}

// dialConnection opens a fresh SSH transport and SFTP session, returning a
// combined sftpConnection that owns both. Both halves are closed together when
// the connection is discarded from the pool, preventing the ssh.Client TCP
// leak that occurred when callers only closed the *sftp.Client.
func (s *SFTPAdapter) dialConnectionContext(ctx context.Context) (*sftpConnection, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var authMethods []ssh.AuthMethod
	if s.config.Password != "" {
		authMethods = append(authMethods, ssh.Password(s.config.Password))
	}
	if s.config.KeyFile != "" {
		keyPath, err := validateKeyFilePath(s.config.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("invalid key file path: %w", err)
		}
		key, err := os.ReadFile(keyPath) // #nosec G304 — keyPath validated by validateKeyFilePath (no traversal; CodeQL sanitiser barrier)
		if err != nil {
			return nil, fmt.Errorf("read key file: %w", err)
		}
		signer, err := ssh.ParsePrivateKey(key)
		if err != nil {
			return nil, fmt.Errorf("parse key: %w", err)
		}
		authMethods = append(authMethods, ssh.PublicKeys(signer))
	}

	sshConfig := &ssh.ClientConfig{
		User:            s.config.User,
		Auth:            authMethods,
		HostKeyCallback: s.hostKey,
	}

	addr := net.JoinHostPort(s.config.Host, fmt.Sprintf("%d", s.config.Port))
	return dialSFTPContext(ctx, addr, sshConfig, sftpConnectTimeout)
}

// sftpConnectTimeout bounds connection setup: TCP connect, SSH handshake and
// the SFTP version exchange. Without it, a server that accepts and then says
// nothing holds a socket and goroutine for good: a timed-out caller cannot
// reach a connection still being set up, so each health sweep would leak
// another one.
const sftpConnectTimeout = 60 * time.Second

// dialSFTPContext opens the SSH and SFTP sessions under one deadline and honors
// ctx cancellation during TCP dial and handshake, which ssh.Dial and
// sftp.NewClient do not have. The deadline is lifted before the long-lived
// connection is used.
func dialSFTPContext(ctx context.Context, addr string, config *ssh.ClientConfig, timeout time.Duration) (*sftpConnection, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dialTimeout := 30 * time.Second
	if timeout > 0 && timeout < dialTimeout {
		dialTimeout = timeout
	}
	conn, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("ssh dial: %w", err)
	}
	// A failure here means the socket is closed, which the handshake reports.
	_ = conn.SetDeadline(time.Now().Add(timeout))
	var stopCancel func() bool
	if ctx.Done() != nil {
		stopCancel = context.AfterFunc(ctx, func() {
			_ = conn.Close()
		})
	}
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, config)
	if err != nil {
		if stopCancel != nil {
			stopCancel()
		}
		_ = conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("ssh dial: %w", ctxErr)
		}
		return nil, fmt.Errorf("ssh dial: %w", err)
	}
	sshConn := ssh.NewClient(c, chans, reqs)
	sftpClient, err := sftp.NewClient(sshConn, sftpClientOptions()...)
	if err != nil {
		if stopCancel != nil {
			stopCancel()
		}
		_ = sshConn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("sftp client: %w", ctxErr)
		}
		return nil, fmt.Errorf("sftp client: %w", err)
	}
	if stopCancel != nil && !stopCancel() {
		_ = sftpClient.Close()
		_ = sshConn.Close()
		return nil, fmt.Errorf("sftp client: %w", ctx.Err())
	}
	_ = conn.SetDeadline(time.Time{})
	return &sftpConnection{ssh: sshConn, sftp: sftpClient, netConn: conn}, nil
}

func (s *SFTPAdapter) fullPath(path string, allowRoot bool) (string, error) {
	// Remote paths are POSIX; JoinRemote keeps them '/'-separated even when
	// Vault runs on Windows (issue #313).
	fullPath, err := safepath.JoinRemote(s.config.BasePath, path, allowRoot)
	if err != nil {
		return "", fmt.Errorf("invalid path %q: %w", path, err)
	}
	return fullPath, nil
}

// remoteDir and remoteJoin are path.Dir / path.Join for server paths. They
// exist because several adapter methods take a parameter named path, which
// shadows the package there.
func remoteDir(p string) string { return path.Dir(p) }

func remoteJoin(prefix, name string) string { return path.Join(filepath.ToSlash(prefix), name) }

// verifyRemoteNoSymlinkEscape resolves fullPath on the server (RealPath) and
// rejects the operation when it lands outside the resolved base — a symlink
// planted under the destination root must not redirect operations elsewhere
// on the remote host. JoinUnderBase is lexical only. The check is
// best-effort defence in depth: SFTP has no atomic resolve-beneath
// primitive, so a server-side swap between this check and the operation is
// not preventable at this layer — a chrooted or permission-confined SFTP
// account remains the hard boundary.
func verifyRemoteNoSymlinkEscape(client *sftp.Client, basePath, fullPath string) error {
	resolvedBase, err := client.RealPath(basePath)
	if err != nil {
		// Some servers restrict REALPATH; the containment check cannot run.
		// Proceed (a hard failure would brick the whole destination) but
		// leave an operator-visible trace that the protection is inactive.
		log.Printf("storage/sftp: cannot resolve base %q for symlink containment (server may restrict REALPATH): %v", basePath, err)
		return nil
	}
	p := fullPath
	for {
		resolved, rerr := client.RealPath(p)
		if rerr == nil {
			if !pathWithinBase(resolved, resolvedBase) {
				return fmt.Errorf("path %q resolves outside the destination root via symlink", fullPath)
			}
			return nil
		}
		parent := path.Dir(p)
		if parent == p {
			return nil // nothing of the path exists yet — a fresh write
		}
		p = parent
	}
}

// pathWithinBase reports whether resolved is base itself or beneath it,
// handling a base of "/" (everything absolute is beneath the root) and
// trailing separators.
func pathWithinBase(resolved, base string) bool {
	base = strings.TrimSuffix(base, "/")
	if base == "" { // base was "/"
		return strings.HasPrefix(resolved, "/")
	}
	return resolved == base || strings.HasPrefix(resolved, base+"/")
}

func (s *SFTPAdapter) Write(path string, reader io.Reader) (retErr error) {
	conn, err := s.pool.get()
	if err != nil {
		return err
	}
	defer func() { s.pool.put(conn, retErr) }()
	client := conn.(*sftpConnection).sftp

	full, err := s.fullPath(path, false)
	if err != nil {
		return err
	}
	if err := verifyRemoteNoSymlinkEscape(client, s.config.BasePath, full); err != nil {
		return err
	}
	if err := client.MkdirAll(remoteDir(full)); err != nil {
		return fmt.Errorf("mkdir: %w", err)
	}

	// Uploads only write. Some SFTP gateways reject writes on read/write handles.
	f, err := client.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}

	if err := writeSFTPStream(f, reader); err != nil {
		_ = f.Close()
		_ = client.Remove(full)
		return fmt.Errorf("write: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = client.Remove(full)
		return fmt.Errorf("close: %w", err)
	}
	return nil
}

// writeSFTPStream fills one bounded source batch before issuing its pipelined
// writes. pkg/sftp otherwise reads ahead while replies are pending: a blocked
// source Read can then prevent it from returning a remote WRITE error. Drain
// each batch before reading again, without taking ownership of the source or
// relying on an arbitrary io.Reader being cancellable. This adds one 2 MiB
// source buffer per upload while retaining 64 concurrent 32 KiB requests.
func writeSFTPStream(file *sftp.File, reader io.Reader) error {
	buffer := make([]byte, sftpWriteBatchBytes)
	for {
		// Preserve the source error itself. io.ReadFull would turn an
		// ordinary short EOF into ErrUnexpectedEOF, making it impossible to
		// distinguish a final batch from a truncated HTTP response body.
		n := 0
		var readErr error
		for n < len(buffer) && readErr == nil {
			var count int
			count, readErr = reader.Read(buffer[n:])
			n += count
		}
		if n > 0 {
			// A bounded bytes.Reader cannot stall behind a pending write error.
			// Errors can leave holes or extra length; Write closes and removes
			// the partial file after all requests in this batch have drained.
			if _, err := file.ReadFromWithConcurrency(bytes.NewReader(buffer[:n]), sftpWriteConcurrency); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func (s *SFTPAdapter) WriteFrom(path string, open func() (io.ReadCloser, error)) error {
	return streamWriteFrom(s, path, open)
}

// Read opens path for reading. The returned ReadCloser's lifetime extends past
// this function's return (the caller streams from it), so we cannot use a
// simple defer-put pattern here. Instead the connection is returned to the pool
// when the caller closes the ReadCloser. A nil op-error is passed on close
// because a successful read-to-EOF is not a reason to discard the connection.
func (s *SFTPAdapter) Read(path string) (io.ReadCloser, error) {
	return s.ReadContext(context.Background(), path)
}

// bindNetConnDeadline binds sc.netConn's deadline to ctx for a synchronous SFTP
// operation. The returned unbind func clears the deadline on clean completion
// or propagates ctx.Err() into *opErr when ctx ended during the call.
func bindNetConnDeadline(ctx context.Context, sc *sftpConnection, opErr *error) func() {
	if sc.netConn == nil || ctx.Done() == nil {
		return func() {}
	}
	stop := context.AfterFunc(ctx, func() {
		_ = sc.netConn.SetDeadline(time.Now())
	})
	return func() {
		if stop() && *opErr == nil {
			_ = sc.netConn.SetDeadline(time.Time{})
		} else if *opErr == nil && ctx.Err() != nil {
			*opErr = ctx.Err()
		}
	}
}

func (s *SFTPAdapter) ReadContext(ctx context.Context, path string) (io.ReadCloser, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, err := s.pool.getContext(ctx)
	if err != nil {
		return nil, err
	}
	sc := conn.(*sftpConnection)
	client := sc.sftp
	fullPath, err := s.fullPath(path, false)
	if err != nil {
		s.pool.put(conn, err)
		return nil, err
	}
	var openErr error
	unbind := bindNetConnDeadline(ctx, sc, &openErr)
	var f *sftp.File
	if err := verifyRemoteNoSymlinkEscape(client, s.config.BasePath, fullPath); err != nil {
		openErr = err
	} else {
		f, openErr = client.Open(fullPath)
	}
	unbind()
	if openErr != nil {
		if f != nil {
			_ = f.Close()
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			s.pool.put(conn, ctxErr)
			return nil, ctxErr
		}
		s.pool.put(conn, openErr)
		return nil, openErr
	}
	rc := &sftpReadCloser{file: f, pool: s.pool, conn: conn, ctx: ctx}
	if ctx.Done() != nil {
		rc.mu.Lock()
		rc.stopCancel = context.AfterFunc(ctx, func() {
			_ = rc.Close()
		})
		rc.mu.Unlock()
	}
	return rc, nil
}

// sftpReadCloser wraps an open remote file and returns the pooled connection
// when the caller closes the reader. Using the pool field (rather than storing
// the *sftp.Client directly) lets the close correctly signal op-success so the
// connection is reused.
type sftpReadCloser struct {
	file       *sftp.File
	pool       *sftpPool
	conn       sftpConn
	ctx        context.Context
	mu         sync.Mutex
	stopCancel func() bool
	closeOnce  sync.Once
	closeErr   error
}

func (r *sftpReadCloser) Read(p []byte) (int, error) {
	if r.ctx != nil {
		if err := r.ctx.Err(); err != nil {
			_ = r.Close()
			return 0, err
		}
	}
	n, err := r.file.Read(p)
	if err != nil && r.ctx != nil {
		if ctxErr := r.ctx.Err(); ctxErr != nil {
			_ = r.Close()
			return n, ctxErr
		}
	}
	return n, err
}

func (r *sftpReadCloser) Close() error {
	r.mu.Lock()
	stop := r.stopCancel
	r.stopCancel = nil
	r.mu.Unlock()
	if stop != nil {
		stop()
	}
	r.closeOnce.Do(func() {
		var ctxErr error
		if r.ctx != nil {
			ctxErr = r.ctx.Err()
		}
		if ctxErr != nil {
			if sc, ok := r.conn.(*sftpConnection); ok && sc.netConn != nil {
				_ = sc.netConn.SetDeadline(time.Now())
			}
		}
		r.closeErr = r.file.Close()
		putErr := r.closeErr
		if putErr == nil {
			putErr = ctxErr
		}
		// Return the connection to the pool. We treat a file-close error or
		// cancelled context as a connection-level error to be safe (the remote
		// state is uncertain or the socket deadline was tripped).
		r.pool.put(r.conn, putErr)
	})
	return r.closeErr
}

// ReadRange opens a length-limited slice of path starting at offset. Like
// Read, the returned ReadCloser's lifetime extends past this function's return,
// so the pool connection is returned only when the caller closes the reader.
func (s *SFTPAdapter) ReadRange(p string, offset, length int64) (io.ReadCloser, error) {
	if offset < 0 || length < 0 {
		return nil, fmt.Errorf("invalid range offset=%d, length=%d", offset, length)
	}
	conn, err := s.pool.get()
	if err != nil {
		return nil, err
	}
	client := conn.(*sftpConnection).sftp
	fullPath, err := s.fullPath(p, false)
	if err != nil {
		s.pool.put(conn, err)
		return nil, err
	}
	if err := verifyRemoteNoSymlinkEscape(client, s.config.BasePath, fullPath); err != nil {
		s.pool.put(conn, nil)
		return nil, err
	}
	info, err := client.Stat(fullPath)
	if err != nil {
		s.pool.put(conn, err)
		return nil, err
	}
	if offset >= info.Size() {
		s.pool.put(conn, nil) // not an op error — caller asked for out-of-range
		return nil, fmt.Errorf("offset %d at or past EOF (size=%d)", offset, info.Size())
	}
	f, err := client.Open(fullPath)
	if err != nil {
		s.pool.put(conn, err)
		return nil, err
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		_ = f.Close()
		s.pool.put(conn, err)
		return nil, err
	}
	rc := &sftpReadCloser{file: f, pool: s.pool, conn: conn}
	return &rangeReader{Reader: io.LimitReader(rc, length), closer: rc}, nil
}

func (s *SFTPAdapter) Delete(path string) (retErr error) {
	conn, err := s.pool.get()
	if err != nil {
		return err
	}
	defer func() { s.pool.put(conn, retErr) }()
	client := conn.(*sftpConnection).sftp
	fullPath, err := s.fullPath(path, false)
	if err != nil {
		return err
	}
	if err := verifyRemoteNoSymlinkEscape(client, s.config.BasePath, fullPath); err != nil {
		return err
	}
	return wrapSFTPDeleteError(client.Remove(fullPath), fullPath)
}

// wrapSFTPDeleteError marks a delete of a path that is already gone with
// fs.ErrNotExist, so cleanup can treat it as done (#603). Other errors are
// returned unchanged.
func wrapSFTPDeleteError(err error, fullPath string) error {
	if isSFTPNotFound(err) {
		return fmt.Errorf("sftp: delete %s: %w: %w", fullPath, fs.ErrNotExist, err)
	}
	return err
}

func isSFTPNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err) || errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
		return true
	}
	if statusErr, ok := errors.AsType[*sftp.StatusError](err); ok {
		return statusErr.FxCode() == sftp.ErrSSHFxNoSuchFile || statusErr.Code == 2 // 2 is SSH_FX_NO_SUCH_FILE
	}
	return false
}

func wrapSFTPListError(err error, fullPath string) error {
	if err == nil {
		return nil
	}
	if isSFTPNotFound(err) {
		return fmt.Errorf("sftp: list %s: %w: %w", fullPath, fs.ErrNotExist, err)
	}
	return fmt.Errorf("sftp: list %s: %w", fullPath, err)
}

func (s *SFTPAdapter) List(prefix string) ([]FileInfo, error) {
	return s.ListContext(context.Background(), prefix)
}

func (s *SFTPAdapter) ListContext(ctx context.Context, prefix string) ([]FileInfo, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := s.readDir(ctx, prefix, true)
	if err != nil {
		return nil, err
	}

	var files []FileInfo
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		files = append(files, FileInfo{
			Path:    remoteJoin(prefix, e.Name()),
			Size:    e.Size(),
			ModTime: e.ModTime(),
			IsDir:   e.IsDir(),
		})
	}
	return files, nil
}

func (s *SFTPAdapter) readDir(ctx context.Context, prefix string, allowRoot bool) (_ []os.FileInfo, retErr error) {
	conn, err := s.pool.getContext(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { s.pool.put(conn, retErr) }()
	sc := conn.(*sftpConnection)
	client := sc.sftp

	fullPath, err := s.fullPath(prefix, allowRoot)
	if err != nil {
		return nil, err
	}
	defer bindNetConnDeadline(ctx, sc, &retErr)()
	if err := verifyRemoteNoSymlinkEscape(client, s.config.BasePath, fullPath); err != nil {
		return nil, err
	}
	entries, err := client.ReadDirContext(ctx, fullPath)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil {
		return nil, wrapSFTPListError(err, fullPath)
	}
	return entries, nil
}

func (s *SFTPAdapter) Stat(path string) (FileInfo, error) {
	return s.statContext(context.Background(), path)
}

// statContext is Stat bounded by ctx: the connection is dialled under ctx and,
// if ctx ends mid-call, its socket deadline unblocks the call, which then
// discards (closes) the connection instead of returning it to the pool.
func (s *SFTPAdapter) statContext(ctx context.Context, path string) (_ FileInfo, retErr error) {
	conn, err := s.pool.getContext(ctx)
	if err != nil {
		return FileInfo{}, err
	}
	defer func() { s.pool.put(conn, retErr) }()
	sc := conn.(*sftpConnection)
	client := sc.sftp

	fullPath, err := s.fullPath(path, false)
	if err != nil {
		return FileInfo{}, err
	}
	defer bindNetConnDeadline(ctx, sc, &retErr)()
	if err := verifyRemoteNoSymlinkEscape(client, s.config.BasePath, fullPath); err != nil {
		return FileInfo{}, contextOr(ctx, err)
	}
	info, err := client.Stat(fullPath)
	if err != nil {
		return FileInfo{}, contextOr(ctx, err)
	}
	return FileInfo{
		Path:    path,
		Size:    info.Size(),
		ModTime: info.ModTime(),
		IsDir:   info.IsDir(),
	}, nil
}

// contextOr reports ctx's error in place of err once ctx has ended, so a call
// unblocked by a cancelled or expired context says why it stopped.
func contextOr(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

func (s *SFTPAdapter) TestConnection() (retErr error) {
	conn, err := s.pool.get()
	if err != nil {
		return err
	}
	defer func() { s.pool.put(conn, retErr) }()
	client := conn.(*sftpConnection).sftp

	_, err = client.ReadDir(s.config.BasePath)
	return err
}

// GetCapacity issues an SFTP statvfs@openssh.com call. Servers that
// don't advertise the extension (some Cisco / SonicWall / hardened
// SSH deployments) return an error; we surface that as a zero-Total
// Capacity with Source="sftp-statvfs" rather than failing the whole
// probe — capacity is informational, not a liveness signal.
//
// Context cancellation is checked before dialling so a cancelled
// caller (e.g. a 60s scheduler probe that has timed out) does not
// pay for the SSH handshake. pkg/sftp's StatVFS does not take a
// context; the deadline lives at the dial layer.
func (s *SFTPAdapter) GetCapacity(ctx context.Context) (_ Capacity, retErr error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return Capacity{}, err
	}
	conn, err := s.pool.getContext(ctx)
	if err != nil {
		return Capacity{}, fmt.Errorf("sftp: dial: %w", err)
	}
	var discardConn bool
	defer func() {
		putErr := retErr
		if putErr == nil && discardConn {
			putErr = ctx.Err()
			if putErr == nil {
				putErr = context.Canceled
			}
		}
		s.pool.put(conn, putErr)
	}()
	sc := conn.(*sftpConnection)
	client := sc.sftp
	if sc.netConn != nil && ctx.Done() != nil {
		stop := context.AfterFunc(ctx, func() {
			_ = sc.netConn.SetDeadline(time.Now())
		})
		defer func() {
			if stop() {
				if retErr == nil {
					_ = sc.netConn.SetDeadline(time.Time{})
				}
			} else {
				// AfterFunc fired (or is firing) SetDeadline(time.Now()); do
				// not clear the deadline concurrently or return the connection
				// to the idle pool.
				discardConn = true
			}
		}()
	}

	probedAt := time.Now().UTC()
	st, err := client.StatVFS(s.basePathOrRoot())
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Capacity{}, fmt.Errorf("sftp: statvfs: %w", ctxErr)
		}
		// statvfs@openssh.com unsupported by this server. Log once at
		// the daemon and return a zero-Total Capacity so the UI shows
		// "no quota reported" rather than a hard failure.
		log.Printf("sftp: statvfs unsupported on %s: %v", s.config.Host, err)
		// Not a connection-level error; return the conn healthy.
		return Capacity{ProbedAt: probedAt, Source: "sftp-statvfs"}, nil
	}
	cap, err := sftpStatVFSToCapacity(st, probedAt)
	if err != nil {
		return Capacity{}, fmt.Errorf("sftp: convert statvfs: %w", err)
	}
	return cap, nil
}

// basePathOrRoot returns BasePath as an absolute SFTP path, or "/" when
// BasePath is empty. StatVFS must be called against a real directory
// the user can stat.
func (s *SFTPAdapter) basePathOrRoot() string {
	if p := strings.Trim(s.config.BasePath, "/"); p != "" {
		return "/" + p
	}
	return "/"
}

// sftpStatVFSToCapacity converts a pkg/sftp StatVFS struct into a
// Capacity using Frsize (the fundamental block size — matches what df
// and statvfs(2) report). Extracted from GetCapacity so the conversion
// can be unit-tested without a live SFTP server. Returns an error if
// Frsize is 0 (genuinely malformed response — every real server reports
// a non-zero block size).
func sftpStatVFSToCapacity(st *sftp.StatVFS, probedAt time.Time) (Capacity, error) {
	if st == nil {
		return Capacity{}, fmt.Errorf("nil StatVFS")
	}
	if st.Frsize == 0 {
		return Capacity{}, fmt.Errorf("frsize is 0 — malformed StatVFS response")
	}
	bsize := int64(st.Frsize)         //nolint:gosec,unconvert // Frsize varies by platform; cast is required on Darwin, redundant on Linux
	total := int64(st.Blocks) * bsize //nolint:gosec,unconvert
	free := int64(st.Bavail) * bsize  //nolint:gosec,unconvert
	used := max(total-free, 0)
	return Capacity{
		TotalBytes: total,
		UsedBytes:  used,
		FreeBytes:  free,
		ProbedAt:   probedAt,
		Source:     "sftp-statvfs",
	}, nil
}

// RemoveEmptyDir removes dir if it is empty. sftp.Client.RemoveDirectory wraps
// the SSH_FXP_RMDIR request, which the SFTP server rejects when the directory
// is not empty — that rejection is the desired guard for the cleanup sweep.
func (s *SFTPAdapter) RemoveEmptyDir(dir string) (retErr error) {
	conn, err := s.pool.get()
	if err != nil {
		return err
	}
	defer func() { s.pool.put(conn, retErr) }()
	client := conn.(*sftpConnection).sftp
	fullPath, err := s.fullPath(dir, false)
	if err != nil {
		return err
	}
	if err := verifyRemoteNoSymlinkEscape(client, s.config.BasePath, fullPath); err != nil {
		return err
	}
	return client.RemoveDirectory(fullPath)
}

var (
	_ Adapter       = (*SFTPAdapter)(nil)
	_ ContextReader = (*SFTPAdapter)(nil)
)
