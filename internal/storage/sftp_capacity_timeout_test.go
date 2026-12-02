package storage

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func startStallingSFTPServer(t *testing.T) (port int, fingerprint string) {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("host key: %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("host signer: %v", err)
	}

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if c.User() == sftp458User && string(pw) == sftp458Password {
				return nil, nil
			}
			return nil, errors.New("denied")
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { _ = c.Close() }()
				_, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for newCh := range chans {
					if newCh.ChannelType() != "session" {
						_ = newCh.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := newCh.Accept()
					if err != nil {
						continue
					}
					wg.Add(1)
					go func() {
						defer wg.Done()
						defer func() { _ = ch.Close() }()
						for req := range chReqs {
							ok := req.Type == "subsystem" && len(req.Payload) > 4 && string(req.Payload[4:]) == "sftp"
							_ = req.Reply(ok, nil)
							if !ok {
								continue
							}
							// Complete SFTP v3 handshake (SSH_FXP_INIT -> SSH_FXP_VERSION),
							// then stall on all subsequent SFTP requests (e.g., StatVFS).
							var hdr [4]byte
							if _, err := io.ReadFull(ch, hdr[:]); err != nil {
								return
							}
							pktLen := binary.BigEndian.Uint32(hdr[:])
							if pktLen > 1024 {
								return
							}
							payload := make([]byte, pktLen)
							if _, err := io.ReadFull(ch, payload); err != nil {
								return
							}
							// SSH_FXP_VERSION (type 2, version 3)
							resp := []byte{0, 0, 0, 5, 2, 0, 0, 0, 3}
							if _, err := ch.Write(resp); err != nil {
								return
							}
							<-stop
							return
						}
					}()
				}
			}()
		}
	}()

	t.Cleanup(func() {
		close(stop)
		_ = ln.Close()
		wg.Wait()
	})

	sum := sha256.Sum256(hostSigner.PublicKey().Marshal())
	return ln.Addr().(*net.TCPAddr).Port, "SHA256:" + hex.EncodeToString(sum[:])
}

func TestSFTPGetCapacityRespectsContextDeadline(t *testing.T) {
	t.Parallel()
	port, fp := startStallingSFTPServer(t)

	adapter, err := NewSFTPAdapter(SFTPConfig{
		Host:               "127.0.0.1",
		Port:               port,
		User:     sftp458User,
		Password: sftp458Password,
		HostKey:  fp,
		BasePath: "/",
	})
	if err != nil {
		t.Fatalf("NewSFTPAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = adapter.GetCapacity(ctx)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("GetCapacity err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("GetCapacity took %v to abort after deadline, want <= 3s", elapsed)
	}
}

func TestSFTPGetCapacityClearsDeadlineOnSuccess(t *testing.T) {
	t.Parallel()
	srv := startSFTP458Server(t)
	adapter, err := NewSFTPAdapter(SFTPConfig{
		Host:               "127.0.0.1",
		Port:               srv.port,
		User:     sftp458User,
		Password: sftp458Password,
		HostKey:  srv.fingerprint,
		BasePath: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewSFTPAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := adapter.GetCapacity(ctx); err != nil {
		t.Fatalf("GetCapacity: %v", err)
	}
	// Verify the pooled connection remains usable even after ctx is cancelled.
	cancel()
	if err := adapter.TestConnection(); err != nil {
		t.Fatalf("TestConnection after GetCapacity: %v", err)
	}
}
