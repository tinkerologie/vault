package storage

import (
	"context"
	"errors"
	"sync"
)

// errSFTPPoolClosed is returned by get when the pool has been closed.
var errSFTPPoolClosed = errors.New("sftp: connection pool closed")

type sftpConn interface {
	Close() error
}

type sftpPool struct {
	dial        func() (sftpConn, error)
	dialContext func(context.Context) (sftpConn, error)
	sem         chan struct{}
	mu          sync.Mutex
	idle        []sftpConn
	active      map[sftpConn]struct{}
	closed      bool
	done        chan struct{} // closed by closeAll to unblock waiters in get
}

func newSFTPPool(size int, dial func() (sftpConn, error)) *sftpPool {
	if size < 1 {
		size = 1
	}
	return &sftpPool{
		dial:   dial,
		sem:    make(chan struct{}, size),
		active: make(map[sftpConn]struct{}),
		done:   make(chan struct{}),
	}
}

func newSFTPPoolContext(size int, dialContext func(context.Context) (sftpConn, error)) *sftpPool {
	p := newSFTPPool(size, nil)
	p.dialContext = dialContext
	return p
}

// get borrows a connection, blocking until a slot frees. It returns
// errSFTPPoolClosed if the pool is closed while waiting (or already closed),
// so a backup whose adapter is torn down on cancellation does not block forever.
func (p *sftpPool) get() (sftpConn, error) {
	return p.getContext(context.Background())
}

// getContext borrows a connection while honoring ctx cancellation.
func (p *sftpPool) getContext(ctx context.Context) (sftpConn, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Fast-path: if the pool is already closed, don't even try to acquire the
	// semaphore. This makes get() deterministically return an error when called
	// after closeAll(), regardless of whether a semaphore slot is free.
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.done:
		return nil, errSFTPPoolClosed
	default:
	}
	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.done:
		return nil, errSFTPPoolClosed
	}
	if err := ctx.Err(); err != nil {
		<-p.sem
		return nil, err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		<-p.sem
		return nil, errSFTPPoolClosed
	}
	if n := len(p.idle); n > 0 {
		c := p.idle[n-1]
		p.idle = p.idle[:n-1]
		p.active[c] = struct{}{}
		p.mu.Unlock()
		return c, nil
	}
	p.mu.Unlock()
	var c sftpConn
	var err error
	if p.dialContext != nil {
		c, err = p.dialContext(ctx)
	} else {
		c, err = p.dial()
	}
	if err != nil {
		<-p.sem
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		<-p.sem
		_ = c.Close()
		return nil, err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		<-p.sem
		_ = c.Close()
		return nil, errSFTPPoolClosed
	}
	p.active[c] = struct{}{}
	p.mu.Unlock()
	return c, nil
}

func (p *sftpPool) put(c sftpConn, opErr error) {
	defer func() { <-p.sem }()
	if c == nil {
		return
	}
	p.mu.Lock()
	delete(p.active, c)
	if p.closed {
		p.mu.Unlock()
		return
	}
	if opErr != nil {
		p.mu.Unlock()
		_ = c.Close()
		return
	}
	p.idle = append(p.idle, c)
	p.mu.Unlock()
}

// closeAll closes the pool: it signals waiters via done (once), then closes all
// idle and active connections. Idempotent.
func (p *sftpPool) closeAll() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	close(p.done)
	toClose := make([]sftpConn, 0, len(p.idle)+len(p.active))
	toClose = append(toClose, p.idle...)
	for c := range p.active {
		toClose = append(toClose, c)
	}
	p.idle = nil
	p.active = nil
	p.mu.Unlock()
	for _, c := range toClose {
		_ = c.Close()
	}
}
