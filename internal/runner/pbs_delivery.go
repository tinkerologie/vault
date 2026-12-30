package runner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/format"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbsdest"
)

// Delivery to a PBS Destination (ADR 0023). A Backup Run makes one snapshot,
// with one archive for each delivered item. Nothing is visible on PBS until
// finishDelivery commits the session, so an item that fails is left out and a
// run without a delivered item leaves nothing behind.

// pbsManifestBlob is the file in a snapshot that says what it holds.
const pbsManifestBlob = "vault-manifest.json"

// hostname is a variable for the tests.
var hostname = os.Hostname

// pbsUnclearWait is how long a run looks for a snapshot after the answer to its
// commit was lost. It is a variable for the tests.
var pbsUnclearWait = time.Minute

// pbsNow is the clock that names snapshots. It is a variable for the tests.
var pbsNow = time.Now

// usesPassphrase reports whether a Destination of an encrypted Job encrypts with
// the Backup Passphrase. The others have a keyfile of their own.
func usesPassphrase(targets []*fanoutTarget) bool {
	return slices.ContainsFunc(targets, func(t *fanoutTarget) bool { return t.dest.Supports(destsupport.Encryption) })
}

func isPBS(dest db.StorageDestination) bool { return dest.Type == pbsdest.Type }

// openPBS opens a PBS Destination for action. The caller closes it.
func openPBS(dest db.StorageDestination, action destsupport.Action) (*pbsdest.Destination, error) {
	if err := dest.Check(action); err != nil {
		return nil, err
	}
	return pbsdest.Open(dest.Config)
}

// imageForPBS asks the capture of a container for what a PBS Destination stores
// of its image: the digest, and the image itself only when no registry has it.
// A Classic Destination in the same run needs the image, and then PBS gets only
// the digest of the two.
func imageForPBS(targets []*fanoutTarget, settings map[string]any) {
	if !slices.ContainsFunc(targets, func(t *fanoutTarget) bool { return isPBS(t.dest) }) {
		return
	}
	classic := slices.ContainsFunc(targets, func(t *fanoutTarget) bool { return !isPBS(t.dest) && !t.dest.DedupEnabled })
	if classic {
		settings[engine.SettingContainerImageRefToo] = true
	} else {
		settings[engine.SettingContainerImageDigestOnly] = true
	}
}

// pbsImageRef is the image_ref.json that PBS gets instead of the staged image,
// or nil when the staged files are right as they are.
func pbsImageRef(result *engine.BackupResult) []byte {
	if result == nil {
		return nil
	}
	ref, _ := result.Meta[engine.MetaContainerImageRef].([]byte)
	return ref
}

// pbsDelivery is the snapshot that a run makes on one PBS Destination.
type pbsDelivery struct {
	dest   *pbsdest.Destination
	backup *pbs.Backup
	ref    pbs.Ref
	snap   db.PBSSnapshot
	err    error // why the session could not start
}

func (p *pbsDelivery) close() {
	if p == nil {
		return
	}
	if p.backup != nil {
		p.backup.Close()
	}
	if p.dest != nil {
		_ = p.dest.Close()
	}
}

// deliverItemToPBS delivers one staged item of any type as an archive of the
// run's snapshot, and returns its size before deduplication. The first item
// starts the session. When that fails, every item of the run fails with the
// same cause.
func (r *Runner) deliverItemToPBS(ctx context.Context, job db.Job, runID int64, c capturedItemEntry, t *fanoutTarget) (int64, error) {
	if t.pbs == nil {
		t.pbs = &pbsDelivery{}
		if err := r.startPBSSnapshot(ctx, job, runID, t); err != nil {
			t.pbs.err = err
		}
	}
	p := t.pbs
	if p.err != nil {
		return 0, p.err
	}
	name, itemType := c.dbItem.ItemName, c.dbItem.ItemType
	archive := pbsArchiveName(itemType, name)
	staged := stagedFiles{dir: c.tmpDir, imageRef: pbsImageRef(c.result)}
	total := staged.size()
	r.runLog(runID, runLogLevelInfo, fmt.Sprintf("Uploading %s (%s): archive=%s", name, itemType, archive),
		map[string]any{"item_name": name, "item_type": itemType, "archive": archive})

	var read int64
	due := everySecond()
	report := func(n int64) {
		read += n
		engine.ReportDetail(ctx, name, engine.ProgressDetail{Phase: engine.PhaseTransferring, BytesDone: min(read, total), BytesTotal: total})
		if due() {
			percent := scaleRestorePhaseProgress(0, 100, read, total)
			r.updateCurrentItemProgress(itemType, percent, "Uploading")
			r.broadcastProgress(map[string]any{
				"type": "backup_progress", "item": name, "item_type": itemType, "percent": percent, "message": "Uploading",
			})
		}
	}
	report(0)
	upload := r.beginPhase(runID, name, "upload")
	stats, err := p.backup.AddArchive(ctx, archive, staged.tree(report))
	if err != nil {
		err = p.dest.Explain(err)
	}
	upload.end(err, map[string]any{"size_bytes": stats.Size, "bytes_uploaded": stats.Sent})
	if err != nil {
		return 0, err
	}
	r.runLog(runID, runLogLevelInfo,
		fmt.Sprintf("Uploaded %s, archive=%s, size=%s, sent=%s", name, archive, format.Bytes(float64(stats.Size)), format.Bytes(float64(stats.Sent))),
		map[string]any{"item_name": name, "archive": archive, "size_bytes": stats.Size, "bytes_uploaded": stats.Sent})
	p.snap.Items = append(p.snap.Items, db.PBSItem{Name: name, Type: itemType, Archive: archive, Size: stats.Size, Checksum: stats.Checksum})
	return stats.Size, nil
}

// everySecond returns a function that is true at most once a second, for what
// would otherwise be sent to every browser for each read.
func everySecond() func() bool {
	var last time.Time
	return func() bool {
		if time.Since(last) < time.Second {
			return false
		}
		last = time.Now()
		return true
	}
}

// startPBSSnapshot opens the backup session of a run.
func (r *Runner) startPBSSnapshot(ctx context.Context, job db.Job, runID int64, t *fanoutTarget) error {
	p := t.pbs
	serverID, name, err := r.pbsServerID()
	if err != nil {
		return err
	}
	// The keyfile can have changed after the run loaded its Destinations. Now it
	// cannot any more: the run holds the Destination until its Restore Point is
	// recorded.
	dest, err := r.db.GetStorageDestination(t.dest.ID)
	if err != nil {
		return fmt.Errorf("reading the Destination again: %w", err)
	}
	if err := deststore.CheckEncryption(dest, job); err != nil {
		return err
	}
	if p.dest, err = openPBS(dest, destsupport.Primary); err != nil {
		return err
	}
	keyFingerprint, err := p.dest.Client.KeyFingerprint()
	if err != nil {
		return p.dest.Explain(err)
	}
	group := pbs.Group{Namespace: p.dest.Namespace, Type: "host", ID: fmt.Sprintf("%s-job-%d", serverID, job.ID)}
	at, err := r.nextPBSBackupTime(ctx, job, runID, p.dest, group)
	if err != nil {
		return p.dest.Explain(err)
	}
	p.ref = pbs.Ref{Group: group, Time: at}
	p.snap = db.PBSSnapshot{
		Version: db.PBSSnapshotVersion, ServerID: serverID, ServerName: name,
		Namespace: group.Namespace, BackupType: group.Type, BackupID: group.ID, BackupTime: at,
		KeyFingerprint: keyFingerprint,
	}
	if p.backup, err = p.dest.Client.StartBackup(ctx, p.ref); err != nil {
		return fmt.Errorf("starting the snapshot %s: %w", p.ref, p.dest.Explain(err))
	}
	if p.dest.SkipsVerify {
		r.runLog(runID, runLogLevelWarn, fmt.Sprintf("Vault does not check the certificate of Proxmox Backup Server for %q, because the Destination says so. Another server could receive the login and the backups. Use a fingerprint or a CA certificate instead.", t.dest.Name),
			map[string]any{"destination": t.dest.Name})
	}
	protection := "not encrypted"
	if keyFingerprint != "" {
		protection = "encrypted with the PBS keyfile " + keyFingerprint
	}
	r.runLog(runID, runLogLevelInfo, fmt.Sprintf("Proxmox Backup Server snapshot started: %s, %s", p.ref, protection),
		map[string]any{"destination": t.dest.Name, "snapshot": p.ref.String(), "key_fingerprint": keyFingerprint})
	return nil
}

// nextPBSBackupTime names the next snapshot of a group. PBS accepts only a time
// later than the newest one, which is not now when two runs start in the same
// second or when the clock went back.
func (r *Runner) nextPBSBackupTime(ctx context.Context, job db.Job, runID int64, dest *pbsdest.Destination, group pbs.Group) (int64, error) {
	list, err := dest.Client.ListSnapshots(ctx, group)
	if err != nil {
		return 0, err
	}
	var newest int64
	for _, s := range list {
		newest = max(newest, s.Ref.Time)
	}
	now := pbsNow().Unix()
	warn := func(text string) {
		r.runLog(runID, runLogLevelWarn, text, map[string]any{"snapshot": pbs.Ref{Group: group, Time: newest}.String()})
	}
	if newest > now+60 {
		warn(fmt.Sprintf("The newest snapshot of this Job on Proxmox Backup Server is from the future (%s). The clock of this server went back, or was wrong before. Vault names the new snapshot one second later, so its time is not the time of the backup.",
			time.Unix(newest, 0).UTC().Format(time.RFC3339)))
	}
	if known, err := r.db.NewestPBSBackupTime(ctx, job.ID, group.Namespace, group.ID); err == nil && newest > known {
		warn("Proxmox Backup Server has a newer snapshot of this Job than Vault knows. That is normal after a Database Backup was restored, after its Restore Point was deleted in Vault only, or after Vault stopped before it could record a finished backup. If another server runs with a copy of this database, both write into the same Backup Group: set up that server without the copy.")
	}
	return max(now, newest+1), nil
}

// errJobDeleted ends the delivery of a run whose Job was deleted meanwhile. No
// Restore Point could name its snapshot, so nobody would ever delete that.
var errJobDeleted = errors.New("the Job was deleted during the run, so nothing of this run is stored")

// commitPBSSnapshot makes the snapshot visible, with the record of what is in it.
// It has its own time limit, so that a cancelled run keeps the items it
// delivered.
func (r *Runner) commitPBSSnapshot(ctx context.Context, job db.Job, items []db.JobItem, runID int64, record db.RestorePointRecord, timestamp string, t *fanoutTarget) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalizeManifestTimeout)
	defer cancel()
	p := t.pbs
	if _, err := r.db.GetJob(job.ID); errors.Is(err, db.ErrNotFound) {
		return errJobDeleted
	}
	manifest, err := record.Manifest(job, items, runID, timestamp)
	if err == nil {
		err = p.backup.AddBlob(ctx, pbsManifestBlob, manifest)
	}
	if err == nil {
		err = p.backup.Commit(ctx)
	}
	if errors.Is(err, pbs.ErrCommitUnclear) {
		look, cancel := context.WithTimeout(context.WithoutCancel(ctx), pbsUnclearWait)
		defer cancel()
		committed, lookErr := p.dest.Client.Committed(look, p.ref)
		switch {
		case lookErr != nil:
			return fmt.Errorf("the connection was lost before Proxmox Backup Server confirmed the snapshot %s, and it is not known whether the snapshot exists. Vault recorded no Restore Point. If Proxmox Backup Server lists the snapshot, it is complete: import it on the Storage page, or delete it there: %w",
				p.ref, errors.Join(p.dest.Explain(err), p.dest.Explain(lookErr)))
		case committed:
			r.runLog(runID, runLogLevelWarn, fmt.Sprintf("The connection was lost before Proxmox Backup Server confirmed the snapshot %s. Vault looked for it, and it is complete.", p.ref),
				map[string]any{"snapshot": p.ref.String(), "error": redactStorageError(err.Error())})
			return nil
		}
	}
	if err != nil {
		return fmt.Errorf("the snapshot %s was not completed, so nothing of this run is stored: %w", p.ref, p.dest.Explain(err))
	}
	return nil
}

// notePBSJobName writes the Job name to the notes of a snapshot. It only helps
// people in PBS, so it comes after the Restore Point is recorded.
func (r *Runner) notePBSJobName(ctx context.Context, job db.Job, runID int64, p *pbsDelivery) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalizeManifestTimeout)
	defer cancel()
	if err := p.dest.Client.SetNotes(ctx, p.ref, oneLine(job.Name)); err != nil {
		r.runLog(runID, runLogLevelWarn, fmt.Sprintf("The Job name could not be written to the notes of %s: %s", p.ref, redactStorageError(p.dest.Explain(err).Error())), nil)
	}
}

// SetJobFilesDeleted tells the Runner, just before a Job is gone, whether its
// backups go too. A run that still goes on needs to know.
func (r *Runner) SetJobFilesDeleted(jobID int64, deleted bool) {
	if deleted {
		r.filesDeleted.Store(jobID, true)
	} else {
		r.filesDeleted.Delete(jobID)
	}
}

// dropUnrecordedSnapshot starts the deletion of the snapshot that rp names, when
// its Job was deleted with its backups between the commit and the record. The
// deletion waits for the run and leaves a snapshot that another Restore Point
// needs, as for every deleted Job. It reports whether it started.
func (r *Runner) dropUnrecordedSnapshot(job db.Job, dest db.StorageDestination, rp db.RestorePoint) bool {
	if _, err := r.db.GetJob(job.ID); !errors.Is(err, db.ErrNotFound) || !deststore.AppliesRetention(dest) {
		return false
	}
	if _, wanted := r.filesDeleted.Load(job.ID); !wanted {
		return false
	}
	r.ForgetJobSnapshotsAsync(job.ID, job.Name, dest, []db.RestorePoint{rp})
	return true
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// undoDelivery takes back every delivered item, because the Destination lost
// them all with err.
func (t *fanoutTarget) undoDelivery(err error) {
	t.errMsg = redactStorageError(err.Error())
	if t.itemErrors == nil {
		t.itemErrors = make(map[fanoutItemKey]string)
	}
	for key := range t.deliveredItems {
		t.itemErrors[key] = t.errMsg
	}
	t.itemsFailed += t.itemsDone
	t.itemsDone, t.sizeBytes = 0, 0
	t.deliveredItems, t.unchangedItems = nil, nil
}

// pbsServerID returns the first part of this server's group names and its
// current hostname. The ID holds the hostname of the day it was made, and a
// random part for servers with the same name. It never changes after that: a new
// ID would start new groups, and PBS would keep the old ones for ever.
func (r *Runner) pbsServerID() (id, name string, err error) {
	name, err = hostname()
	if err != nil {
		name = ""
	}
	if id, err = r.db.GetSetting(db.PBSServerIDSetting, ""); err != nil {
		return "", "", fmt.Errorf("reading the server ID: %w", err)
	}
	if id != "" {
		return id, name, nil
	}
	random := make([]byte, 4)
	_, _ = rand.Read(random) // never fails
	host := strings.ToLower(strings.TrimLeft(pbsSafe(name, 32), "-._"))
	if host == "" {
		host = "vault"
	}
	id, created, err := r.db.SetSettingOnce(db.PBSServerIDSetting, host+"-"+hex.EncodeToString(random))
	if err == nil && id == "" {
		err = errors.New("the stored value is empty")
	}
	if err != nil {
		return "", "", fmt.Errorf("saving the server ID: %w", err)
	}
	if created {
		r.scheduleSnapshotFlush()
	}
	return id, name, nil
}

// pbsArchiveName is the name of an item's archive. It is the same in every
// run, because PBS finds the unchanged data of an item through it. A name that
// PBS does not accept gets a hash, so that two items never share an archive.
func pbsArchiveName(itemType, itemName string) string {
	safe := pbsSafe(itemName, 64)
	if safe != itemName {
		sum := sha256.Sum256([]byte(itemName))
		safe += "-" + hex.EncodeToString(sum[:4])
	}
	return itemType + "-" + safe
}

// pbsSafe replaces what PBS does not accept in a name, and cuts it to limit.
func pbsSafe(s string, limit int) string {
	safe := strings.Map(func(c rune) rune {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', strings.ContainsRune("._-", c):
			return c
		}
		return '_'
	}, s)
	return safe[:min(len(safe), limit)]
}

// effectiveVerify reports whether Vault verifies what this run stores. PBS does
// that itself, so a Job with "Verify backup" gets a note instead of a claim.
func (r *Runner) effectiveVerify(runID int64, job db.Job, targets []*fanoutTarget) bool {
	if !job.VerifyBackup {
		return false
	}
	verify := false
	for _, t := range targets {
		if t.dest.Supports(destsupport.Verification) {
			verify = true
		} else {
			r.runLog(runID, runLogLevelInfo, fmt.Sprintf("Vault does not verify the backup on %q. Set up a verify job on Proxmox Backup Server instead.", t.dest.Name),
				map[string]any{"destination": t.dest.Name})
		}
	}
	return verify
}
