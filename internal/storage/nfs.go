package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/safepath"
)

// NFSConfig holds configuration for an NFS storage adapter.
type NFSConfig struct {
	Host     string `json:"host"`
	Export   string `json:"export"`    // Remote export path, e.g. "/mnt/user/backups".
	BasePath string `json:"base_path"` // Sub-directory within the export.
	Version  string `json:"version"`   // NFS version: "3" or "4" (default "4").
	Options  string `json:"options"`   // Extra mount options, e.g. "nolock,soft".
}

// A server that stops answering must not leave mount helpers running from every
// health check. mount.nfs gives up by itself after about two minutes by default,
// so these only stop commands that were never going to finish.
var (
	nfsMountTimeout   = 3 * time.Minute
	nfsUnmountTimeout = time.Minute
)

// nfsWaitDelay bounds the wait for a helper's output after it was killed.
const nfsWaitDelay = 5 * time.Second

// nfsSystem runs the system mount commands for NFS adapters and keeps the
// list of temporary mount directories whose unmount failed, so a later
// adapter Close or CleanupPendingNFSMounts can retry them in the background
// even after the original NFSAdapter instance is discarded.
//
// Every production adapter shares defaultNFSSystem. Tests give an adapter a
// system of its own instead of swapping package globals: a background retry
// started by one test then reads only that test's fakes, and the test stops
// the retry before it ends (#981).
type nfsSystem struct {
	// mount, when set, is a mount that ignores its context; mountContext is
	// used otherwise. Only tests set mount.
	mount        func(args ...string) ([]byte, error)
	mountContext func(ctx context.Context, args ...string) ([]byte, error)
	unmount      func(ctx context.Context, dir string) error

	// ctx ends the background work: a retry stops between directories once
	// it is done, and the unmount it runs is cancelled. It is never done for
	// defaultNFSSystem.
	ctx context.Context

	mu       sync.Mutex
	pending  []string
	cleaning bool // a background retry runs
	rescan   bool // a directory was queued while it ran
	running  int  // background goroutines started by this system
}

var defaultNFSSystem = &nfsSystem{
	mountContext: func(ctx context.Context, args ...string) ([]byte, error) {
		return runNFSCommandContext(ctx, nfsMountTimeout, "mount", args...)
	},
	unmount: func(ctx context.Context, dir string) error {
		_, err := runNFSCommandContext(ctx, nfsUnmountTimeout, "umount", dir)
		return err
	},
	ctx: context.Background(),
}

// unmountDir runs the unmount command for dir.
func (s *nfsSystem) unmountDir(dir string) error {
	return s.unmount(s.ctx, dir)
}

// goTracked runs f in a goroutine counted in s.running.
func (s *nfsSystem) goTracked(f func()) {
	s.mu.Lock()
	s.running++
	s.mu.Unlock()
	go func() {
		defer func() {
			s.mu.Lock()
			s.running--
			s.mu.Unlock()
		}()
		f()
	}()
}

func (s *nfsSystem) recordPending(dir string) {
	if dir == "" {
		return
	}
	s.mu.Lock()
	if !slices.Contains(s.pending, dir) {
		s.pending = append(s.pending, dir)
		if s.cleaning {
			s.rescan = true
		}
	}
	s.mu.Unlock()
}

// CleanupPendingNFSMounts retries unmounting any temporary NFS mount points
// whose unmount previously failed, removing their directories once unmounted.
func CleanupPendingNFSMounts() {
	defaultNFSSystem.cleanupPending(nil)
}

func (s *nfsSystem) cleanupPending(skip map[string]struct{}) {
	s.mu.Lock()
	var dirs, deferred []string
	for _, dir := range s.pending {
		if _, seen := skip[dir]; seen {
			deferred = append(deferred, dir)
			continue
		}
		dirs = append(dirs, dir)
	}
	s.pending = deferred
	s.mu.Unlock()
	if len(dirs) == 0 {
		return
	}
	var still []string
	for i, dir := range dirs {
		if s.ctx.Err() != nil {
			// Stopped: keep the rest queued untouched.
			still = append(still, dirs[i:]...)
			break
		}
		if skip != nil {
			skip[dir] = struct{}{}
		}
		if err := s.unmountDir(dir); err != nil {
			log.Printf("Warning: nfs unmount %s failed: %v", dir, err)
			still = append(still, dir)
			continue
		}
		_ = os.Remove(dir)
	}
	if len(still) > 0 {
		s.mu.Lock()
		for _, dir := range still {
			if !slices.Contains(s.pending, dir) {
				s.pending = append(s.pending, dir)
			}
		}
		s.mu.Unlock()
	}
}

// triggerCleanup runs at most one background sweep of the pending list so an
// unrelated stalled NFS server cannot block a healthy destination's Close()
// or 15s TestConnection() preflight. The sweep stops once s.ctx is done.
func (s *nfsSystem) triggerCleanup() {
	s.mu.Lock()
	if s.cleaning || len(s.pending) == 0 || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.cleaning = true
	s.rescan = false
	s.mu.Unlock()
	s.goTracked(func() {
		seen := make(map[string]struct{})
		for {
			s.cleanupPending(seen)
			s.mu.Lock()
			if !s.rescan || s.ctx.Err() != nil {
				s.cleaning = false
				s.mu.Unlock()
				return
			}
			s.rescan = false
			s.mu.Unlock()
		}
	})
}

func runNFSCommandContext(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, name, args...) // #nosec G204 //nolint:gosec // fixed command; args validated in NewNFSAdapter or a vault-controlled temp dir
	cmd.WaitDelay = nfsWaitDelay
	out, err := cmd.CombinedOutput()
	if err == nil {
		return out, nil
	}
	if parentErr := ctx.Err(); parentErr != nil {
		return out, parentErr
	}
	if cmdCtx.Err() != nil {
		return out, fmt.Errorf("%s timed out after %s: %w", name, timeout, cmdCtx.Err())
	}
	return out, err
}

// NFSAdapter implements Adapter for NFS shares.
// It mounts the export to a temporary directory on first use and delegates
// file operations to a LocalAdapter. Every operation, and every reader it
// hands out, holds the mount until it ends, and Close unmounts once the last
// of them has: umount refuses a mount with a file still open on it (#973).
type NFSAdapter struct {
	// stateMu guards the fields below up to config. It is never held across
	// a command.
	stateMu  sync.Mutex
	mounting int  // mount calls waiting for or holding mu
	closing  bool // Close ran while a mount was in flight
	// inUse counts the operations and open readers using the mount, and
	// closeWhenIdle is set when Close ran while inUse was not zero: the last
	// of them to end unmounts.
	inUse         int
	closeWhenIdle bool

	config   NFSConfig
	mountDir string
	local    *LocalAdapter
	// basePath is the adapter root inside the mount, as joined from the
	// config. ready re-checks it before every operation.
	basePath string
	mu       sync.Mutex
	mounted  bool
	// stale holds mount points a refused mount could not unmount; unmount
	// (and so Close) retries them so a failed cleanup is never forgotten.
	stale []string
	// sys runs the mount commands; nil means defaultNFSSystem.
	sys *nfsSystem
}

// system returns the nfsSystem the adapter mounts and unmounts with.
func (n *NFSAdapter) system() *nfsSystem {
	if n.sys != nil {
		return n.sys
	}
	return defaultNFSSystem
}

// NewNFSAdapter creates a new NFS adapter. The share is not mounted until
// the first operation or TestConnection.
func NewNFSAdapter(config NFSConfig) (*NFSAdapter, error) {
	if config.Host == "" {
		return nil, fmt.Errorf("nfs: host is required")
	}
	if config.Export == "" {
		return nil, fmt.Errorf("nfs: export is required")
	}
	// Reject shell metacharacters in mount arguments to prevent command injection.
	for _, s := range []string{config.Host, config.Export, config.Version, config.Options} {
		if strings.ContainsAny(s, ";|&$`\\\"'(){}[]<>!\n\r") {
			return nil, fmt.Errorf("nfs: config contains invalid characters")
		}
	}
	if config.Version == "" {
		config.Version = "4"
	}
	return &NFSAdapter{config: config}, nil
}

// mount ensures the NFS share is mounted. Safe to call multiple times.
// errNFSClosed is returned to a mount call that Close overtook.
var errNFSClosed = errors.New("nfs: adapter was closed while mounting")

func (n *NFSAdapter) mountContext(ctx context.Context) error {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	n.stateMu.Lock()
	n.mounting++
	n.stateMu.Unlock()

	n.mu.Lock()
	defer n.mu.Unlock()
	err := n.mountLockedContext(ctx)

	n.stateMu.Lock()
	n.mounting--
	abandoned := n.closing
	if n.mounting == 0 {
		n.closing = false
	}
	n.stateMu.Unlock()
	// The caller's Close has already returned, so this call owns the cleanup,
	// and its caller must not go on to use an adapter that is being torn down.
	// When another operation still uses the mount, the last one to end
	// unmounts instead: unmounting under it would fail as busy.
	if abandoned {
		n.stateMu.Lock()
		shared := n.inUse > 1
		if shared {
			n.closeWhenIdle = true
		}
		n.stateMu.Unlock()
		if !shared {
			n.unmountLocked()
		}
		return errNFSClosed
	}
	return err
}

func (n *NFSAdapter) mountLockedContext(ctx context.Context) error {
	if n.mounted {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// The share is mounted at a fresh directory under the OS temp dir, and
	// the destination root lies inside it. Validate that location before
	// creating or mounting anything, so a TMPDIR inside a protected system
	// tree fails closed (#514).
	if _, err := safepath.ValidateLocalStorageRoot(filepath.Join(os.TempDir(), "vault-nfs")); err != nil {
		return fmt.Errorf("nfs: unsafe mount location: %w", err)
	}
	dir, err := os.MkdirTemp("", "vault-nfs-*")
	if err != nil {
		return fmt.Errorf("nfs: creating mount dir: %w", err)
	}

	source := fmt.Sprintf("%s:%s", n.config.Host, n.config.Export)
	args := []string{"-t", "nfs"}

	// Build mount options string.
	opts := []string{fmt.Sprintf("vers=%s", n.config.Version)}
	if n.config.Options != "" {
		opts = append(opts, n.config.Options)
	}
	args = append(args, "-o", strings.Join(opts, ","))
	args = append(args, source, dir)

	sys := n.system()
	var out []byte
	var mountErr error
	switch {
	case sys.mount == nil:
		out, mountErr = sys.mountContext(ctx, args...)
	case ctx.Done() == nil:
		out, mountErr = sys.mount(args...)
	default:
		type mountResult struct {
			out []byte
			err error
		}
		ch := make(chan mountResult, 1)
		var abortMu sync.Mutex
		aborted := false
		sys.goTracked(func() {
			o, e := sys.mount(args...)
			abortMu.Lock()
			wasAborted := aborted
			abortMu.Unlock()
			if wasAborted {
				if e == nil {
					if uerr := sys.unmountDir(dir); uerr != nil {
						sys.recordPending(dir)
					} else {
						_ = os.Remove(dir)
					}
				} else {
					_ = os.Remove(dir)
				}
				return
			}
			ch <- mountResult{o, e}
		})
		select {
		case <-ctx.Done():
			abortMu.Lock()
			aborted = true
			abortMu.Unlock()
			return fmt.Errorf("nfs: mount %s failed: %w", source, ctx.Err())
		case res := <-ch:
			out, mountErr = res.out, res.err
		}
	}
	if mountErr != nil {
		_ = os.Remove(dir)
		return fmt.Errorf("nfs: mount %s failed: %w\n%s", source, mountErr, strings.TrimSpace(string(out)))
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		// Move unmount off the canceled caller's path; triggerCleanup tries
		// once in the background and retains failed unmounts for retry.
		sys.recordPending(dir)
		sys.triggerCleanup()
		return fmt.Errorf("nfs: mount %s canceled: %w", source, ctxErr)
	}

	basePath := dir
	if n.config.BasePath != "" {
		basePath, err = safepath.JoinUnderBase(dir, n.config.BasePath, true)
		if err != nil {
			return n.abortMount(dir, fmt.Errorf("nfs: invalid base path %q: %w", n.config.BasePath, err))
		}
	}

	// Symlinks inside the export resolve on this host, and the NFS server
	// controls them. Validate the resolved root (#514), and require it to stay
	// inside the mounted export.
	local, err := NewValidatedLocalAdapter(basePath)
	if err != nil {
		return n.abortMount(dir, fmt.Errorf("nfs: invalid base path %q: %w", n.config.BasePath, err))
	}
	if err := checkBaseWithinMount(dir, basePath); err != nil {
		return n.abortMount(dir, fmt.Errorf("nfs: invalid base path %q: %w", n.config.BasePath, err))
	}

	n.mountDir = dir
	n.local = local
	n.basePath = basePath
	n.mounted = true
	return nil
}

// acquire is readyContext for one operation: the mount stays until the
// returned release is called, even when Close runs in between. release is
// safe to call more than once.
func (n *NFSAdapter) acquire(ctx context.Context) (*LocalAdapter, func(), error) {
	n.stateMu.Lock()
	n.inUse++
	n.stateMu.Unlock()
	local, err := n.readyContext(ctx)
	if err != nil {
		n.release()
		return nil, nil, err
	}
	return local, sync.OnceFunc(n.release), nil
}

// release ends one use of the mount and unmounts when it was the last use
// and Close asked for the unmount meanwhile. Another operation can start
// between the two, so the decision is taken again under n.mu, which an
// operation needs to reach the mount: one that started first keeps the mount
// and unmounts when it ends, and one that starts later waits for the unmount
// and mounts again.
func (n *NFSAdapter) release() {
	n.stateMu.Lock()
	n.inUse--
	unmount := n.inUse == 0 && n.closeWhenIdle
	n.stateMu.Unlock()
	if !unmount {
		return
	}
	n.system().triggerCleanup()
	n.mu.Lock()
	defer n.mu.Unlock()
	n.stateMu.Lock()
	unmount = n.inUse == 0 && n.closeWhenIdle
	if unmount {
		n.closeWhenIdle = false
	}
	n.stateMu.Unlock()
	if unmount {
		n.unmountLocked()
	}
}

// releasingReader holds the mount for an open reader until it is closed.
type releasingReader struct {
	io.ReadCloser
	release func()
}

func (r *releasingReader) Close() error {
	err := r.ReadCloser.Close()
	r.release()
	return err
}

// holdOpen returns rc, holding the mount until rc is closed; on err it
// releases at once.
func holdOpen(rc io.ReadCloser, err error, release func()) (io.ReadCloser, error) {
	if err != nil {
		release()
		return nil, err
	}
	return &releasingReader{ReadCloser: rc, release: release}, nil
}

// readyContext mounts the share if needed and re-checks that the base path
// still resolves inside the export. The NFS server controls the export's
// contents and can replace the base with a symlink after the first mount, so
// the mount-time check alone does not hold for the adapter's lifetime.
// Operations call it through acquire.
//

// It also returns the local adapter for the mount it checked, read
// under n.mu: Close can clear n.local while an operation is in flight (a
// cancel closes the adapter to unblock the run, #969), so an operation uses
// this snapshot and never reads n.local itself.
func (n *NFSAdapter) readyContext(ctx context.Context) (*LocalAdapter, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := n.mountContext(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	n.mu.Lock()
	mountDir, basePath, local := n.mountDir, n.basePath, n.local
	n.mu.Unlock()
	if mountDir == "" || local == nil {
		return nil, errors.New("nfs: share is not mounted")
	}
	if basePath == "" {
		basePath = mountDir
	}
	if err := checkBaseWithinMount(mountDir, basePath); err != nil {
		return nil, fmt.Errorf("nfs: base path %q: %w", n.config.BasePath, err)
	}
	return local, nil
}

// checkBaseWithinMount rejects a base path whose symlinks lead out of the mount.
func checkBaseWithinMount(mountDir, basePath string) error {
	realMount, err := filepath.EvalSymlinks(mountDir)
	if err != nil {
		return fmt.Errorf("resolving mount: %w", err)
	}
	cur, suffix := basePath, ""
	realBase, err := filepath.EvalSymlinks(cur)
	for errors.Is(err, os.ErrNotExist) && cur != mountDir {
		suffix = filepath.Join(filepath.Base(cur), suffix)
		cur = filepath.Dir(cur)
		realBase, err = filepath.EvalSymlinks(cur)
	}
	if err != nil {
		return fmt.Errorf("resolving base path: %w", err)
	}
	realBase = filepath.Join(realBase, suffix)
	if realBase != realMount && !strings.HasPrefix(realBase, realMount+string(filepath.Separator)) {
		return errors.New("it resolves outside the mounted export")
	}
	return nil
}

// abortMount undoes a mount that mount() refused after it succeeded. When
// the unmount itself fails, dir is kept in n.stale for unmount to retry and
// the failure is added to cause. Called with n.mu held.
func (n *NFSAdapter) abortMount(dir string, cause error) error {
	if err := n.system().unmountDir(dir); err != nil {
		n.stale = append(n.stale, dir)
		return errors.Join(cause, fmt.Errorf("nfs: unmount %s after refused mount: %w", dir, err))
	}
	_ = os.Remove(dir)
	return cause
}

// unmount removes the NFS mount and cleans up the temporary directory. It
// also schedules a background retry for earlier failed unmounts across adapter
// lifetimes as well as retrying refused mounts on this adapter.
func (n *NFSAdapter) unmount() {
	n.system().triggerCleanup()
	n.mu.Lock()
	defer n.mu.Unlock()
	n.unmountLocked()
}

func (n *NFSAdapter) unmountLocked() {
	sys := n.system()
	var still []string
	for _, dir := range n.stale {
		if err := sys.unmountDir(dir); err != nil {
			log.Printf("Warning: nfs unmount %s failed: %v", dir, err)
			still = append(still, dir)
			continue
		}
		_ = os.Remove(dir)
	}
	n.stale = still
	if !n.mounted {
		return
	}
	if err := sys.unmountDir(n.mountDir); err != nil {
		log.Printf("Warning: nfs unmount %s failed: %v", n.mountDir, err)
		sys.recordPending(n.mountDir)
	} else if err := os.Remove(n.mountDir); err != nil && !os.IsNotExist(err) {
		log.Printf("Warning: nfs cleanup %s failed: %v", n.mountDir, err)
	}
	n.mountDir = ""
	n.mounted = false
	n.local = nil
}

func (n *NFSAdapter) Write(path string, reader io.Reader) error {
	local, release, err := n.acquire(context.Background())
	if err != nil {
		return err
	}
	defer release()
	return local.Write(path, reader)
}

func (n *NFSAdapter) WriteFrom(path string, open func() (io.ReadCloser, error)) error {
	return streamWriteFrom(n, path, open)
}

func (n *NFSAdapter) Read(path string) (io.ReadCloser, error) {
	return n.ReadContext(context.Background(), path)
}

func (n *NFSAdapter) ReadContext(ctx context.Context, path string) (io.ReadCloser, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	local, release, err := n.acquire(ctx)
	if err != nil {
		return nil, err
	}
	rc, err := local.ReadContext(ctx, path)
	return holdOpen(rc, err, release)
}

func (n *NFSAdapter) ReadRange(path string, offset, length int64) (io.ReadCloser, error) {
	local, release, err := n.acquire(context.Background())
	if err != nil {
		return nil, err
	}
	rc, err := local.ReadRange(path, offset, length)
	return holdOpen(rc, err, release)
}

func (n *NFSAdapter) Delete(path string) error {
	local, release, err := n.acquire(context.Background())
	if err != nil {
		return err
	}
	defer release()
	return local.Delete(path)
}

func (n *NFSAdapter) List(prefix string) ([]FileInfo, error) {
	return n.ListContext(context.Background(), prefix)
}

func (n *NFSAdapter) ListContext(ctx context.Context, prefix string) ([]FileInfo, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	local, release, err := n.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return local.ListContext(ctx, prefix)
}

func (n *NFSAdapter) Stat(path string) (FileInfo, error) {
	local, release, err := n.acquire(context.Background())
	if err != nil {
		return FileInfo{}, err
	}
	defer release()
	return local.Stat(path)
}

func (n *NFSAdapter) TestConnection() error {
	local, release, err := n.acquire(context.Background())
	if err != nil {
		return err
	}
	defer n.unmount()
	defer release()
	return local.TestConnection()
}

// Close unmounts the NFS share and cleans up the temporary mount point.
// It is safe to call if the share is not currently mounted. While an
// operation or an open reader still uses the mount, Close returns at once and
// the last of them unmounts when it ends: a cancel closes an adapter whose
// upload is still writing, and unmounting under that write fails as busy
// (#973).
func (n *NFSAdapter) Close() error {
	// A timed-out caller must not wait out a stalled mount. That mount cleans up
	// after itself when it returns, so nothing stays mounted.
	n.stateMu.Lock()
	inFlight := n.mounting > 0
	if inFlight {
		n.closing = true
	}
	busy := !inFlight && n.inUse > 0
	if busy {
		n.closeWhenIdle = true
	}
	n.stateMu.Unlock()
	if inFlight || busy {
		return nil
	}
	n.unmount()
	return nil
}

// GetCapacity returns the underlying NFS mount's filesystem usage.
// NFS mounts behave as local paths on the host, so this delegates
// directly to the wrapped LocalAdapter, which calls unix.Statfs on
// the mount point. The share is mounted on demand if it is not already.
func (n *NFSAdapter) GetCapacity(ctx context.Context) (Capacity, error) {
	local, release, err := n.acquire(ctx)
	if err != nil {
		return Capacity{}, err
	}
	defer release()
	return local.GetCapacity(ctx)
}

// RemoveEmptyDir removes dir if it is empty by delegating to the underlying
// LocalAdapter. The NFS share is mounted on demand if not already mounted.
// os.Remove fails on a non-empty directory, which is the desired guard.
func (n *NFSAdapter) RemoveEmptyDir(dir string) error {
	local, release, err := n.acquire(context.Background())
	if err != nil {
		return err
	}
	defer release()
	return local.RemoveEmptyDir(dir)
}

var (
	_ Adapter       = (*NFSAdapter)(nil)
	_ ContextReader = (*NFSAdapter)(nil)
)
