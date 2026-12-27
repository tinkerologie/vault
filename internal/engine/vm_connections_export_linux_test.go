package engine

import (
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	libvirt "github.com/digitalocean/go-libvirt"
)

// FakeHypervisor is the libvirt the connection tests in package engine_test
// run Vault against. It counts the connections Vault opens and closes.
type FakeHypervisor struct {
	Refuse    error // connecting fails
	MuteList  bool  // details of a listed VM never arrive
	MuteCheck bool  // deleting a checkpoint never ends
	ListErr   error // listing the VMs fails
	BackupErr error // starting the backup job fails
	DefineErr error // defining a restored VM fails
	// HangOnce makes the first request to start a backup job or to define a
	// restored VM block until Vault closes its connection.
	HangOnce bool
	// Hung receives a value when that request blocks.
	Hung chan struct{}
	hung atomic.Bool

	Attempts, Opened, Closed, CheckpointsDeleted atomic.Int64
}

// countedSock is one fake connection; only its first Close counts.
type countedSock struct {
	net.Conn
	once sync.Once
	gone chan struct{}
	host *FakeHypervisor
}

func (s *countedSock) Close() error {
	err := net.ErrClosed
	s.once.Do(func() {
		s.host.Closed.Add(1)
		close(s.gone)
		err = nil
	})
	return err
}

var backupTargetRE = regexp.MustCompile(`<target file="([^"]+)"`)

// Install makes Vault connect to the fake for the rest of the test. The host
// has one shut-off VM, vm1, whose only disk is a file in a temporary folder.
func (f *FakeHypervisor) Install(t *testing.T) {
	t.Helper()
	fastVMPolling(t, time.Minute)
	oldGrace, oldList, oldProbe, oldCheckpoint := vmAbortGrace, vmListTimeout, vmProbeTimeout, vmCheckpointTimeout
	vmAbortGrace = 10 * time.Millisecond
	if f.MuteList {
		vmListTimeout, vmProbeTimeout = 10*time.Millisecond, 10*time.Millisecond
	}
	if f.MuteCheck {
		vmCheckpointTimeout = 10 * time.Millisecond
	}
	t.Cleanup(func() {
		vmAbortGrace, vmListTimeout, vmProbeTimeout, vmCheckpointTimeout = oldGrace, oldList, oldProbe, oldCheckpoint
	})
	f.Hung = make(chan struct{}, 1)

	disk := filepath.Join(t.TempDir(), "vdisk1.img")
	writeTestFile(t, disk, "diskdata")
	xml := testDomainXML("raw", "", disk)

	withConnectLibvirt(t, func(*url.URL) (net.Conn, libvirtClient, error) {
		f.Attempts.Add(1)
		if f.Refuse != nil {
			return nil, nil, f.Refuse
		}
		f.Opened.Add(1)
		sock := &countedSock{gone: make(chan struct{}), host: f}
		// answer blocks like go-libvirt does while a call has no reply.
		answer := func(err error) error {
			if f.HangOnce && f.hung.CompareAndSwap(false, true) {
				f.Hung <- struct{}{}
				<-sock.gone
				return errors.New("connection lost")
			}
			return err
		}
		return sock, &fakeLibvirt{
			ConnectListAllDomainsFn: func() ([]libvirt.Domain, uint32, error) {
				return []libvirt.Domain{{Name: "vm1"}}, 1, f.ListErr
			},
			DomainGetStateFn: func(libvirt.Domain) (int32, int32, error) {
				if f.MuteList {
					<-sock.gone
					return 0, 0, errors.New("connection lost")
				}
				return int32(libvirt.DomainShutoff), 0, nil
			},
			DomainGetXMLDescFn: xmlReturning(xml),
			DomainBackupBeginFn: func(_ libvirt.Domain, backupXML string) error {
				if err := answer(f.BackupErr); err != nil {
					return err
				}
				return os.WriteFile(backupTargetRE.FindStringSubmatch(backupXML)[1], []byte("diskdata"), 0o600)
			},
			DomainCheckpointDeleteFn: func(libvirt.DomainCheckpoint) error {
				if f.MuteCheck {
					<-sock.gone
					return errors.New("connection lost")
				}
				f.CheckpointsDeleted.Add(1)
				return nil
			},
			DomainDefineXMLFlagsFn: func(string) (libvirt.Domain, error) {
				return libvirt.Domain{Name: "vm1"}, answer(f.DefineErr)
			},
		}, nil
	})
}

// CheckReleased fails the test unless want connections were opened and all of
// them are closed. A negative want accepts any number above zero.
func (f *FakeHypervisor) CheckReleased(t *testing.T, want int64) {
	t.Helper()
	opened, closed := f.Opened.Load(), f.Closed.Load()
	if opened != closed || (want >= 0 && opened != want) || (want < 0 && opened == 0) {
		t.Fatalf("libvirt connections: opened %d, closed %d, want %d of each", opened, closed, want)
	}
}
