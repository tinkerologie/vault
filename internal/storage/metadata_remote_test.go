package storage

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cloudsoda/go-smb2"
	"github.com/pkg/sftp"
)

// boundedListContract checks the review-time listing contract shared by every
// adapter that supports it: complete listings within the limit, fail-closed
// overflow, proof of absence, and cancellation.
func boundedListContract(t *testing.T, root string, open func(context.Context) Adapter) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := open(ctx)
	if _, err := a.List("missing"); !IsNotExist(err) {
		t.Fatalf("missing directory: %v", err)
	}
	if _, err := a.List("../outside"); err == nil {
		t.Fatal("traversal was accepted")
	}
	sub := filepath.Join(root, "point")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(sub, name), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("archive.tar")
	list, err := a.List("point")
	if err != nil || len(list) != 1 || path.Clean(filepath.ToSlash(list[0].Path)) != "point/archive.tar" || list[0].Size != 7 {
		t.Fatalf("one-entry listing: %+v, %v", list, err)
	}
	write("second.tar")
	write("third.tar")
	if list, err := a.List("point"); !errors.Is(err, errBoundedMetadataUnavailable) || len(list) != 0 {
		t.Fatalf("overflow returned a partial result: %+v, %v", list, err)
	}
	cancel()
	if _, err := a.List("point"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled list: %v", err)
	}
}

func TestBoundedMetadataSFTPList(t *testing.T) {
	t.Parallel()
	srv := startSFTP458Server(t)
	root := t.TempDir()
	boundedListContract(t, root, func(ctx context.Context) Adapter {
		return newMetadataAdapter(srv.adapter(t, root), Options{MetadataProbeLimit: 2, MetadataProbeContext: ctx})
	})
}

// An intact classic folder backup on SFTP is reviewed from its listing even
// when no checksums were saved; a directory over the limit, or one holding a
// link, is refused.
func TestBoundedMetadataSFTPListsClassicFolderBackup(t *testing.T) {
	t.Parallel()
	srv := startSFTP458Server(t)
	root := t.TempDir()
	item := filepath.Join(root, "folder-backup", "full", "documents")
	if err := os.MkdirAll(item, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"data.tar", "folder_meta.json"} {
		if err := os.WriteFile(filepath.Join(item, name), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	probe := newMetadataAdapter(srv.adapter(t, root), Options{MetadataProbeLimit: 128, MetadataProbeContext: t.Context()})
	list, err := probe.List("folder-backup/full/documents")
	if err != nil || len(list) != 2 {
		t.Fatalf("classic folder listing: %+v, %v", list, err)
	}
	for _, info := range list {
		if info.Size != 7 || info.IsDir || path.Dir(filepath.ToSlash(info.Path)) != "folder-backup/full/documents" {
			t.Fatalf("listed object: %+v", info)
		}
	}

	crowded := filepath.Join(root, "crowded")
	if err := os.MkdirAll(crowded, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range 129 {
		if err := os.WriteFile(filepath.Join(crowded, fmt.Sprintf("archive-%03d.tar", i)), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if list, err := probe.List("crowded"); !errors.Is(err, errBoundedMetadataUnavailable) || len(list) != 0 {
		t.Fatalf("over-limit listing: %d entries, %v", len(list), err)
	}

	if err := os.Symlink(filepath.Join(item, "data.tar"), filepath.Join(item, "linked.tar")); err != nil {
		t.Fatal(err)
	}
	if list, err := probe.List("folder-backup/full/documents"); !errors.Is(err, errBoundedMetadataUnavailable) || len(list) != 0 {
		t.Fatalf("listing with a link: %+v, %v", list, err)
	}
}

func TestBoundedMetadataSMBList(t *testing.T) {
	t.Parallel()
	a, share, _ := newFakeSMB(t, "")
	boundedListContract(t, share.root, func(ctx context.Context) Adapter {
		return newMetadataAdapter(a, Options{MetadataProbeLimit: 2, MetadataProbeContext: ctx})
	})
}

func TestBoundedMetadataSMBListStopsAfterLimit(t *testing.T) {
	t.Parallel()
	a, share, _ := newFakeSMB(t, "")
	sub := filepath.Join(share.root, "point")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range 50 {
		if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("archive-%02d.tar", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const limit = 2
	probe := newMetadataAdapter(a, Options{MetadataProbeLimit: limit, MetadataProbeContext: t.Context()})
	if list, err := probe.List("point"); !errors.Is(err, errBoundedMetadataUnavailable) || len(list) != 0 {
		t.Fatalf("overflow: %+v, %v", list, err)
	}
	if share.entriesRead > limit+1 {
		t.Fatalf("read %d entries of an over-limit directory, want at most %d", share.entriesRead, limit+1)
	}
}

// A probe tells a missing object from an unreadable one by IsNotExist, so a
// missing object must report it on every remote provider (#900).
func TestBoundedMetadataStatMissingObject(t *testing.T) {
	t.Parallel()
	open := map[string]func(t *testing.T, root string) Adapter{
		"sftp": func(t *testing.T, root string) Adapter { return startSFTP458Server(t).adapter(t, root) },
		"smb": func(t *testing.T, _ string) Adapter {
			a, _, _ := newFakeSMB(t, "")
			return a
		},
	}
	for name, provider := range open {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			probe := newMetadataAdapter(provider(t, t.TempDir()), Options{MetadataProbeLimit: 1, MetadataProbeContext: t.Context()})
			if _, err := probe.Stat("_vault/repo.json"); !IsNotExist(err) {
				t.Fatalf("missing object: %v", err)
			}
		})
	}
}

// stallingConn passes traffic until stall is closed, then blocks every read
// until the conn is closed: a server that stops answering mid-session.
type stallingConn struct {
	net.Conn
	stall   chan struct{}
	reached chan struct{} // closed once a request arrives after the stall
	once    sync.Once
}

func (c *stallingConn) Read(p []byte) (int, error) {
	select {
	case <-c.stall:
		buf := make([]byte, 1)
		for {
			// Wait for the client to give up; a closed pipe ends the read.
			if _, err := c.Conn.Read(buf); err != nil {
				return 0, err
			}
			c.once.Do(func() { close(c.reached) })
		}
	default:
		return c.Conn.Read(p)
	}
}

// closeCountingConn records when the client side of the transport is closed.
type closeCountingConn struct {
	net.Conn
	closed chan struct{}
	once   sync.Once
}

func (c *closeCountingConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// A probe Stat against an SFTP server that stops answering must end when the
// probe context does, and close its connection, so a timed-out Disaster
// Recovery check cannot leave a goroutine and a socket behind (#900).
func TestBoundedMetadataSFTPStatEndsWithProbeContext(t *testing.T) {
	t.Parallel()
	cPipe, sPipe := net.Pipe()
	stalled := &stallingConn{Conn: sPipe, stall: make(chan struct{}), reached: make(chan struct{})}
	server, err := sftp.NewServer(stalled)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve() }()
	t.Cleanup(func() { _ = server.Close(); _ = sPipe.Close() })
	client := &closeCountingConn{Conn: cPipe, closed: make(chan struct{})}
	sc, err := sftp.NewClientPipe(client, client, sftpClientOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	adapter := &SFTPAdapter{
		config: SFTPConfig{BasePath: "/"},
		pool: newSFTPPool(1, func() (sftpConn, error) {
			return &sftpConnection{sftp: sc, netConn: client}, nil
		}),
	}
	ctx, cancel := context.WithCancel(t.Context())
	probe := newMetadataAdapter(adapter, Options{MetadataProbeLimit: 1, MetadataProbeContext: ctx})
	close(stalled.stall)

	done := make(chan error, 1)
	go func() {
		_, err := probe.Stat("_vault/repo.json")
		done <- err
	}()
	<-stalled.reached
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Stat after the probe ended = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stat kept running after the probe context ended")
	}
	select {
	case <-client.closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the probe's connection was left open")
	}
}

// stallingSMBShare is a share on a server that stopped answering: Stat,
// Statfs and Umount wait for the request context, as go-smb2 does once
// WithContext binds one; without it they never return.
type stallingSMBShare struct {
	*fakeSMBShare
	ctx     context.Context
	reached chan struct{}
}

func (s *stallingSMBShare) withContext(ctx context.Context) smbShare {
	return &stallingSMBShare{fakeSMBShare: s.fakeSMBShare, ctx: ctx, reached: s.reached}
}

func (s *stallingSMBShare) Stat(string) (os.FileInfo, error) {
	return nil, s.stall()
}

func (s *stallingSMBShare) Statfs(string) (smb2.FileFsInfo, error) {
	return nil, s.stall()
}

// stall signals that a request was sent and waits for an answer that never
// comes: only the bound request context ends it.
func (s *stallingSMBShare) stall() error {
	close(s.reached)
	if s.ctx == nil {
		select {} // an unbound request is never answered
	}
	<-s.ctx.Done()
	return s.ctx.Err()
}

// Umount on a share with no context waits for an answer that never comes.
func (s *stallingSMBShare) Umount() error {
	if s.ctx == nil {
		select {}
	}
	return s.fakeSMBShare.Umount()
}

// The SMB probe Stat is bound to the probe context too, and the session it
// opened is closed when it ends (#900).
func TestBoundedMetadataSMBStatEndsWithProbeContext(t *testing.T) {
	t.Parallel()
	a, share, sess := newFakeSMB(t, "")
	stalling := &stallingSMBShare{fakeSMBShare: share, reached: make(chan struct{})}
	a.connectFn = func() (smbShare, smbSession, error) { return stalling, sess, nil }
	ctx, cancel := context.WithCancel(t.Context())
	probe := newMetadataAdapter(a, Options{MetadataProbeLimit: 1, MetadataProbeContext: ctx})

	done := make(chan error, 1)
	go func() {
		_, err := probe.Stat("_vault/repo.json")
		done <- err
	}()
	<-stalling.reached
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Stat after the probe ended = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stat kept running after the probe context ended")
	}
	if share.umounts != 1 || sess.logoffs != 1 {
		t.Fatalf("session left open: umounts=%d logoffs=%d", share.umounts, sess.logoffs)
	}
}
