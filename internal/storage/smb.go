package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloudsoda/go-smb2"
	"github.com/tinkerologie/vault/internal/safepath"
)

type SMBConfig struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"`
	Share    string `json:"share"`
	BasePath string `json:"base_path"`
	Path     string `json:"path"` // Deprecated alias for BasePath; kept for backward compatibility.
}

type SMBAdapter struct {
	config SMBConfig
	// connectFn, when non-nil, replaces the go-smb2 dial in connect. It is a
	// test seam only; production adapters leave it nil.
	connectFn func() (smbShare, smbSession, error)
}

// smbShare is the subset of *smb2.Share the adapter uses. It exists so the
// adapter's success and error paths can be exercised without a live SMB
// server; smb2Share adapts the real client to it.
type smbShare interface {
	MkdirAll(path string, perm os.FileMode) error
	Create(name string) (smbFile, error)
	Open(name string) (smbFile, error)
	Remove(name string) error
	ReadDir(dirname string) ([]os.FileInfo, error)
	Stat(name string) (os.FileInfo, error)
	Statfs(name string) (smb2.FileFsInfo, error)
	Umount() error
}

// smbFile is the subset of *smb2.File the adapter uses.
type smbFile interface {
	io.ReadWriteSeeker
	io.Closer
	Sync() error
	Readdir(n int) ([]os.FileInfo, error)
}

// smbSession is the subset of *smb2.Session the adapter uses.
type smbSession interface {
	Logoff() error
}

// smb2Share adapts *smb2.Share to smbShare; only Create and Open need
// wrapping because they return the concrete *smb2.File.
type smb2Share struct{ *smb2.Share }

func (s smb2Share) Create(name string) (smbFile, error) { return asSMBFile(s.Share.Create(name)) }

func (s smb2Share) Open(name string) (smbFile, error) { return asSMBFile(s.Share.Open(name)) }

// asSMBFile converts go-smb2's concrete result to smbFile. On error it
// returns a nil interface, never a non-nil interface holding a nil *smb2.File.
func asSMBFile(f *smb2.File, err error) (smbFile, error) {
	if err != nil {
		return nil, err
	}
	return f, nil
}

func NewSMBAdapter(config SMBConfig) (*SMBAdapter, error) {
	// The user can stay empty: some shares allow guests.
	if strings.TrimSpace(config.Host) == "" {
		return nil, errors.New("smb: host is required")
	}
	if strings.TrimSpace(config.Share) == "" {
		return nil, errors.New("smb: share is required")
	}
	if config.Port == 0 {
		config.Port = 445
	}
	// Backward compatibility: accept "path" as alias for "base_path".
	if config.BasePath == "" && config.Path != "" {
		config.BasePath = config.Path
	}
	return &SMBAdapter{config: config}, nil
}

// smbDialTimeout is the maximum time allowed for dialling the SMB session.
const smbDialTimeout = 30 * time.Second

func (s *SMBAdapter) connect() (smbShare, smbSession, error) {
	return s.connectContext(context.Background())
}

func (s *SMBAdapter) connectContext(ctx context.Context) (smbShare, smbSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if s.connectFn != nil {
		return s.connectFn()
	}
	return s.dialSMBContext(ctx)
}

func (s *SMBAdapter) dialSMBContext(ctx context.Context) (smbShare, smbSession, error) {
	addr := fmt.Sprintf("%s:%d", s.config.Host, s.config.Port)

	d := &smb2.Dialer{
		Initiator: &smb2.NTLMInitiator{
			User:     s.config.User,
			Password: s.config.Password,
		},
	}

	dialCtx, cancel := context.WithTimeout(ctx, smbDialTimeout)
	defer cancel()

	session, err := d.Dial(dialCtx, addr)
	if err != nil {
		return nil, nil, fmt.Errorf("smb dial: %w", err)
	}

	session, share, err := mountWithContext(ctx, dialCtx, session, s.config.Share)
	if err != nil {
		_ = session.Logoff()
		return nil, nil, fmt.Errorf("mount share: %w", err)
	}

	return smb2Share{share}, session, nil
}

// smbBindableSession is the part of *smb2.Session that mountWithContext
// uses, so the context binding can be tested without an SMB server.
type smbBindableSession[S any] interface {
	WithContext(ctx context.Context) S
	Mount(share string, opts ...smb2.MountOption) (*smb2.Share, error)
}

// mountWithContext binds session to ctx and mounts share under dialCtx.
// go-smb2 sessions default to context.Background, so an unbound Mount or
// Logoff waits forever on a server that stops answering. Bound to ctx, a
// later Logoff returns as soon as ctx ends and still closes the connection.
// The bound session is returned even when Mount fails, so the caller can
// log off.
func mountWithContext[S smbBindableSession[S]](ctx, dialCtx context.Context, session S, share string) (S, *smb2.Share, error) {
	session = session.WithContext(ctx)
	mounted, err := session.WithContext(dialCtx).Mount(share)
	return session, mounted, err
}

func (s *SMBAdapter) fullPath(path string, allowRoot bool) (string, error) {
	fullPath, err := safepath.JoinUnderBase(s.config.BasePath, path, allowRoot)
	if err != nil {
		return "", fmt.Errorf("invalid path %q: %w", path, err)
	}
	return fullPath, nil
}

func (s *SMBAdapter) Write(path string, reader io.Reader) error {
	share, session, err := s.connect()
	if err != nil {
		return err
	}
	defer session.Logoff()
	defer share.Umount()

	full, err := s.fullPath(path, false)
	if err != nil {
		return err
	}
	if err := share.MkdirAll(filepath.Dir(full), 0755); err != nil {
		return fmt.Errorf("mkdir: %w", err)
	}

	f, err := share.Create(full)
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}

	if _, err := io.Copy(f, reader); err != nil {
		_ = f.Close()
		_ = share.Remove(full)
		return fmt.Errorf("write: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = share.Remove(full)
		return fmt.Errorf("sync: %w", err)
	}
	if err := f.Close(); err != nil {
		if removeErr := share.Remove(full); removeErr != nil {
			return fmt.Errorf("close: %w (cleanup remove failed: %v)", err, removeErr)
		}
		return fmt.Errorf("close: %w", err)
	}
	return nil
}

func (s *SMBAdapter) WriteFrom(path string, open func() (io.ReadCloser, error)) error {
	return streamWriteFrom(s, path, open)
}

func shareWithContext(share smbShare, ctx context.Context) smbShare {
	if scoped, ok := share.(smbContextShare); ok {
		return scoped.withContext(ctx)
	}
	return share
}

func (s *SMBAdapter) Read(path string) (io.ReadCloser, error) {
	return s.ReadContext(context.Background(), path)
}

func (s *SMBAdapter) ReadContext(ctx context.Context, path string) (io.ReadCloser, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	share, session, err := s.connectContext(ctx)
	if err != nil {
		return nil, err
	}

	fullPath, err := s.fullPath(path, false)
	if err != nil {
		_ = share.Umount()
		_ = session.Logoff()
		return nil, err
	}
	scoped := shareWithContext(share, ctx)
	f, err := scoped.Open(fullPath)
	if err != nil {
		_ = share.Umount()
		_ = session.Logoff()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	return &smbReadCloser{file: f, share: share, session: session, ctx: ctx}, nil
}

type smbReadCloser struct {
	file    smbFile
	share   smbShare
	session smbSession
	ctx     context.Context
}

func (r *smbReadCloser) Read(p []byte) (int, error) {
	if r.ctx != nil {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
	}
	n, err := r.file.Read(p)
	if err != nil && r.ctx != nil {
		if ctxErr := r.ctx.Err(); ctxErr != nil {
			return n, ctxErr
		}
	}
	return n, err
}
func (r *smbReadCloser) Close() error {
	var errs []error
	if err := r.file.Close(); err != nil {
		errs = append(errs, fmt.Errorf("close smb file: %w", err))
	}
	if err := r.share.Umount(); err != nil {
		errs = append(errs, fmt.Errorf("umount smb share: %w", err))
	}
	if err := r.session.Logoff(); err != nil {
		errs = append(errs, fmt.Errorf("logoff smb session: %w", err))
	}
	return errors.Join(errs...)
}

func (s *SMBAdapter) ReadRange(p string, offset, length int64) (io.ReadCloser, error) {
	if offset < 0 || length < 0 {
		return nil, fmt.Errorf("invalid range offset=%d, length=%d", offset, length)
	}
	share, session, err := s.connect()
	if err != nil {
		return nil, err
	}

	fullPath, err := s.fullPath(p, false)
	if err != nil {
		_ = share.Umount()
		_ = session.Logoff()
		return nil, err
	}
	info, err := share.Stat(fullPath)
	if err != nil {
		_ = share.Umount()
		_ = session.Logoff()
		return nil, err
	}
	if offset >= info.Size() {
		_ = share.Umount()
		_ = session.Logoff()
		return nil, fmt.Errorf("offset %d at or past EOF (size=%d)", offset, info.Size())
	}
	f, err := share.Open(fullPath)
	if err != nil {
		_ = share.Umount()
		_ = session.Logoff()
		return nil, err
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		_ = f.Close()
		_ = share.Umount()
		_ = session.Logoff()
		return nil, err
	}
	rc := &smbReadCloser{file: f, share: share, session: session}
	return &rangeReader{Reader: io.LimitReader(rc, length), closer: rc}, nil
}

func (s *SMBAdapter) Delete(path string) error {
	share, session, err := s.connect()
	if err != nil {
		return err
	}
	defer session.Logoff()
	defer share.Umount()
	fullPath, err := s.fullPath(path, false)
	if err != nil {
		return err
	}
	return wrapSMBDeleteError(share.Remove(fullPath), fullPath)
}

// wrapSMBDeleteError marks a delete of a path that is already gone with
// fs.ErrNotExist, so cleanup can treat it as done (#603). Other errors are
// returned unchanged.
func wrapSMBDeleteError(err error, fullPath string) error {
	if isSMBNotFound(err) {
		return fmt.Errorf("smb: delete %s: %w: %w", fullPath, fs.ErrNotExist, err)
	}
	return err
}

func isSMBNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err) {
		return true
	}
	if respErr, ok := errors.AsType[*smb2.ResponseError](err); ok {
		switch respErr.Code {
		case 0xC0000034, 0xC000003A, 0xC000000F:
			// STATUS_OBJECT_NAME_NOT_FOUND, STATUS_OBJECT_PATH_NOT_FOUND, STATUS_NO_SUCH_FILE
			return true
		}
	}
	return false
}

func wrapSMBListError(err error, fullPath string) error {
	if err == nil {
		return nil
	}
	if isSMBNotFound(err) {
		return fmt.Errorf("smb: list %s: %w: %w", fullPath, fs.ErrNotExist, err)
	}
	return fmt.Errorf("smb: list %s: %w", fullPath, err)
}

func (s *SMBAdapter) List(prefix string) ([]FileInfo, error) {
	return s.ListContext(context.Background(), prefix)
}

func (s *SMBAdapter) ListContext(ctx context.Context, prefix string) ([]FileInfo, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	share, session, err := s.connectContext(ctx)
	if err != nil {
		return nil, err
	}
	defer session.Logoff()
	defer share.Umount()

	fullPath, err := s.fullPath(prefix, true)
	if err != nil {
		return nil, err
	}
	entries, err := shareWithContext(share, ctx).ReadDir(fullPath)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil {
		return nil, wrapSMBListError(err, fullPath)
	}

	var files []FileInfo
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		files = append(files, FileInfo{
			Path:    filepath.Join(prefix, e.Name()),
			Size:    e.Size(),
			ModTime: e.ModTime(),
			IsDir:   e.IsDir(),
		})
	}
	return files, nil
}

func (s *SMBAdapter) Stat(path string) (FileInfo, error) {
	return s.statContext(context.Background(), path)
}

// statContext is Stat bounded by ctx: the session is dialled under ctx and the
// request is bound to it, so an unanswered Stat returns when ctx ends and the
// session is closed.
func (s *SMBAdapter) statContext(ctx context.Context, path string) (FileInfo, error) {
	ctx = normalizeContext(ctx)
	share, session, err := s.connectContext(ctx)
	if err != nil {
		return FileInfo{}, err
	}
	defer session.Logoff()
	// The unmount is bound too: an unbound one waits on a silent server.
	scoped := shareWithContext(share, ctx)
	defer scoped.Umount()

	fullPath, err := s.fullPath(path, false)
	if err != nil {
		return FileInfo{}, err
	}
	info, err := scoped.Stat(fullPath)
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

func (s *SMBAdapter) TestConnection() error {
	share, session, err := s.connect()
	if err != nil {
		return err
	}
	defer session.Logoff()
	defer share.Umount()

	_, err = share.ReadDir(s.config.BasePath)
	return err
}

// GetCapacity queries the SMB server's filesystem info via the
// FILE_FS_FULL_SIZE_INFORMATION request (FSCTL_QUERY_INFO with
// FileFsFullSizeInformation class per [MS-FSCC]). go-smb2's
// Share.Statfs wraps this. Servers that refuse the query (some
// Samba ACL configurations) cause Statfs to return an error;
// we surface that as a zero-Total Capacity with Source="smb-fsctl"
// rather than failing the whole probe — capacity is informational,
// not a liveness signal.
//
// The whole check is bound to ctx, as statContext is: the session is
// dialled under ctx and the requests are bound to it, so against a
// server that stops answering it returns ctx's error when ctx ends and
// closes the session and its connection.
func (s *SMBAdapter) GetCapacity(ctx context.Context) (Capacity, error) {
	ctx = normalizeContext(ctx)
	share, session, err := s.connectContext(ctx)
	if err != nil {
		return Capacity{}, fmt.Errorf("smb: connect: %w", contextOr(ctx, err))
	}
	defer session.Logoff()
	scoped := shareWithContext(share, ctx)
	defer scoped.Umount()

	probedAt := time.Now().UTC()
	probePath := s.basePathOrShareRoot()
	info, err := scoped.Statfs(probePath)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Capacity{}, ctxErr
		}
		log.Printf("smb: statfs on %s unsupported or refused: %v", probePath, err)
		return Capacity{ProbedAt: probedAt, Source: "smb-fsctl"}, nil
	}
	cap, err := smbFileFsInfoToCapacity(info, probedAt)
	if err != nil {
		return Capacity{}, fmt.Errorf("smb: convert statfs: %w", err)
	}
	return cap, nil
}

// basePathOrShareRoot returns the BasePath as-is when configured, or
// "." (the share root) when empty. go-smb2 expects paths relative to
// the mounted share, with "." denoting the share root itself.
func (s *SMBAdapter) basePathOrShareRoot() string {
	if p := strings.Trim(s.config.BasePath, "/\\"); p != "" {
		return p
	}
	return "."
}

// smbFileFsInfoToCapacity converts a go-smb2 FileFsInfo into a Capacity
// using BlockSize × TotalBlockCount for total and BlockSize ×
// AvailableBlockCount for free (matches df semantics — Available is
// the non-root reserved fraction; FreeBlockCount includes root-only
// space). Extracted from GetCapacity for unit testability without a
// live SMB server.
func smbFileFsInfoToCapacity(info smb2.FileFsInfo, probedAt time.Time) (Capacity, error) {
	if info == nil {
		return Capacity{}, fmt.Errorf("nil FileFsInfo")
	}
	bsize := info.BlockSize()
	if bsize == 0 {
		return Capacity{}, fmt.Errorf("BlockSize is 0 — malformed FileFsInfo")
	}
	total := int64(info.TotalBlockCount() * bsize)    //nolint:gosec // SMB FsInfo values fit int64 in practice
	free := int64(info.AvailableBlockCount() * bsize) //nolint:gosec,unconvert
	used := max(total-free, 0)
	return Capacity{
		TotalBytes: total,
		UsedBytes:  used,
		FreeBytes:  free,
		ProbedAt:   probedAt,
		Source:     "smb-fsctl",
	}, nil
}

// RemoveEmptyDir removes dir if it is empty. SMB's Remove operation fails with
// STATUS_DIRECTORY_NOT_EMPTY when the directory contains files, which is the
// desired guard — callers use this to sweep parent directories left vacant
// after the last object under them is deleted.
func (s *SMBAdapter) RemoveEmptyDir(dir string) error {
	share, session, err := s.connect()
	if err != nil {
		return err
	}
	defer session.Logoff()
	defer share.Umount()
	fullPath, err := s.fullPath(dir, false)
	if err != nil {
		return err
	}
	return share.Remove(fullPath)
}

var (
	_ Adapter       = (*SMBAdapter)(nil)
	_ ContextReader = (*SMBAdapter)(nil)
)
