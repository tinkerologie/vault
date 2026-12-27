//go:build linux

package engine

import (
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	libvirt "github.com/digitalocean/go-libvirt"
	"github.com/digitalocean/go-libvirt/socket/dialers"
	"github.com/tinkerologie/vault/internal/ctxutil"
)

// libvirtClient lists exactly the go-libvirt RPCs the VM engine issues. The
// real *libvirt.Libvirt satisfies it (asserted below); the interface exists
// only so tests can substitute an in-memory fake for the hypervisor.
type libvirtClient interface {
	Disconnect() error
	ConnectListAllDomains(needResults int32, flags libvirt.ConnectListAllDomainsFlags) ([]libvirt.Domain, uint32, error)
	DomainLookupByName(name string) (libvirt.Domain, error)
	DomainGetState(dom libvirt.Domain, flags uint32) (int32, int32, error)
	DomainGetXMLDesc(dom libvirt.Domain, flags libvirt.DomainXMLFlags) (string, error)
	DomainGetInfo(dom libvirt.Domain) (uint8, uint64, uint64, uint16, uint64, error)
	DomainDefineXMLFlags(xml string, flags libvirt.DomainDefineFlags) (libvirt.Domain, error)
	DomainCreate(dom libvirt.Domain) error
	DomainCreateWithFlags(dom libvirt.Domain, flags uint32) (libvirt.Domain, error)
	DomainResume(dom libvirt.Domain) error
	DomainShutdownFlags(dom libvirt.Domain, flags libvirt.DomainShutdownFlagValues) error
	DomainDestroy(dom libvirt.Domain) error
	DomainUndefine(dom libvirt.Domain) error
	DomainUndefineFlags(dom libvirt.Domain, flags libvirt.DomainUndefineFlagsValues) error
	DomainHasManagedSaveImage(dom libvirt.Domain, flags uint32) (int32, error)
	DomainManagedSaveRemove(dom libvirt.Domain, flags uint32) error
	DomainCheckpointLookupByName(dom libvirt.Domain, name string, flags uint32) (libvirt.DomainCheckpoint, error)
	DomainCheckpointCreateXML(dom libvirt.Domain, xmlDesc string, flags uint32) (libvirt.DomainCheckpoint, error)
	DomainCheckpointDelete(cp libvirt.DomainCheckpoint, flags libvirt.DomainCheckpointDeleteFlags) error
	DomainBackupBegin(dom libvirt.Domain, backupXML string, checkpointXML libvirt.OptString, flags libvirt.DomainBackupBeginFlags) error
	DomainGetJobStats(dom libvirt.Domain, flags libvirt.DomainGetJobStatsFlags) (int32, []libvirt.TypedParam, error)
	DomainAbortJob(dom libvirt.Domain) error
	DomainGetBlockJobInfo(dom libvirt.Domain, path string, flags uint32) (int32, int32, uint64, uint64, uint64, error)
	DomainBlockJobAbort(dom libvirt.Domain, path string, flags libvirt.DomainBlockJobAbortFlags) error
	DomainBlockCommit(dom libvirt.Domain, disk string, base, top libvirt.OptString, bandwidth uint64, flags libvirt.DomainBlockCommitFlags) error
	QEMUDomainAgentCommand(dom libvirt.Domain, cmd string, timeout int32, flags uint32) (libvirt.OptString, error)
	DomainInterfaceAddresses(dom libvirt.Domain, source uint32, flags uint32) ([]libvirt.DomainInterface, error)
}

var _ libvirtClient = (*libvirt.Libvirt)(nil)

// connectLibvirt is the constructor newVMHandler and reconnectIfAborted use to
// reach the hypervisor. Production always calls dialLibvirt; it is a variable
// only so tests can return a fake client instead of touching a real libvirtd.
var connectLibvirt = func(uri *url.URL) (net.Conn, libvirtClient, error) {
	sock, conn, err := dialLibvirt(uri)
	if err != nil {
		return nil, nil, err
	}
	return sock, conn, nil
}

// VMHandler implements Handler for libvirt-managed virtual machines.
type VMHandler struct {
	conn libvirtClient
	// sock is the socket conn backs. libvirt.Libvirt keeps its own copy
	// private and only exposes Disconnect, which is a *graceful* close: it
	// sends a ConnectClose RPC and waits for the reply. That is useless when
	// the daemon has stopped replying, which is precisely when we need to
	// break the connection (issue #265). Holding the socket lets us close it
	// outright, which never blocks.
	sock net.Conn
	// mu guards conn/sock/aborted, which the abort goroutine and the
	// reconnect path both touch while the run's own goroutine is using conn.
	mu      sync.Mutex
	aborted bool
}

// libvirtConnectTimeout bounds the connect handshake. ConnectToURI performs
// RPC initialisation synchronously with no deadline of its own, so a libvirtd
// that accepts the socket but never answers would hang the constructor — and
// with it the whole run, before any abort guard is installed (issue #265).
const libvirtConnectTimeout = 30 * time.Second

// dialLibvirt opens a bounded connection to the local hypervisor and returns
// both the socket and the client, so callers keep the net.Conn needed to force
// the connection down later.
func dialLibvirt(uri *url.URL) (net.Conn, *libvirt.Libvirt, error) {
	// Dial the socket ourselves rather than using libvirt.ConnectToURI, which
	// hides the net.Conn. Everything else is what ConnectToURI does.
	sock, err := dialers.NewLocal().Dial()
	if err != nil {
		return nil, nil, err
	}
	conn, err := openLibvirt(sock, uri, libvirtConnectTimeout)
	if err != nil {
		return nil, nil, err
	}
	return sock, conn, nil
}

// openLibvirt performs the connect handshake on sock within timeout, and
// closes sock if that fails.
func openLibvirt(sock net.Conn, uri *url.URL, timeout time.Duration) (*libvirt.Libvirt, error) {
	// Close the socket rather than set a read deadline on it: go-libvirt's
	// reader takes an expired deadline for a temporary error and reads again at
	// once, so the handshake would never end and would use a whole CPU core
	// (#1070).
	expiry := time.AfterFunc(timeout, func() { _ = sock.Close() })
	conn := libvirt.NewWithDialer(dialers.NewAlreadyConnected(sock))
	err := conn.ConnectToURI(libvirt.RemoteURI(uri))
	if !expiry.Stop() {
		return nil, fmt.Errorf("libvirt did not answer within %s", timeout)
	}
	if err != nil {
		_ = sock.Close()
		return nil, err
	}
	return conn, nil
}

// newVMHandler creates a new VMHandler connected to the local QEMU hypervisor.
// Only WithVMHandler calls it, because it also closes the handler.
func newVMHandler() (*VMHandler, error) {
	uri, err := url.Parse(string(libvirt.QEMUSystem))
	if err != nil {
		return nil, fmt.Errorf("parsing libvirt URI: %w", err)
	}
	sock, conn, err := connectLibvirt(uri)
	if err != nil {
		return nil, fmt.Errorf("connecting to libvirt: %w", err)
	}
	return &VMHandler{conn: conn, sock: sock}, nil
}

// libvirtDisconnectTimeout bounds the graceful ConnectClose handshake before
// Close falls back to breaking the socket. Short on purpose: this runs only on
// teardown, where the connection is finished with either way.
const libvirtDisconnectTimeout = 5 * time.Second

// Close disconnects from libvirt. Safe to call on a nil receiver.
//
// Disconnect is graceful — it sends ConnectClose and waits on an unbounded
// response channel — so calling it and *then* closing the socket means the
// force-close this type holds the socket for (see the struct comment, issue
// #265) is unreachable in exactly the case it exists for: libvirtd accepted the
// connection and stopped replying. A deferred Close on the adaptive-probe path
// holds the global run mutex, so an unbounded wait there wedges every later
// backup. The handshake is therefore bounded, and the socket is closed either
// way — which also unblocks the pending RPC, so the goroutine does not leak.
func (h *VMHandler) Close() error {
	if h == nil || h.conn == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- h.conn.Disconnect() }()

	var err error
	select {
	case err = <-done:
	case <-time.After(libvirtDisconnectTimeout):
		log.Printf("engine/vm: libvirt disconnect did not return within %s — forcing socket close", libvirtDisconnectTimeout)
	}

	// Always drop the socket: Disconnect can fail, hang up early, or (above)
	// never return, and the fd must not be leaked either way.
	if h.sock != nil {
		if cerr := h.sock.Close(); err == nil && !errors.Is(cerr, net.ErrClosed) {
			err = cerr
		}
	}
	return err
}

// vmListTimeout bounds ListItems. Its callers have no way to cancel it, so a
// libvirtd that stops answering would keep the call and its connection forever.
var vmListTimeout = time.Minute

// vmProbeTimeout bounds ProbeActivity, which a backup waits for with the Runner's
// lock held. vmCheckpointTimeout bounds DeleteCheckpoint, for which QEMU can have to
// merge a dirty bitmap of each disk. Variables only so that tests can shorten them.
var (
	vmProbeTimeout      = time.Minute
	vmCheckpointTimeout = 5 * time.Minute
)

// ListItems enumerates all libvirt domains as BackupItems.
func (h *VMHandler) ListItems() ([]BackupItem, error) {
	ctx, cancel := context.WithTimeout(context.Background(), vmListTimeout)
	defer cancel()
	stopAbort := h.abortLibvirtOnCancel(ctx, 0)
	items, err := h.listDomains()
	stopAbort()
	// A domain that could not be read is listed without its details, so a lost
	// connection shows only here.
	if h.aborted {
		return nil, fmt.Errorf("listing domains: libvirt did not answer within %s", vmListTimeout)
	}
	return items, err
}

func (h *VMHandler) listDomains() ([]BackupItem, error) {
	domains, _, err := h.conn.ConnectListAllDomains(1, libvirt.ConnectListDomainsActive|libvirt.ConnectListDomainsInactive)
	if err != nil {
		return nil, fmt.Errorf("listing domains: %w", err)
	}

	items := make([]BackupItem, 0, len(domains))
	for _, dom := range domains {
		state, _, _ := h.conn.DomainGetState(dom, 0)

		stateStr := domainStateString(libvirt.DomainState(state))

		// Detect disk format so the job wizard can offer only the backup types
		// the VM actually supports (incremental/differential need qcow2 disks).
		// Read the persistent (inactive) config so the result is stable
		// regardless of running state or in-flight snapshots. Any failure
		// degrades to a conservative "unknown"/not-incremental result rather
		// than failing the whole listing.
		diskFormat, supportsIncremental := "unknown", false
		if xmlDesc, xmlErr := h.conn.DomainGetXMLDesc(dom, libvirt.DomainXMLInactive); xmlErr != nil {
			log.Printf("engine/vm: disk-format detection for %q: reading domain XML: %v", dom.Name, xmlErr)
		} else if disks, _, parseErr := parseDomainDisksWithTargets(xmlDesc); parseErr != nil {
			log.Printf("engine/vm: disk-format detection for %q: parsing disks: %v", dom.Name, parseErr)
		} else {
			diskFormat, supportsIncremental = summariseDiskFormat(disks)
		}

		items = append(items, BackupItem{
			Name: dom.Name,
			Type: "vm",
			Settings: map[string]any{
				"uuid":                 formatDomainUUID(dom.UUID),
				"state":                stateStr,
				"disk_format":          diskFormat,
				"supports_incremental": supportsIncremental,
			},
		})
	}

	return items, nil
}

// Backup performs a backup of a virtual machine to destDir. It honours
// the optional settings:
//   - backup_type: "full" (default), "incremental", or "differential"
//   - parent_checkpoint: name of a previously created libvirt checkpoint to
//     use as the basis for an incremental backup. Ignored for full backups.
//   - backup_run_id: numeric run id used to derive a unique checkpoint name.
//
// On success, BackupResult.Meta carries:
//   - vm_checkpoint: name of the libvirt checkpoint created by this backup
//   - vm_backup_type: the actual type performed (may differ from requested
//     when a fallback to full was needed)
func (h *VMHandler) Backup(ctx context.Context, item BackupItem, destDir string, progress ProgressFunc) (*BackupResult, error) {
	result := &BackupResult{ItemName: item.Name, Meta: map[string]any{}}

	// A cancelled run must actually end, even if libvirt has stopped
	// answering (issue #265). stopAbort is idempotent: teardown disarms it
	// early so the socket cannot be pulled out from under the cleanup that
	// brings the guest back up.
	stopAbort := h.abortLibvirtOnCancel(ctx, vmAbortGrace)
	defer stopAbort()

	if err := os.MkdirAll(destDir, 0755); err != nil {
		return nil, fmt.Errorf("creating dest dir: %w", err)
	}

	// Resolve requested backup type and any parent checkpoint.
	requestedType, _ := item.Settings["backup_type"].(string)
	if requestedType == "" {
		requestedType = "full"
	}
	parentCheckpoint, _ := item.Settings["parent_checkpoint"].(string)

	progress(item.Name, 5, "looking up domain")
	dom, err := h.conn.DomainLookupByName(item.Name)
	if err != nil {
		return nil, fmt.Errorf("looking up domain %s: %w", item.Name, err)
	}

	state, _, err := h.conn.DomainGetState(dom, 0)
	if err != nil {
		return nil, fmt.Errorf("getting domain state: %w", err)
	}
	stateValue := libvirt.DomainState(state)

	progress(item.Name, 10, "loading domain XML")
	inactiveXMLDesc, err := h.conn.DomainGetXMLDesc(dom, libvirt.DomainXMLSecure|libvirt.DomainXMLInactive)
	if err != nil {
		return nil, fmt.Errorf("getting inactive domain XML: %w", err)
	}

	diskXMLFlags := libvirt.DomainXMLSecure
	if libvirtDomainIsShutOff(stateValue) {
		diskXMLFlags |= libvirt.DomainXMLInactive
	}

	liveXMLDesc := inactiveXMLDesc
	if !libvirtDomainIsShutOff(stateValue) {
		liveXMLDesc, err = h.conn.DomainGetXMLDesc(dom, libvirt.DomainXMLSecure)
		if err != nil {
			return nil, fmt.Errorf("getting live domain XML: %w", err)
		}
	}

	diskXMLDesc := selectBackupDiskXML(stateValue, liveXMLDesc, inactiveXMLDesc)

	inventory, err := parseDomainDiskInventory(diskXMLDesc)
	if err != nil {
		return nil, fmt.Errorf("parsing domain XML: %w", err)
	}
	disks, nvramPath := inventory.Disks, inventory.NVRAMPath

	log.Printf("engine/vm: %s (state=%s) disk inventory: %d eligible %s, %d skipped %s",
		item.Name, domainStateString(stateValue), len(disks), describeDomainDisks(disks),
		len(inventory.Skipped), formatSkippedDomainDisks(inventory.Skipped))
	if len(disks) == 0 && len(inventory.Skipped) > 0 {
		// Backing up nothing while disks exist would be a silent data-loss
		// trap: the run would "succeed" with only domain XML and metadata.
		return nil, fmt.Errorf("VM %s has no file-backed disks the backup job can handle; skipped disks: %s", item.Name, formatSkippedDomainDisks(inventory.Skipped))
	}

	cleanDisks, err := h.cleanStaleSnapshots(ctx, item.Name, dom, disks, progress)
	if err != nil {
		return nil, fmt.Errorf("cleaning stale snapshots: %w", err)
	}
	if !sameDomainDisks(disks, cleanDisks) {
		diskXMLDesc, err = h.conn.DomainGetXMLDesc(dom, diskXMLFlags)
		if err != nil {
			return nil, fmt.Errorf("refreshing domain XML after cleanup: %w", err)
		}
		disks = cleanDisks
		_, nvramPath, err = parseDomainDisksWithTargets(diskXMLDesc)
		if err != nil {
			return nil, fmt.Errorf("re-parsing live domain XML after cleanup: %w", err)
		}
	}

	// Save domain XML.
	progress(item.Name, 15, "saving domain XML")
	xmlDesc, err := h.conn.DomainGetXMLDesc(dom, libvirt.DomainXMLSecure|libvirt.DomainXMLInactive)
	if err != nil {
		return nil, fmt.Errorf("getting inactive domain XML: %w", err)
	}
	xmlDesc, err = stripDomainBackingStores(xmlDesc)
	if err != nil {
		return nil, fmt.Errorf("sanitizing domain XML: %w", err)
	}
	xmlPath := filepath.Join(destDir, "domain.xml")
	if err := os.WriteFile(xmlPath, []byte(xmlDesc), 0644); err != nil {
		return nil, fmt.Errorf("writing domain XML: %w", err)
	}
	result.Files = append(result.Files, backupFileInfo(xmlPath))

	progress(item.Name, 18, "saving VM metadata")
	metadataPath, err := writeVMBackupMetadata(destDir, domainStateString(stateValue), item.Settings)
	if err != nil {
		return nil, fmt.Errorf("writing VM metadata: %w", err)
	}
	result.Files = append(result.Files, backupFileInfo(metadataPath))

	// Decide the actual backup type. Incremental/differential requires a
	// parent checkpoint that libvirt still knows about and that disks are
	// qcow2-format. Otherwise fall back to full.
	actualType := requestedType
	if actualType != "full" {
		switch {
		case parentCheckpoint == "":
			log.Printf("engine/vm: no parent checkpoint recorded for VM %s — falling back to full", item.Name)
			actualType = "full"
		case !h.checkpointExists(dom, parentCheckpoint):
			log.Printf("engine/vm: parent checkpoint %q not found for VM %s — falling back to full", parentCheckpoint, item.Name)
			actualType = "full"
			parentCheckpoint = ""
		case !allDisksQcow2(disks):
			log.Printf("engine/vm: VM %s has non-qcow2 disks; libvirt incremental backup unsupported — falling back to full", item.Name)
			actualType = "full"
			parentCheckpoint = ""
		}
	}
	if actualType == "full" {
		parentCheckpoint = ""
	}

	// Fail fast when the staging dir cannot hold the disks about to be
	// copied — a mid-copy out-of-space failure on a 100 GB+ VM wastes hours
	// and has historically destabilised the daemon (issue #239). Checked
	// after the fallback decision so an incremental that degrades to a full
	// is covered too; delta sizes are unpredictable, so only fulls are
	// checked.
	if actualType == "full" {
		if err := checkStagingSpaceForDisks(destDir, item.Name, disks); err != nil {
			return nil, err
		}
	}

	// For libvirt-checkpoint based incremental we ignore the file-mtime gate
	// and let libvirt's persistent dirty bitmap drive the per-disk delta.
	// Differential and incremental are equivalent at the engine layer; the
	// runner controls *which* parent checkpoint they reference.
	copyDisks := disks
	if actualType == "full" {
		// Legacy file-mtime based filtering remains as a no-op for full
		// backups — preserved here for parity with previous behaviour.
		changedSince, hasChangedSince := parseChangedSince(item.Settings)
		if hasChangedSince {
			copyDisks, err = filterChangedDomainDisks(ctx, disks, changedSince)
			if err != nil {
				return nil, fmt.Errorf("filtering changed disks: %w", err)
			}
		}
	}

	// Determine backup mode.
	backupMode, _ := item.Settings["backup_mode"].(string)
	if backupMode == "" {
		if stateValue == libvirt.DomainRunning || stateValue == libvirt.DomainPaused {
			backupMode = "snapshot"
		} else {
			backupMode = "cold"
		}
	}

	// Decide whether the output disks must be qcow2. Incremental backup
	// output is always qcow2 (libvirt requirement). Full backups keep the
	// original format unless the source is qcow2 (in which case we keep
	// qcow2 for chain extensibility).
	forceQcow2 := actualType != "full"

	var artifacts []vmBackupArtifact
	checkpointName := ""
	if len(copyDisks) > 0 {
		backupDom, restoreDomainState, err := h.prepareDomainForBackup(ctx, item.Name, dom, stateValue, backupMode, ColdShutdownPolicyFromSettings(item.Settings), progress)
		if err != nil {
			return nil, err
		}

		// Teardown restores the guest's power state and must survive
		// cancellation, so it disarms the socket abort first and reconnects
		// if the abort already fired. Otherwise aborting a wedged call would
		// leave the guest paused or off — the exact fault of issue #265.
		finishDomainState := func() error {
			return h.runCleanupBounded(stopAbort, restoreDomainState)
		}

		artifacts, err = h.backupDisks(ctx, backupDom, item.Name, copyDisks, destDir, parentCheckpoint, forceQcow2, progress, result)
		if err != nil {
			if restoreErr := finishDomainState(); restoreErr != nil {
				return nil, fmt.Errorf("%v; restoring domain state: %w", err, restoreErr)
			}
			return nil, err
		}

		// Create the checkpoint while the backup domain is still active —
		// libvirt rejects checkpoint creation against an inactive domain.
		// We use backupDom which is the live (paused) handle; the persistent
		// bitmap is recorded against the underlying qcow2 files.
		checkpointName = h.deriveCheckpointName(item)
		if err := h.createBackupCheckpoint(backupDom, checkpointName, parentCheckpoint, copyDisks, progress); err != nil {
			log.Printf("engine/vm: warning: creating checkpoint %q for VM %s: %v", checkpointName, item.Name, err)
			checkpointName = ""
		}

		if err := finishDomainState(); err != nil {
			return nil, fmt.Errorf("restoring domain state: %w", err)
		}
	} else {
		progress(item.Name, 80, "no VM disks selected for backup")
	}

	// Copy NVRAM file if present. NVRAM is small and not part of incremental
	// chain, so we always copy it for both full and incremental backups so
	// each restore point is self-contained for the firmware variables.
	if nvramPath != "" {
		if _, err := os.Stat(nvramPath); err == nil {
			progress(item.Name, 90, "copying NVRAM")
			nvramDest := filepath.Join(destDir, filepath.Base(nvramPath))
			if err := copyFileWithProgress(ctx, nvramPath, nvramDest, func(copied int64) {
				progress(item.Name, 92, fmt.Sprintf("copying NVRAM: %s", humanizeBytes(float64(copied))))
			}); err != nil {
				return nil, fmt.Errorf("copying NVRAM: %w", err)
			}
			result.Files = append(result.Files, backupFileInfo(nvramDest))
		}
	}

	// Persist chain info into vm_meta.json.
	if err := updateVMBackupMetadata(destDir, func(m *vmBackupMetadata) {
		m.BackupType = actualType
		m.Checkpoint = checkpointName
		m.ParentCheckpoint = parentCheckpoint
		m.Disks = make([]vmDiskMeta, 0, len(artifacts))
		for _, a := range artifacts {
			m.Disks = append(m.Disks, vmDiskMeta{
				Target:     a.Disk.Target,
				BackupFile: a.BackupFile,
				Format:     a.Format,
			})
		}
	}); err != nil {
		log.Printf("engine/vm: warning: updating VM metadata for %s: %v", item.Name, err)
	}

	result.Meta["vm_checkpoint"] = checkpointName
	result.Meta["vm_backup_type"] = actualType
	if parentCheckpoint != "" {
		result.Meta["vm_parent_checkpoint"] = parentCheckpoint
	}

	progress(item.Name, 100, "backup complete")
	result.Success = true
	return result, nil
}

// deriveCheckpointName returns a deterministic, unique checkpoint name based
// on the run id (preferred) or a timestamp fallback.
func (h *VMHandler) deriveCheckpointName(item BackupItem) string {
	if v, ok := item.Settings["backup_run_id"]; ok {
		switch typed := v.(type) {
		case int64:
			if typed > 0 {
				return fmt.Sprintf("vault-run-%d", typed)
			}
		case int:
			if typed > 0 {
				return fmt.Sprintf("vault-run-%d", typed)
			}
		case float64:
			if typed > 0 {
				return fmt.Sprintf("vault-run-%d", int64(typed))
			}
		case string:
			s := strings.TrimSpace(typed)
			if s != "" && s != "0" {
				return fmt.Sprintf("vault-run-%s", s)
			}
		}
	}
	return fmt.Sprintf("vault-%s", time.Now().UTC().Format("20060102-150405"))
}

// checkpointExists returns true if the named libvirt checkpoint is currently
// known to libvirt for the given domain. An RPC error is treated as
// "not found" so callers can fall back to a full backup.
func (h *VMHandler) checkpointExists(dom libvirt.Domain, name string) bool {
	if name == "" {
		return false
	}
	_, err := h.conn.DomainCheckpointLookupByName(dom, name, 0)
	return err == nil
}

// createBackupCheckpoint creates a new libvirt checkpoint after a successful
// backup so it can serve as the basis for the next incremental/differential
// backup.
func (h *VMHandler) createBackupCheckpoint(dom libvirt.Domain, name, parent string, disks []domainDisk, progress ProgressFunc) error {
	if name == "" {
		return nil
	}
	desc := "Vault backup checkpoint"
	if parent != "" {
		desc = "Vault incremental backup checkpoint (parent: " + parent + ")"
	}
	xmlDesc, err := buildCheckpointXML(name, desc, disks)
	if err != nil {
		return err
	}
	progress("", 95, "recording libvirt checkpoint")
	if _, err := h.conn.DomainCheckpointCreateXML(dom, xmlDesc, 0); err != nil {
		return fmt.Errorf("creating checkpoint %s: %w", name, err)
	}
	return nil
}

// DeleteCheckpoint removes a libvirt checkpoint and its dirty bitmaps.
// Used by the runner during retention cleanup so old checkpoints don't
// accumulate in the qcow2 file.
func (h *VMHandler) DeleteCheckpoint(domainName, checkpointName string) error {
	if checkpointName == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), vmCheckpointTimeout)
	defer cancel()
	stopAbort := h.abortLibvirtOnCancel(ctx, 0)
	err := h.deleteCheckpoint(domainName, checkpointName)
	stopAbort()
	if h.aborted {
		return fmt.Errorf("deleting checkpoint %s: libvirt did not answer within %s", checkpointName, vmCheckpointTimeout)
	}
	return err
}

func (h *VMHandler) deleteCheckpoint(domainName, checkpointName string) error {
	dom, err := h.conn.DomainLookupByName(domainName)
	if err != nil {
		if isLibvirtNoDomainError(err) {
			return nil
		}
		return fmt.Errorf("looking up domain %s: %w", domainName, err)
	}
	cp, err := h.conn.DomainCheckpointLookupByName(dom, checkpointName, 0)
	if err != nil {
		// Treat "not found" as success (idempotent delete).
		return nil
	}
	if err := h.conn.DomainCheckpointDelete(cp, 0); err != nil {
		return fmt.Errorf("deleting checkpoint %s: %w", checkpointName, err)
	}
	return nil
}

func (h *VMHandler) backupDisks(ctx context.Context, dom libvirt.Domain, name string, disks []domainDisk, destDir, parentCheckpoint string, forceQcow2 bool, progress ProgressFunc, result *BackupResult) ([]vmBackupArtifact, error) {
	backupXML, artifacts, err := buildBackupXMLWithParent(destDir, disks, parentCheckpoint, forceQcow2)
	if err != nil {
		return nil, fmt.Errorf("building backup XML: %w", err)
	}

	progress(name, 25, "starting libvirt backup job")
	log.Printf("engine/vm: %s starting backup job (parentCheckpoint=%q forceQcow2=%v): %s", name, parentCheckpoint, forceQcow2, backupXML)
	if err := h.conn.DomainBackupBegin(dom, backupXML, nil, 0); err != nil {
		return nil, fmt.Errorf("starting backup job: %w", err)
	}

	if err := h.waitForBackupCompletion(ctx, dom, name, artifacts, progress); err != nil {
		return nil, err
	}

	for _, artifact := range artifacts {
		result.Files = append(result.Files, backupFileInfo(artifact.TargetPath))
	}

	return artifacts, nil
}

// Restore restores a VM from a backup directory.
//
// If item.Settings["restore_destination"] is set, disk images and NVRAM
// are restored under that base directory instead of their original paths,
// and the domain XML is rewritten to reference the new locations.
func (h *VMHandler) Restore(ctx context.Context, item BackupItem, sourceDir string, progress ProgressFunc) error {
	// Same unbounded-RPC exposure as Backup — a restore stops an existing
	// domain and waits on libvirt the same way (issue #265). The stop function
	// is kept, not discarded: cleanup after a failed start has to hand the
	// connection over the same way a backup's teardown does, or it runs
	// against the socket the abort just closed.
	stopAbort := h.abortLibvirtOnCancel(ctx, vmAbortGrace)
	defer stopAbort()

	progress(item.Name, 5, "reading domain XML")

	expectation, isReviewed := ctx.Value(vmExpectationKey{}).(vmRestoreExpectation)
	var plan *vmRestorePlan
	var metadata vmBackupMetadata
	if isReviewed {
		xmlData, rawMetadata, artifacts, err := readApprovedVMSource(sourceDir)
		if err != nil {
			return ErrVMReviewedEffectsChanged
		}
		destination, _ := item.Settings["restore_destination"].(string)
		reviewed, digest, err := h.reviewVMRestore(ctx, item.Name, destination, xmlData, rawMetadata, artifacts, expectation.Key)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || !hmac.Equal([]byte(digest), []byte(expectation.Digest)) {
			return ErrVMReviewedEffectsChanged
		}
		plan, metadata = reviewed.Plan, reviewed.Meta
	} else {
		var err error
		plan, metadata, err = manualVMRestorePlan(item, sourceDir)
		if err != nil {
			return err
		}
	}

	readiness, _ := ctx.Value(vmReadinessKey{}).(*VMReadinessResult)
	if readiness != nil && metadata.RestoreVerify.Mode != vmRestoreVerifyModeRunning {
		readiness.GuestCheck = metadata.RestoreVerify.Mode
		readiness.GuestOutcome = "not_attempted"
		readiness.TCPPort = metadata.RestoreVerify.TCPPort
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := h.reconcileExistingDomainForRestore(ctx, item.Name, progress); err != nil {
		return fmt.Errorf("cleaning up existing domain: %w", err)
	}

	// Copy disk files back.
	progress(item.Name, 20, "restoring disk images")
	totalDisks := len(plan.Disks)
	// Disk-copy progress across every disk against their combined size (#456).
	var disksTotal, disksDone int64
	for _, disk := range plan.Disks {
		if fi, err := os.Stat(filepath.Join(sourceDir, disk.BackupFile)); err == nil {
			disksTotal += fi.Size()
		}
	}
	for i, disk := range plan.Disks {
		if err := ctx.Err(); err != nil {
			return err
		}
		pct := 20 + (i*50)/max(totalDisks, 1)
		srcFile := filepath.Join(sourceDir, disk.BackupFile)
		if _, err := os.Stat(srcFile); err != nil {
			if isReviewed {
				return fmt.Errorf("staged disk became unavailable: %w", err)
			}
			continue // legacy restores can omit a disk without a backup file
		}

		if !restorePathSafe(disk.TargetPath) || strings.Contains(disk.TargetPath, "../") || strings.Contains(disk.TargetPath, "..\\") {
			return fmt.Errorf("validating disk target path %q: unsafe path", disk.TargetPath)
		}
		targetPath, err := normalizeVMDiskTarget(disk.TargetPath)
		if err != nil {
			return fmt.Errorf("validating disk target path %q: %w", disk.TargetPath, err)
		}

		progress(item.Name, pct, fmt.Sprintf("restoring disk %d/%d", i+1, totalDisks))
		if err := mkdirRestored(filepath.Dir(targetPath), 0755); err != nil {
			return fmt.Errorf("creating dir for disk %s: %w", targetPath, err)
		}
		var copiedThisDisk int64
		if err := copyFileWithProgress(ctx, srcFile, targetPath, func(copied int64) {
			copiedThisDisk = copied
			ReportDetail(ctx, item.Name, ProgressDetail{
				Phase: PhaseProcessing, BytesDone: disksDone + copied, BytesTotal: disksTotal,
				FilesDone: int64(i), FilesTotal: int64(totalDisks),
			})
			progress(item.Name, pct, fmt.Sprintf("restoring disk %d/%d: %s", i+1, totalDisks, humanizeBytes(float64(copied))))
		}); err != nil {
			return fmt.Errorf("restoring disk %s: %w", targetPath, err)
		}
		disksDone += copiedThisDisk
		ReportDetail(ctx, item.Name, ProgressDetail{
			Phase: PhaseProcessing, BytesDone: disksDone, BytesTotal: disksTotal,
			FilesDone: int64(i + 1), FilesTotal: int64(totalDisks),
		})
	}

	// Restore NVRAM if present.
	if plan.NVRAMBackupFile != "" {
		nvramSrc := filepath.Join(sourceDir, plan.NVRAMBackupFile)
		if _, err := os.Stat(nvramSrc); err == nil {
			if !restorePathSafe(plan.NVRAMTargetPath) || strings.Contains(plan.NVRAMTargetPath, "../") || strings.Contains(plan.NVRAMTargetPath, "..\\") {
				return fmt.Errorf("validating NVRAM target path %q: unsafe path", plan.NVRAMTargetPath)
			}
			nvramTargetPath, err := normalizeVMNVRAMTarget(plan.NVRAMTargetPath)
			if err != nil {
				return fmt.Errorf("validating NVRAM target path %q: %w", plan.NVRAMTargetPath, err)
			}

			progress(item.Name, 80, "restoring NVRAM")
			if err := mkdirRestored(filepath.Dir(nvramTargetPath), 0755); err != nil {
				return fmt.Errorf("creating NVRAM dir: %w", err)
			}
			if err := copyFile(ctx, nvramSrc, nvramTargetPath); err != nil {
				return fmt.Errorf("restoring NVRAM: %w", err)
			}
		} else if isReviewed {
			return fmt.Errorf("staged NVRAM became unavailable: %w", err)
		}
	}

	// Define domain from (possibly rewritten) XML.
	progress(item.Name, 90, "defining domain")
	dom, err := h.conn.DomainDefineXMLFlags(plan.DomainXML, 0)
	if err != nil {
		return fmt.Errorf("defining domain: %w", err)
	}

	if metadata.startAfterRestore() {
		startedRestoreDomain := false
		cleanupRestoreStartFailure := func(restoreErr error) error {
			if !startedRestoreDomain {
				return restoreErr
			}

			// Teardown must complete even when the restore was cancelled —
			// use a fresh context, not the (possibly cancelled) run ctx.
			cleanupErr := h.runCleanupBounded(stopAbort, func() error {
				// Resolve strictly here, with no fallback to the captured
				// handle: this path goes on to stop a VM, and doing that
				// through a handle belonging to a replaced connection is
				// worse than reporting that cleanup could not run.
				d, err := h.conn.DomainLookupByName(item.Name)
				if err != nil {
					return fmt.Errorf("looking up restored VM for cleanup: %w", err)
				}
				// Check the real state first. The start is treated as
				// possibly-applied (see below), so the guest may never have
				// come up — and asking a stopped domain to stop turns a clear
				// failure into a confusing compound one.
				state, _, err := h.conn.DomainGetState(d, 0)
				if err != nil {
					return fmt.Errorf("checking restored VM state: %w", err)
				}
				if libvirtDomainIsShutOff(libvirt.DomainState(state)) {
					return nil
				}
				return h.stopStartedRestoreDomain(context.Background(), d, item.Name)
			})
			if cleanupErr != nil {
				if readiness != nil {
					readiness.CleanupStop = "failed"
				}
				return fmt.Errorf("%w; cleanup started restored VM: %v", restoreErr, cleanupErr)
			}
			if readiness != nil {
				readiness.CleanupStop = "passed"
			}

			return restoreErr
		}

		progress(item.Name, 95, "starting restored VM")
		// Set before the call, not after: if the request reached libvirtd but
		// the reply never came back — exactly what the socket abort produces —
		// the guest can be running even though this returns an error. Assuming
		// it did not start would leave an unverified VM running. Cleanup reads
		// the actual state, so a start that truly never happened costs nothing.
		startedRestoreDomain = true
		if err := h.conn.DomainCreate(dom); err != nil {
			if readiness != nil {
				readiness.Startup = "failed"
			}
			return cleanupRestoreStartFailure(fmt.Errorf("starting restored VM: %w", err))
		}
		if readiness != nil {
			readiness.Startup = "passed"
		}
		if _, err := h.waitForLibvirtDomainRunning(ctx, dom, item.Name, 2*time.Minute); err != nil {
			if readiness != nil {
				readiness.Running = "failed"
			}
			return cleanupRestoreStartFailure(fmt.Errorf("verifying restored VM is running: %w", err))
		}
		if readiness != nil {
			readiness.Running = "passed"
		}
		if err := h.verifyRestoredVMReady(ctx, dom, item.Name, metadata.RestoreVerify, progress); err != nil {
			if readiness != nil && readiness.GuestCheck != "" {
				readiness.GuestOutcome = "failed"
			}
			return cleanupRestoreStartFailure(fmt.Errorf("verifying restored VM readiness: %w", err))
		}
		if readiness != nil && readiness.GuestCheck != "" {
			readiness.GuestOutcome = "passed"
		}
		progress(item.Name, 99, "verified restored VM running")
	}

	progress(item.Name, 100, "restore complete")
	return nil
}

func manualVMRestorePlan(item BackupItem, sourceDir string) (*vmRestorePlan, vmBackupMetadata, error) {
	xmlPath := filepath.Join(sourceDir, "domain.xml")
	xmlData, err := os.ReadFile(xmlPath) // #nosec G304 — xmlPath is sourceDir + fixed filename "domain.xml"
	if err != nil {
		return nil, vmBackupMetadata{}, fmt.Errorf("reading domain XML: %w", err)
	}

	metadata, err := readVMRestoreMetadata(sourceDir)
	if errors.Is(err, os.ErrNotExist) {
		metadata.RestoreVerify.Mode = vmRestoreVerifyModeRunning
	} else if err != nil {
		return nil, vmBackupMetadata{}, fmt.Errorf("reading VM metadata: %w", err)
	}

	restoreDest, _ := item.Settings["restore_destination"].(string)
	if restoreDest != "" {
		if !restorePathSafe(restoreDest) || strings.Contains(restoreDest, "../") || strings.Contains(restoreDest, "..\\") {
			return nil, vmBackupMetadata{}, fmt.Errorf("suspicious vm restore destination %q", restoreDest)
		}
		normalizedRestoreDest, err := normalizeRestorePath(restoreDest)
		if err != nil {
			return nil, vmBackupMetadata{}, err
		}
		restoreDest = normalizedRestoreDest
	}
	plan, err := buildVMRestorePlan(xmlData, restoreDest)
	if err != nil {
		return nil, vmBackupMetadata{}, fmt.Errorf("building restore plan: %w", err)
	}
	if err := normalizeVMRestorePlan(plan); err != nil {
		return nil, vmBackupMetadata{}, fmt.Errorf("validating restore plan: %w", err)
	}
	return plan, metadata, nil
}

func (h *VMHandler) reconcileExistingDomainForRestore(ctx context.Context, name string, progress ProgressFunc) error {
	dom, err := h.conn.DomainLookupByName(name)
	if err != nil {
		if isLibvirtNoDomainError(err) {
			return nil
		}
		return fmt.Errorf("looking up existing domain %s: %w", name, err)
	}

	progress(name, 10, "cleaning up existing domain")
	state, _, err := h.conn.DomainGetState(dom, 0)
	if err != nil {
		return fmt.Errorf("getting existing domain state: %w", err)
	}
	stateValue := libvirt.DomainState(state)

	if !libvirtDomainIsShutOff(stateValue) {
		progress(name, 12, "stopping existing domain")
		shutdownErr := h.conn.DomainShutdownFlags(dom, libvirt.DomainShutdownDefault)
		var waitErr error
		if shutdownErr == nil {
			stateValue, waitErr = h.waitForLibvirtDomainShutOff(ctx, dom, name, vmShutdownTimeout)
		}
		force, fatal := escalateToForceStop(ctx.Err(), shutdownErr, waitErr, libvirtDomainIsShutOff(stateValue))
		if fatal != nil {
			return fatal
		}

		if force {
			progress(name, 14, "forcing existing domain stop")
			// Via destroyDomainWithRetry, not DomainDestroy directly: a cancel
			// can still arrive between the decision above and the call (the
			// progress callback alone is a window), and the helper re-checks
			// the context before issuing anything. It also brings the D-state
			// retry this path previously lacked, so a qemu process still
			// flushing to fuse-backed storage no longer fails the restore.
			if err := h.destroyDomainWithRetry(ctx, dom, name); err != nil {
				if shutdownErr != nil {
					return fmt.Errorf("stopping existing domain: shutdown failed: %v; destroy failed: %w", shutdownErr, err)
				}
				return fmt.Errorf("forcing existing domain stop: %w", err)
			}

			if _, err := h.waitForLibvirtDomainShutOff(ctx, dom, name, 30*time.Second); err != nil {
				return err
			}
		}
	}

	progress(name, 16, "removing existing domain definition")
	hasManagedSave, err := h.conn.DomainHasManagedSaveImage(dom, 0)
	if err != nil {
		return fmt.Errorf("checking managed save: %w", err)
	}
	if hasManagedSave != 0 {
		if err := h.conn.DomainManagedSaveRemove(dom, 0); err != nil {
			return fmt.Errorf("removing managed save: %w", err)
		}
	}

	if err := h.libvirtUndefineDomain(dom); err != nil {
		return fmt.Errorf("undefining existing domain %s: %w", name, err)
	}

	return nil
}

func (h *VMHandler) stopStartedRestoreDomain(ctx context.Context, dom libvirt.Domain, name string) error {
	shutdownErr := h.conn.DomainShutdownFlags(dom, libvirt.DomainShutdownDefault)
	if shutdownErr == nil {
		if _, err := h.waitForLibvirtDomainShutOff(ctx, dom, name, 30*time.Second); err == nil {
			return nil
		} else {
			shutdownErr = err
		}
	} else if isLibvirtNoDomainError(shutdownErr) {
		return nil
	}

	destroyErr := h.conn.DomainDestroy(dom)
	if destroyErr != nil && !isLibvirtNoDomainError(destroyErr) {
		if shutdownErr != nil {
			return fmt.Errorf("shutdown failed: %v; destroy failed: %w", shutdownErr, destroyErr)
		}
		return fmt.Errorf("destroy failed: %w", destroyErr)
	}

	if _, err := h.waitForLibvirtDomainShutOff(ctx, dom, name, 30*time.Second); err != nil && !isLibvirtNoDomainError(err) {
		if shutdownErr != nil {
			return fmt.Errorf("shutdown failed: %v; post-destroy wait failed: %w", shutdownErr, err)
		}
		return fmt.Errorf("post-destroy wait failed: %w", err)
	}

	return nil
}

func (h *VMHandler) waitForLibvirtDomainShutOff(ctx context.Context, dom libvirt.Domain, name string, timeout time.Duration) (libvirt.DomainState, error) {
	return waitForShutOff(ctx, func() (libvirt.DomainState, error) {
		state, _, err := h.conn.DomainGetState(dom, 0)
		return libvirt.DomainState(state), err
	}, name, timeout)
}

func (h *VMHandler) waitForLibvirtDomainRunning(ctx context.Context, dom libvirt.Domain, name string, timeout time.Duration) (libvirt.DomainState, error) {
	deadline := time.Now().Add(timeout)
	for {
		state, _, err := h.conn.DomainGetState(dom, 0)
		if err != nil {
			return libvirt.DomainNostate, fmt.Errorf("getting domain state: %w", err)
		}

		stateValue := libvirt.DomainState(state)
		if stateValue == libvirt.DomainRunning {
			return stateValue, nil
		}
		if time.Now().After(deadline) {
			return stateValue, fmt.Errorf("waiting for domain %s to reach running state: timed out with state %s", name, domainStateString(stateValue))
		}

		if err := ctxutil.Sleep(ctx, vmShutdownPollInterval); err != nil {
			return stateValue, err
		}
	}
}

// vmAbortGrace is how long a cancelled run is given to unwind on its own
// before the libvirt socket is dropped.
//
// The clock starts at cancellation, but the cold-backup teardown deliberately
// runs on a fresh context and only begins once the cancelled call has
// returned — it can then retry a stuck destroy for the full vmShutdownTimeout.
// So the budget has to cover "in-flight call returns" plus a whole teardown,
// and cutting a legitimate teardown short would leave the guest down, the very
// outcome issue #265 is about. This is a last resort for an unresponsive
// daemon, where waiting 15 minutes instead of 6 costs nothing next to the
// forever it replaces, so the margin is deliberately generous.
var vmAbortGrace = 15 * time.Minute

// abortLibvirtOnCancel forces in-flight libvirt RPCs to fail once ctx has been
// cancelled and the grace period has elapsed. It returns a stop function the
// caller defers.
//
// go-libvirt waits for the daemon's reply on a channel with no deadline (the
// local dialer's timeout covers the dial only), so a libvirtd that accepts a
// request and never answers blocks the caller forever. No ctx-aware poll loop
// can escape that: the block is inside the RPC, not between polls. The run
// then never returns, the stall watchdog's cancel has nothing to act on, the
// job row stays "running" for hours and only a daemon restart clears it
// (issue #265).
//
// Closing the socket makes go-libvirt's listen goroutine observe the loss and
// fail every pending reply channel, so the blocked call returns an error and
// the run unwinds. Note this closes h.sock directly rather than calling
// Disconnect: Disconnect sends a ConnectClose RPC and waits for the answer, so
// against a daemon that has stopped answering it would hang in exactly the
// same way as the call it is trying to rescue.
//
// ponytail: abort at the connection, not per call — bounding each of the ~50
// RPC call sites individually buys the same guarantee for a far larger diff.
func (h *VMHandler) abortLibvirtOnCancel(ctx context.Context, grace time.Duration) func() {
	done := make(chan struct{})
	// settled closes once the goroutine has either stood down or finished
	// aborting. stopAbort waits on it so a caller that disarms the abort can
	// never observe "not aborted" moments before the socket is pulled: without
	// that handshake, teardown could check h.aborted while the goroutine had
	// already committed to closing, then start work on a socket about to
	// vanish — the very race the abort/reconnect pair exists to prevent.
	settled := make(chan struct{})
	var once sync.Once
	go func() {
		defer close(settled)
		select {
		case <-done:
			return
		case <-ctx.Done():
		}
		select {
		case <-done:
		case <-time.After(grace):
			log.Printf("engine/vm: a libvirt call is still outstanding %s after its work was cancelled or timed out — closing the libvirt socket to unblock it", grace)
			h.mu.Lock()
			sock, aborted := h.sock, h.sock != nil
			h.aborted = aborted
			h.mu.Unlock()
			if sock == nil {
				return
			}
			if err := sock.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				log.Printf("engine/vm: closing the libvirt socket: %v", err)
			}
		}
	}()
	// Idempotent: callers disarm it early, before teardown, and again via defer.
	// Returns only once the goroutine has settled, so h.aborted is final by the
	// time the caller reads it.
	return func() {
		once.Do(func() { close(done) })
		<-settled
	}
}

// vmTeardownAbortGrace bounds cleanup that runs after the run's own abort
// guard has been disarmed. Cleanup deliberately uses background contexts so a
// cancelled run cannot skip it — which also means nothing else can interrupt
// it, and a destroy may legitimately retry for vmShutdownTimeout before the
// restart. This leaves comfortable room above that while still guaranteeing
// the run ends.
const vmTeardownAbortGrace = 10 * time.Minute

// runCleanupBounded hands the connection over from the run to its cleanup.
//
// It disarms the run's abort guard (waiting for it to settle, so the abort
// state is final), reconnects if that guard already fired, then runs cleanup
// under a fresh guard of its own. Without the fresh guard, disarming would
// leave cleanup — the code that puts a guest back the way it found it —
// exposed to the same deadline-free RPCs the guard exists for, and a libvirtd
// that stops replying mid-teardown would wedge the run with the guest down
// (issue #265).
//
// Contract for callers: reconnecting replaces h.conn, so a cleanup closure
// must re-resolve any libvirt.Domain handle by name (lookupDomainFresh)
// rather than using one captured before this call.
func (h *VMHandler) runCleanupBounded(stopAbort func(), cleanup func() error) error {
	stopAbort()
	if _, err := h.reconnectIfAborted(); err != nil {
		return err
	}
	// Already-cancelled context: abortLibvirtOnCancel starts its grace timer
	// at cancellation, so this bounds cleanup to vmTeardownAbortGrace from now.
	expired, startGrace := context.WithCancel(context.Background())
	startGrace()
	stopCleanupAbort := h.abortLibvirtOnCancel(expired, vmTeardownAbortGrace)
	defer stopCleanupAbort()
	return cleanup()
}

// lookupDomainFresh re-resolves a domain by its name, which is stable across
// reconnects. Falls back to the caller's existing handle when the lookup
// fails, so this can never make teardown worse than it already was.
func (h *VMHandler) lookupDomainFresh(name string, fallback libvirt.Domain) libvirt.Domain {
	d, err := h.conn.DomainLookupByName(name)
	if err != nil {
		return fallback
	}
	return d
}

// reconnectIfAborted re-establishes the libvirt connection when the abort path
// has closed the socket, reporting whether it had to.
//
// Teardown after a cancelled cold backup still has real work to do — destroy
// the paused session and bring the guest back up — and it runs on the same
// handler whose socket the abort may have just dropped. Without this, aborting
// a wedged RPC would itself leave the VM paused or powered off, which is the
// very failure #265 is about.
func (h *VMHandler) reconnectIfAborted() (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.aborted {
		return false, nil
	}

	uri, err := url.Parse(string(libvirt.QEMUSystem))
	if err != nil {
		return true, fmt.Errorf("parsing libvirt URI: %w", err)
	}
	sock, conn, err := connectLibvirt(uri)
	if err != nil {
		return true, fmt.Errorf("reconnecting to libvirt after abort: %w", err)
	}
	h.sock, h.conn, h.aborted = sock, conn, false
	log.Printf("engine/vm: reconnected to libvirt after aborting a stuck call")
	return true, nil
}

func (h *VMHandler) libvirtUndefineDomain(dom libvirt.Domain) error {
	attempts := []libvirt.DomainUndefineFlagsValues{
		libvirt.DomainUndefineManagedSave | libvirt.DomainUndefineSnapshotsMetadata | libvirt.DomainUndefineCheckpointsMetadata | libvirt.DomainUndefineNvram,
		libvirt.DomainUndefineSnapshotsMetadata | libvirt.DomainUndefineCheckpointsMetadata | libvirt.DomainUndefineNvram,
		libvirt.DomainUndefineSnapshotsMetadata | libvirt.DomainUndefineNvram,
		libvirt.DomainUndefineSnapshotsMetadata | libvirt.DomainUndefineCheckpointsMetadata,
		libvirt.DomainUndefineSnapshotsMetadata,
		libvirt.DomainUndefineNvram,
		0,
	}

	var lastErr error
	for _, flags := range attempts {
		var err error
		if flags == 0 {
			err = h.conn.DomainUndefine(dom)
		} else {
			err = h.conn.DomainUndefineFlags(dom, flags)
		}
		if err == nil {
			return nil
		}
		lastErr = err
	}

	return lastErr
}

func isLibvirtNoDomainError(err error) bool {
	var libvirtErr libvirt.Error
	return errors.As(err, &libvirtErr) && libvirtErr.Code == uint32(libvirt.ErrNoDomain)
}

// destroyDomainWithRetry tears down a domain, retrying while the qemu process
// is stuck in uninterruptible IO — after a large backup the process can sit in
// D-state flushing dirty pages to fuse-backed storage, so libvirt's kill wait
// times out with "Failed to terminate process ... with SIGKILL: Device or
// resource busy" even though the process exits once the flush completes.
func (h *VMHandler) destroyDomainWithRetry(ctx context.Context, dom libvirt.Domain, name string) error {
	// Refuse to start a forced destroy against an already-cancelled context, so
	// a cancel racing the shutdown deadline cannot still hard-stop a running
	// guest. Teardown callers deliberately pass context.Background(), which is
	// never cancelled, so their cleanup is unaffected.
	deadline := time.Now().Add(vmShutdownTimeout)
	for {
		// Re-checked every iteration, not just on entry: the retry loop can
		// run for the full vmShutdownTimeout, and a cancel arriving mid-loop
		// must stop it issuing further destroys. Teardown callers deliberately
		// pass context.Background(), which is never cancelled, so their
		// cleanup is unaffected.
		if err := ctx.Err(); err != nil {
			return err
		}
		err := h.conn.DomainDestroy(dom)
		if err == nil || isLibvirtNoDomainError(err) {
			return nil
		}

		// The kill may have landed despite the error — check whether the
		// domain is already gone or shut off before retrying.
		state, _, stateErr := h.conn.DomainGetState(dom, 0)
		if stateErr != nil {
			if isLibvirtNoDomainError(stateErr) {
				return nil
			}
		} else if libvirtDomainIsShutOff(libvirt.DomainState(state)) {
			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("destroying domain %s: giving up after %s: %w", name, vmShutdownTimeout, err)
		}
		log.Printf("engine/vm: destroying domain %s: %v — retrying", name, err)
		if serr := ctxutil.Sleep(ctx, vmShutdownPollInterval); serr != nil {
			return fmt.Errorf("destroying domain %s: %w", name, serr)
		}
	}
}

// libvirtColdDomain adapts a libvirt domain to coldShutdownDomain.
type libvirtColdDomain struct {
	h    *VMHandler
	dom  libvirt.Domain
	name string
}

func (d libvirtColdDomain) Shutdown() error {
	return d.h.conn.DomainShutdownFlags(d.dom, libvirt.DomainShutdownDefault)
}

func (d libvirtColdDomain) State() (libvirt.DomainState, error) {
	state, _, err := d.h.conn.DomainGetState(d.dom, 0)
	return libvirt.DomainState(state), err
}

func (d libvirtColdDomain) Destroy(ctx context.Context) error {
	return d.h.destroyDomainWithRetry(ctx, d.dom, d.name)
}

func (d libvirtColdDomain) Resume() error { return d.h.conn.DomainResume(d.dom) }
func (d libvirtColdDomain) Create() error { return d.h.conn.DomainCreate(d.dom) }

// prepareDomainForBackup normalizes the domain into a libvirt state that can
// run DomainBackupBegin while preserving the caller-visible power state as
// closely as possible.
//
// libvirt backup jobs require an active domain. For cold backups of guests that
// are already shut off, or of running guests that we intentionally stop first,
// we start a temporary paused boot session, run the backup job against that
// paused VM, then tear the session back down. Guests that were already paused
// can use their existing paused state directly without another reboot cycle.
func (h *VMHandler) prepareDomainForBackup(ctx context.Context, name string, dom libvirt.Domain, state libvirt.DomainState, backupMode string, shutdown ColdShutdownPolicy, progress ProgressFunc) (libvirt.Domain, func() error, error) {
	if libvirtDomainIsShutOff(state) {
		progress(name, 20, "starting domain paused for backup")
		backupDom, err := h.conn.DomainCreateWithFlags(dom, uint32(libvirt.DomainStartPaused))
		if err != nil {
			return libvirt.Domain{}, nil, fmt.Errorf("starting domain paused for backup: %w", err)
		}

		return backupDom, func() error {
			// Re-resolve by name: runCleanupBounded may have reconnected
			// before invoking this, which invalidates handles taken earlier.
			backupDom = h.lookupDomainFresh(name, backupDom)
			// Teardown must complete even after cancellation — fresh context.
			return h.destroyDomainWithRetry(context.Background(), backupDom, name)
		}, nil
	}

	if state == libvirt.DomainPaused && backupMode == "cold" {
		progress(name, 20, "using existing paused domain for cold backup")
		return dom, func() error { return nil }, nil
	}

	if backupMode != "cold" {
		return dom, func() error { return nil }, nil
	}

	if err := coldStopDomain(ctx, libvirtColdDomain{h: h, dom: dom, name: name}, name, shutdown, progress); err != nil {
		return libvirt.Domain{}, nil, err
	}

	progress(name, 24, "starting paused backup session")
	backupDom, err := h.conn.DomainCreateWithFlags(dom, uint32(libvirt.DomainStartPaused))
	if err != nil {
		return libvirt.Domain{}, nil, fmt.Errorf("starting paused domain for cold backup: %w", err)
	}

	return backupDom, func() error {
		// Re-resolve by name first: if the abort path dropped the socket and
		// the caller reconnected, handles taken earlier belong to a connection
		// that no longer exists. The name is the stable identity here.
		backupDom = h.lookupDomainFresh(name, backupDom)
		dom = h.lookupDomainFresh(name, dom)

		// Teardown must complete even after cancellation — fresh context.
		//
		// The restart is attempted even when the session teardown fails. A
		// failed destroy used to return here, which left the guest powered
		// off indefinitely: the operator's VM was down for hours with the
		// job still showing "running" and nothing in the log saying why
		// (issue #265). Both errors are reported so a restart that also
		// fails is visible rather than silent.
		var destroyErr error
		if err := h.destroyDomainWithRetry(context.Background(), backupDom, name); err != nil {
			destroyErr = fmt.Errorf("stopping paused backup session: %w", err)
			log.Printf("engine/vm: %s: %v — still attempting to restart the guest", name, destroyErr)
		}
		// Bring the guest back. When the teardown failed the backup session
		// is usually still active and paused: DomainCreate would only report
		// "domain is already active" and leave the guest paused, which to
		// the operator is exactly as down as powered off. Resume that
		// instead, and fall back to a normal start otherwise.
		var restartErr error
		state, _, stateErr := h.conn.DomainGetState(dom, 0)
		switch {
		case stateErr == nil && libvirt.DomainState(state) == libvirt.DomainPaused:
			if err := h.conn.DomainResume(dom); err != nil {
				restartErr = fmt.Errorf("resuming domain after cold backup: %w", err)
			}
		default:
			if err := h.conn.DomainCreate(dom); err != nil {
				restartErr = fmt.Errorf("restarting domain after cold backup: %w", err)
			}
		}
		if restartErr != nil {
			log.Printf("engine/vm: %s: %v — the guest is left down", name, restartErr)
		}
		return errors.Join(destroyErr, restartErr)
	}, nil
}

func (h *VMHandler) waitForBackupCompletion(ctx context.Context, dom libvirt.Domain, name string, artifacts []vmBackupArtifact, progress ProgressFunc) error {
	// Idle timeout, not a wall-clock deadline: a very large VM (100 GB+)
	// legitimately copies for many hours, so the clock resets whenever the
	// libvirt job reports forward progress. Only a job that stops moving for
	// this long is aborted (issue #239).
	const idleTimeout = 30 * time.Minute
	// The job can vanish without a completed-stats record (libvirt reports
	// that as a successful query with job type DomainJobNone — see issue
	// #160). Give the artifacts a few polls to appear before concluding the
	// job died without producing them.
	const vanishedGraceAttempts = 5

	// Durable milestone trail: a very large VM copies for hours with no log
	// output at all, so a later failure is undiagnosable from the diagnostics
	// bundle (issue #242). Log a coarse heartbeat instead of per-poll spam.
	const milestoneInterval = 5 * time.Minute
	started := time.Now()
	lastMilestone := time.Now()

	vanishedPolls := 0
	lastActivity := time.Now()
	lastProgressSig := ""
	for {
		// Cancellation (operator Cancel or stall watchdog) must stop the
		// libvirt push-mode job itself — otherwise the hypervisor keeps
		// writing into a staging dir the runner is about to delete (#171).
		if ctxErr := ctx.Err(); ctxErr != nil {
			log.Printf("engine/vm: backup for %s cancelled — aborting libvirt backup job", name)
			h.abortBackupJobWithRetry(dom, name)
			return ctxErr
		}
		jobType, params, err := h.conn.DomainGetJobStats(dom, 0)
		if err != nil {
			done, jobErr := h.vanishedBackupJobOutcome(dom, name, artifacts)
			if done {
				if jobErr == nil {
					progress(name, 85, "backup job completed")
				}
				return jobErr
			}
			vanishedPolls++
			if vanishedPolls >= vanishedGraceAttempts {
				return fmt.Errorf("getting backup job stats: %w; %s", err, describeMissingBackupArtifacts(artifacts))
			}
		} else {
			typeValue := libvirt.DomainJobType(jobType)
			switch typeValue {
			case libvirt.DomainJobCompleted, libvirt.DomainJobFailed, libvirt.DomainJobCancelled:
				if jobErr := backupJobError(typeValue, params); jobErr != nil {
					log.Printf("engine/vm: backup job for %s ended, type=%s, params=%+v", name, typeValue, params)
					return jobErr
				}
				return nil
			case libvirt.DomainJobNone:
				done, jobErr := h.vanishedBackupJobOutcome(dom, name, artifacts)
				if done {
					if jobErr == nil {
						progress(name, 85, "backup job completed")
					}
					return jobErr
				}
				vanishedPolls++
				if vanishedPolls >= vanishedGraceAttempts {
					return fmt.Errorf("backup job for %s ended without a completion record; %s", name, describeMissingBackupArtifacts(artifacts))
				}
			default:
				vanishedPolls = 0
				pct := backupProgressPercent(params)
				msg := backupProgressMessage(params)
				if done, total, ok := backupProgressBytes(params); ok {
					ReportDetail(ctx, name, ProgressDetail{Phase: PhaseProcessing, BytesDone: done, BytesTotal: total})
				}
				if sig := fmt.Sprintf("%d|%s", pct, msg); sig != lastProgressSig {
					lastProgressSig = sig
					lastActivity = time.Now()
				}
				if time.Since(lastMilestone) >= milestoneInterval {
					lastMilestone = time.Now()
					log.Printf("engine/vm: %s backup progress: %d%% (%s), elapsed=%s",
						name, pct, msg, time.Since(started).Round(time.Second))
				}
				progress(name, pct, msg)
			}
		}

		if time.Since(lastActivity) > idleTimeout {
			// Abort the in-flight libvirt job before returning — otherwise
			// the hypervisor keeps writing into a staging dir the runner is
			// about to tear down (same hazard as cancellation, #171).
			log.Printf("engine/vm: backup for %s made no progress for %s — aborting libvirt backup job", name, idleTimeout)
			h.abortBackupJobWithRetry(dom, name)
			return fmt.Errorf("waiting for backup completion: no progress for %s", idleTimeout)
		}

		_ = ctxutil.Sleep(ctx, vmShutdownPollInterval) // cancellation handled at loop top
	}
}

// abortBackupJobWithRetry tries to stop the in-flight libvirt job before the
// caller tears down domain state and the runner deletes the staging dir — a
// still-running job would keep writing into the path being removed (#171).
// Abort can fail transiently while the job is mid-transition, so retry a few
// times and verify the job actually reached a terminal state.
// vmAbortJobRetryDelay spaces abortBackupJobWithRetry attempts. A variable
// only so tests can shorten it; production never reassigns it.
var vmAbortJobRetryDelay = 2 * time.Second

func (h *VMHandler) abortBackupJobWithRetry(dom libvirt.Domain, name string) {
	for attempt := 1; attempt <= 3; attempt++ {
		aerr := h.conn.DomainAbortJob(dom)
		if aerr == nil || isLibvirtNoDomainError(aerr) {
			return
		}
		// The job may already be gone — treat "no active job" as success.
		if jobType, _, jerr := h.conn.DomainGetJobStats(dom, 0); jerr != nil ||
			libvirt.DomainJobType(jobType) == libvirt.DomainJobNone ||
			libvirt.DomainJobType(jobType) == libvirt.DomainJobCompleted ||
			libvirt.DomainJobType(jobType) == libvirt.DomainJobCancelled ||
			libvirt.DomainJobType(jobType) == libvirt.DomainJobFailed {
			return
		}
		log.Printf("engine/vm: aborting backup job for %s (attempt %d/3): %v", name, attempt, aerr)
		time.Sleep(vmAbortJobRetryDelay)
	}
	log.Printf("engine/vm: WARNING: could not abort backup job for %s after 3 attempts — hypervisor may still be writing into the staging dir", name)
}

// vanishedBackupJobOutcome consults the completed-job stats once the active
// backup job is gone, falling back to the artifacts on disk when libvirt has
// no completed-job record for the domain.
func (h *VMHandler) vanishedBackupJobOutcome(dom libvirt.Domain, name string, artifacts []vmBackupArtifact) (bool, error) {
	completedType, completedParams, completedErr := h.conn.DomainGetJobStats(dom, libvirt.DomainJobStatsCompleted|libvirt.DomainJobStatsKeepCompleted)
	done, jobErr := resolveVanishedBackupJob(libvirt.DomainJobType(completedType), completedParams, completedErr, backupArtifactsExist(artifacts))
	if done && jobErr != nil {
		log.Printf("engine/vm: backup job for %s failed: completedType=%s completedErr=%v params=%+v", name, libvirt.DomainJobType(completedType), completedErr, completedParams)
	}
	if done && jobErr == nil && (completedErr != nil || libvirt.DomainJobType(completedType) == libvirt.DomainJobNone) {
		log.Printf("engine/vm: backup job for %s finished without a completed-stats record (completedErr=%v); success inferred from artifacts on disk", name, completedErr)
	}
	return done, jobErr
}

func formatDomainUUID(uuid libvirt.UUID) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", uuid[0:4], uuid[4:6], uuid[6:8], uuid[8:10], uuid[10:16])
}

// stripSnapSuffix strips all trailing ".snap" suffixes from a path,
// returning the base image path (e.g. "img.qcow2.snap.snap" -> "img.qcow2").
func stripSnapSuffix(path string) string {
	for strings.HasSuffix(path, ".snap") {
		path = strings.TrimSuffix(path, ".snap")
	}
	return path
}

func (h *VMHandler) getDomainBlockJobInfo(dom libvirt.Domain, target string) (bool, libvirt.DomainBlockJobType, uint64, uint64, error) {
	found, jobType, _, cur, end, err := h.conn.DomainGetBlockJobInfo(dom, target, 0)
	if err != nil {
		return false, 0, 0, 0, fmt.Errorf("getting block job info for %s: %w", target, err)
	}

	return found != 0, libvirt.DomainBlockJobType(jobType), cur, end, nil
}

func domainBlockJobIsReady(cur, end uint64) bool {
	return end == 0 || cur >= end
}

func domainBlockJobIsCommit(jobType libvirt.DomainBlockJobType) bool {
	return jobType == libvirt.DomainBlockJobTypeCommit || jobType == libvirt.DomainBlockJobTypeActiveCommit
}

func (h *VMHandler) waitForDomainBlockJobReady(ctx context.Context, name string, dom libvirt.Domain, target string, timeout time.Duration, progress ProgressFunc) error {
	deadline := time.Now().Add(timeout)
	for {
		found, jobType, cur, end, err := h.getDomainBlockJobInfo(dom, target)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		if !domainBlockJobIsCommit(jobType) {
			return fmt.Errorf("disk %s has unsupported block job %s", target, jobType)
		}
		if domainBlockJobIsReady(cur, end) {
			return nil
		}

		progress(name, 13, fmt.Sprintf("waiting for stale block job on %s: %s/%s", target, humanizeBytes(float64(cur)), humanizeBytes(float64(end))))
		if time.Now().After(deadline) {
			return fmt.Errorf("waiting for stale block job on %s: timed out after %s", target, timeout)
		}

		if err := ctxutil.Sleep(ctx, vmShutdownPollInterval); err != nil {
			return err
		}
	}
}

func (h *VMHandler) pivotDomainBlockJob(ctx context.Context, name string, dom libvirt.Domain, target string, progress ProgressFunc) error {
	progress(name, 13, fmt.Sprintf("pivoting stale block job on %s", target))
	if err := h.conn.DomainBlockJobAbort(dom, target, libvirt.DomainBlockJobAbortPivot); err != nil {
		return fmt.Errorf("pivoting stale block job on %s: %w", target, err)
	}

	deadline := time.Now().Add(vmShutdownTimeout)
	for {
		found, _, _, _, err := h.getDomainBlockJobInfo(dom, target)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("waiting for pivoted block job on %s to disappear: timed out after %s", target, vmShutdownTimeout)
		}

		if err := ctxutil.Sleep(ctx, vmShutdownPollInterval); err != nil {
			return err
		}
	}
}

func (h *VMHandler) resolveStaleSnapshotDisk(ctx context.Context, name string, dom libvirt.Domain, disk domainDisk, progress ProgressFunc) (bool, error) {
	found, jobType, cur, end, err := h.getDomainBlockJobInfo(dom, disk.Target)
	if err != nil {
		return false, err
	}

	if found {
		if !domainBlockJobIsCommit(jobType) {
			return false, fmt.Errorf("disk %s has active block job %s", disk.Target, jobType)
		}
		if !domainBlockJobIsReady(cur, end) {
			if err := h.waitForDomainBlockJobReady(ctx, name, dom, disk.Target, vmShutdownTimeout, progress); err != nil {
				return false, err
			}
		}
		return true, h.pivotDomainBlockJob(ctx, name, dom, disk.Target, progress)
	}

	if _, statErr := os.Stat(disk.Path); statErr != nil {
		if os.IsNotExist(statErr) {
			return false, nil
		}
		return false, fmt.Errorf("stat stale overlay %s: %w", disk.Path, statErr)
	}

	progress(name, 13, fmt.Sprintf("committing stale overlay on %s", disk.Target))
	if err := h.conn.DomainBlockCommit(dom, disk.Target, nil, nil, 0, libvirt.DomainBlockCommitActive|libvirt.DomainBlockCommitDelete); err != nil {
		return false, fmt.Errorf("starting block commit for stale overlay on %s: %w", disk.Target, err)
	}
	if err := h.waitForDomainBlockJobReady(ctx, name, dom, disk.Target, vmShutdownTimeout, progress); err != nil {
		return false, err
	}

	return true, h.pivotDomainBlockJob(ctx, name, dom, disk.Target, progress)
}

// cleanStaleSnapshots detects disk paths that are leftover snapshot overlays
// from a previous failed backup and resolves them back to their base image.
func (h *VMHandler) cleanStaleSnapshots(ctx context.Context, name string, dom libvirt.Domain, disks []domainDisk, progress ProgressFunc) ([]domainDisk, error) {
	hasStale := false
	for _, disk := range disks {
		if strings.HasSuffix(disk.Path, ".snap") {
			hasStale = true
			break
		}
	}
	if !hasStale {
		return disks, nil
	}

	needRedefine := false
	for _, disk := range disks {
		if !strings.HasSuffix(disk.Path, ".snap") {
			continue
		}

		base := stripSnapSuffix(disk.Path)
		log.Printf("engine: detected stale snapshot overlay %s, base image %s", disk.Path, base)
		progress(name, 12, fmt.Sprintf("cleaning stale snapshot: %s", filepath.Base(disk.Path)))

		resolved, err := h.resolveStaleSnapshotDisk(ctx, name, dom, disk, progress)
		if err != nil {
			return nil, fmt.Errorf("resolving stale snapshot disk %s: %w", disk.Target, err)
		}
		if resolved {
			continue
		}

		log.Printf("engine: stale overlay %s not on disk, will redefine XML to use %s", disk.Path, base)
		needRedefine = true

		cur := disk.Path
		for cur != base {
			if err := os.Remove(cur); err == nil {
				log.Printf("engine: removed stale overlay file %s", cur)
			}
			cur = strings.TrimSuffix(cur, ".snap")
		}
	}

	if needRedefine {
		progress(name, 14, "redefining domain XML to remove stale overlays")
		xmlDesc, err := h.conn.DomainGetXMLDesc(dom, libvirt.DomainXMLInactive)
		if err != nil {
			return nil, fmt.Errorf("reading domain XML for redefine: %w", err)
		}

		patchedXML := xmlDesc
		for _, disk := range disks {
			if !strings.HasSuffix(disk.Path, ".snap") {
				continue
			}
			base := stripSnapSuffix(disk.Path)
			cur := disk.Path
			for cur != base {
				patchedXML = strings.ReplaceAll(patchedXML, cur, base)
				cur = strings.TrimSuffix(cur, ".snap")
			}
		}

		if _, err := h.conn.DomainDefineXMLFlags(patchedXML, 0); err != nil {
			return nil, fmt.Errorf("redefining domain with patched XML: %w", err)
		}
		log.Printf("engine: redefined domain %s to remove stale snapshot overlay paths", name)
	}

	refreshedDomain, err := h.conn.DomainLookupByName(name)
	if err != nil {
		return nil, fmt.Errorf("re-reading domain after cleanup: %w", err)
	}

	xmlDesc, err := h.conn.DomainGetXMLDesc(refreshedDomain, libvirt.DomainXMLInactive)
	if err != nil {
		return nil, fmt.Errorf("re-reading domain XML after cleanup: %w", err)
	}
	finalDisks, _, err := parseDomainDisksWithTargets(xmlDesc)
	if err != nil {
		return nil, fmt.Errorf("re-parsing domain XML after cleanup: %w", err)
	}

	for _, disk := range finalDisks {
		if strings.HasSuffix(disk.Path, ".snap") {
			return nil, fmt.Errorf("disk %s still has .snap suffix after cleanup", disk.Path)
		}
	}

	return finalDisks, nil
}

// checkStagingSpaceForDisks compares the summed on-disk size of the VM's
// disk images against the free space where the backup will be staged and
// fails fast with an actionable message when it cannot fit (issue #239).
// Sizes use the images' apparent size (os.Stat), which OVERSTATES the need
// for sparse images — the safe direction for a preflight, since compression
// and sparseness only shrink what the copy actually writes.
func checkStagingSpaceForDisks(destDir, vmName string, disks []domainDisk) error {
	var needed int64
	for _, d := range disks {
		if info, err := os.Stat(d.Path); err == nil {
			needed += info.Size()
		}
	}
	if needed == 0 {
		return nil
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(destDir, &st); err != nil {
		return nil //nolint:nilerr // preflight is advisory; the copy itself will surface real I/O errors
	}
	free := int64(st.Bavail) * st.Bsize // #nosec G115 -- Bavail/Bsize are non-negative filesystem counters
	if free < needed {
		return fmt.Errorf("VM %s needs ~%d GiB of staging space but only %d GiB is free under %s — free up space or move the staging directory (Settings → Backup)",
			vmName, needed>>30, free>>30, destDir)
	}
	return nil
}

// ProbeActivity measures a VM's CPU activity over a short interval (issue
// #240 adaptive backups). Shut-off/paused domains are trivially idle. CPU%%
// comes from the cpuTime delta of DomainGetInfo across ~1s; network stats
// are not sampled in this first cut (CPU is a strong busy proxy for VMs and
// needs no XML interface parsing). Failures return an unknown sample
// (fail-open), and so does a libvirtd that stops answering.
func (h *VMHandler) ProbeActivity(ctx context.Context, name string) ActivitySample {
	ctx, cancel := context.WithTimeout(ctx, vmProbeTimeout)
	defer cancel()
	defer h.abortLibvirtOnCancel(ctx, 0)()
	return h.sampleActivity(ctx, name)
}

// vmActivitySampleInterval is the CPU sampling window for ProbeActivity. A
// variable only so tests can shorten it; production never reassigns it.
var vmActivitySampleInterval = 1 * time.Second

func (h *VMHandler) sampleActivity(ctx context.Context, name string) ActivitySample {
	dom, err := h.conn.DomainLookupByName(name)
	if err != nil {
		return ActivitySample{}
	}
	state, _, err := h.conn.DomainGetState(dom, 0)
	if err != nil {
		return ActivitySample{}
	}
	if libvirt.DomainState(state) != libvirt.DomainRunning {
		return ActivitySample{Known: true}
	}
	_, _, _, _, cpu1, err := h.conn.DomainGetInfo(dom)
	if err != nil {
		return ActivitySample{}
	}
	start := time.Now()
	select {
	case <-ctx.Done():
		return ActivitySample{}
	case <-time.After(vmActivitySampleInterval):
	}
	_, _, _, _, cpu2, err := h.conn.DomainGetInfo(dom)
	if err != nil {
		return ActivitySample{}
	}
	elapsed := time.Since(start).Nanoseconds()
	if elapsed <= 0 || cpu2 < cpu1 {
		return ActivitySample{}
	}
	// cpuTime is cumulative ns across all vCPUs; delta/elapsed*100 = CPU%%
	// in single-core units, matching the container probe's scale.
	return ActivitySample{
		CPUPercent: float64(cpu2-cpu1) / float64(elapsed) * 100,
		Known:      true,
	}
}
