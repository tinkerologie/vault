package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/tinkerologie/vault/internal/snapresume"
)

// SettingSnapshotViewRequired is the item setting a batch orchestrator
// (#800) sets on a container it restarted right after a shared snapshot:
// the backup must archive from the snapshot view on its context and fails
// rather than read the running container's live volumes.
const SettingSnapshotViewRequired = "snapshot_view_required"

// SettingRunningBeforeStop is the item setting a batch (a Container Group or
// stop_all, #800) sets on a container it stopped before the container's own
// backup: the backup then saves the container as running, so a restore
// starts it again as it was before the batch took it down.
const SettingRunningBeforeStop = "running_before_stop"

// savedInspect returns the inspect to save in a backup: a container the
// batch stopped (SettingRunningBeforeStop) is recorded as running. The
// live inspect is not changed.
func savedInspect(inspect container.InspectResponse, settings map[string]any) container.InspectResponse {
	if before, _ := settings[SettingRunningBeforeStop].(bool); !before || inspect.State == nil || inspect.State.Running {
		return inspect
	}
	state := *inspect.State
	state.Running = true
	inspect.State = &state
	return inspect
}

// MetaSnapshotResume is the BackupResult.Meta key holding a container's
// SnapshotResumeReport (#799).
const MetaSnapshotResume = "snapshot_resume"

// Snapshot-and-Resume modes recorded per container item.
const (
	SnapshotModeZFS      = "zfs"
	SnapshotModeBtrfs    = "btrfs"
	SnapshotModeFallback = "fallback"
	SnapshotModeDisabled = "disabled"
)

// SnapshotResumeReport records how a container was quiesced for its
// backup. A fallback is informational: the container was still backed up
// consistently, stopped for the whole archive.
type SnapshotResumeReport struct {
	// Mode is zfs, btrfs, fallback or disabled. disabled also covers a
	// container that was not stopped at all (Keep running, not running,
	// unchanged since the reference, or stopped by a stop_all batch).
	Mode string
	// FallbackReason says why Snapshot-and-Resume was not used (fallback).
	FallbackReason string
	// CreateFailed marks a fallback caused by a failed snapshot creation,
	// as opposed to a container whose storage is not eligible.
	CreateFailed bool
	// Downtime is how long the container was down because of this backup:
	// from the stop until the restart returned. Zero when not stopped.
	Downtime time.Duration
	// Restarted reports that this backup stopped the container and started
	// it again successfully. The post-backup auto-update (#801) only touches
	// containers Vault took down and brought back in the same run.
	Restarted bool
}

type snapshotReporterKey struct{}
type snapshotViewKey struct{}
type readStartKey struct{}

// WithSnapshotResumeReporter returns ctx carrying fn, which BackupChunked
// calls with the container's report (it returns only a manifest ID).
func WithSnapshotResumeReporter(ctx context.Context, fn func(SnapshotResumeReport)) context.Context {
	return context.WithValue(ctx, snapshotReporterKey{}, fn)
}

// ReportSnapshotResume stores rep on result (when non-nil) and hands it to
// any reporter on ctx.
func ReportSnapshotResume(ctx context.Context, result *BackupResult, rep SnapshotResumeReport) {
	if result != nil {
		if result.Meta == nil {
			result.Meta = map[string]any{}
		}
		result.Meta[MetaSnapshotResume] = rep
	}
	if fn, ok := ctx.Value(snapshotReporterKey{}).(func(SnapshotResumeReport)); ok && fn != nil {
		fn(rep)
	}
}

// SnapshotResumeReportFrom reads the report back from a result.
func SnapshotResumeReportFrom(result *BackupResult) (SnapshotResumeReport, bool) {
	if result == nil {
		return SnapshotResumeReport{}, false
	}
	rep, ok := result.Meta[MetaSnapshotResume].(SnapshotResumeReport)
	return rep, ok
}

// SnapshotView is a set of read-only snapshots taken by an orchestrator
// for several containers at once (a stop_all batch or a Container Group,
// #800). *snapresume.Session implements it.
type SnapshotView interface {
	ReadPath(source string) (string, bool)
	Filesystem() snapresume.Filesystem
}

// timedView is a shared snapshot and when it was taken.
type timedView struct {
	SnapshotView
	taken time.Time
}

// WithSnapshotView returns ctx carrying a shared snapshot, and the time just
// before it was taken. A container backup whose every included volume the view
// covers archives from it instead of the live paths; the orchestrator owns the
// view's lifecycle.
func WithSnapshotView(ctx context.Context, v SnapshotView, taken time.Time) context.Context {
	return context.WithValue(ctx, snapshotViewKey{}, timedView{v, taken})
}

// ReadStart says from when on a change to a container may be missing in its backup
// (#1131). That is not when the backup began: a container writes its last files
// while it stops.
type ReadStart struct {
	Item time.Time
	// Volumes has an earlier time for the volumes, by mount source, that were found
	// unchanged before the stop. They are not read again while the container is down.
	Volumes map[string]time.Time
}

// WithReadStartReporter returns ctx carrying fn, which a container backup calls
// once with its ReadStart. Other backups do not call it.
func WithReadStartReporter(ctx context.Context, fn func(ReadStart)) context.Context {
	return context.WithValue(ctx, readStartKey{}, fn)
}

// reportReadStart calls the reporter on ctx. began is when the backup started,
// before it looked at any volume. changes is what it found before the stop.
func (q *quiesce) reportReadStart(began time.Time, changes map[string]bool) {
	fn, ok := q.ctx.Value(readStartKey{}).(func(ReadStart))
	if !ok {
		return
	}
	start := ReadStart{Item: began, Volumes: map[string]time.Time{}}
	if q.view != nil {
		if v, ok := q.view.(timedView); ok {
			start.Item = v.taken
		}
	} else if !q.readable.IsZero() {
		start.Item = q.readable
		for source, changed := range changes {
			if !changed {
				start.Volumes[source] = began
			}
		}
	}
	fn(start)
}

// SnapshotViewFrom returns the shared snapshot view on ctx, or nil.
func SnapshotViewFrom(ctx context.Context) SnapshotView {
	v, _ := ctx.Value(snapshotViewKey{}).(SnapshotView)
	return v
}

// appdataSnapshotter is the ContainerHandler's seam onto snapresume.
type appdataSnapshotter interface {
	Plan(sources []string) (snapshotPlan, error)
}

type snapshotPlan interface {
	Filesystem() snapresume.Filesystem
	Take(ctx context.Context) (snapshotSession, error)
}

type snapshotSession interface {
	SnapshotView
	Release()
}

// managerSnapshotter adapts *snapresume.Manager to appdataSnapshotter.
type managerSnapshotter struct{ m *snapresume.Manager }

func (s managerSnapshotter) Plan(sources []string) (snapshotPlan, error) {
	p, err := s.m.Plan(sources)
	if err != nil {
		return nil, err
	}
	return managerPlan{p}, nil
}

type managerPlan struct{ p *snapresume.Plan }

func (p managerPlan) Filesystem() snapresume.Filesystem { return p.p.Filesystem() }
func (p managerPlan) Take(ctx context.Context) (snapshotSession, error) {
	s, err := p.p.Take(ctx)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (h *ContainerHandler) snapshotter() appdataSnapshotter {
	if h.snapshots != nil {
		return h.snapshots
	}
	return managerSnapshotter{snapresume.Default}
}

// snapshotResumeEnabled reports the runner-resolved Snapshot-and-Resume
// setting for a container item (Job toggle or per-item override).
func snapshotResumeEnabled(settings map[string]any) bool {
	on, _ := settings["snapshot_resume"].(bool)
	return on
}

// quiesce runs the stop half of a container backup and remembers what it
// must undo. It enforces the never-start-stopped invariant: only a
// container this backup stopped is ever started again.
type quiesce struct {
	h        *ContainerHandler
	ctx      context.Context
	id, name string
	progress ProgressFunc
	report   SnapshotResumeReport

	stopped    bool // stopped by this backup and not yet restarted
	stoppedAt  time.Time
	readable   time.Time // when the stop had finished; zero without one
	restartErr error
	session    snapshotSession
	view       SnapshotView
	once       sync.Once
}

// beginQuiesce is the per-container sequence after the live work (config,
// differential check, Database Dump) is done: plan snapshots (reads only)
// → docker stop → read-only snapshot(s) → immediate docker start. When
// snapshots cannot be planned or taken the container stays stopped and is
// archived the standard way. sources lists the resolved sources of every
// included volume; it is called only when a snapshot may be used.
func (h *ContainerHandler) beginQuiesce(ctx context.Context, item BackupItem, containerID string, needsStop bool, sources func() []string, progress ProgressFunc) (q *quiesce, err error) {
	q = &quiesce{h: h, ctx: ctx, id: containerID, name: item.Name, progress: progress,
		report: SnapshotResumeReport{Mode: SnapshotModeDisabled}}
	if v := SnapshotViewFrom(ctx); v != nil && !needsStop && viewCovers(v, sources()) {
		q.view = v
		q.report.Mode = string(v.Filesystem())
	}
	if required, _ := item.Settings[SettingSnapshotViewRequired].(bool); required && q.view == nil && len(sources()) > 0 {
		// The orchestrator restarted this container after a shared
		// snapshot; without that snapshot only the live tree is left.
		return nil, fmt.Errorf("the shared snapshot does not cover every volume of %s; refusing to read it live from the running container", item.Name)
	}
	if !needsStop {
		return q, nil
	}
	var plan snapshotPlan
	if snapshotResumeEnabled(item.Settings) {
		p, perr := h.snapshotter().Plan(sources())
		if perr != nil {
			q.fallback(ineligibleReason(perr), false)
		} else {
			plan = p
		}
	}
	q.note(20, "stopping container")
	q.stoppedAt = time.Now()
	if err := h.stopForBackup(ctx, containerID, item.Name, item.Settings); err != nil {
		return nil, err
	}
	q.stopped, q.readable = true, time.Now()
	// From here on a panic must not leave the container down.
	defer func() {
		if r := recover(); r != nil {
			q.cleanup()
			panic(r)
		}
	}()
	if plan == nil {
		return q, nil
	}
	q.note(25, fmt.Sprintf("taking %s snapshot", fsLabel(plan.Filesystem())))
	sess, terr := plan.Take(ctx)
	if terr != nil {
		var inel *snapresume.IneligibleError
		if errors.As(terr, &inel) {
			// Re-checked after the stop and no longer eligible (the
			// mover spread the share, a symlink moved): a plain fallback.
			q.fallback(inel.Reason, false)
		} else {
			q.fallback("creating the snapshot failed: "+terr.Error(), true)
		}
		return q, nil
	}
	q.session = sess
	q.report.Mode = string(sess.Filesystem())
	q.note(30, "restarting container (Snapshot-and-Resume)")
	q.restart()
	return q, nil
}

func (q *quiesce) note(pct int, msg string) {
	if q.progress != nil {
		q.progress(q.name, pct, msg)
	}
}

func (q *quiesce) fallback(reason string, createFailed bool) {
	q.report.Mode = SnapshotModeFallback
	q.report.FallbackReason = reason
	q.report.CreateFailed = createFailed
	log.Printf("engine: container %s: Snapshot-and-Resume not used, archiving while stopped: %s", q.name, reason)
}

// readPath maps a volume's resolved source to the path it is archived
// from. With a snapshot (this backup's or a shared view) every volume must
// come from it: the container is running again, so a source the snapshot
// does not cover is an error, never a silent read of the live tree while
// the item reports snapshot mode.
//
// This is the hook for anything else that reads volume files after the
// quiesce, such as #791's SQLite online copy: read from the returned path,
// never from the live resolved source.
func (q *quiesce) readPath(source string) (string, error) {
	switch {
	case q.session != nil:
		if p, ok := q.session.ReadPath(source); ok {
			return p, nil
		}
		return "", fmt.Errorf("volume %s is not in the Snapshot-and-Resume snapshot; refusing to read it live from the running container", source)
	case q.view != nil:
		if p, ok := q.view.ReadPath(source); ok {
			return p, nil
		}
		return "", fmt.Errorf("volume %s is not in the shared snapshot; refusing to read it live from the running container", source)
	}
	return source, nil
}

// readsSnapshot reports whether readPath maps volumes into a read-only
// snapshot (this backup's or a shared view) taken while the container was
// stopped: nothing writes those files.
func (q *quiesce) readsSnapshot() bool {
	return q.session != nil || q.view != nil
}

// liveCopyBeforeStop reports whether the item copies data out of the
// running container before it is stopped, or while it runs: a Database
// Dump, or a SQLite Online Backup (#791). Such a
// container is never skipped by the differential "unchanged" check — the
// copy itself writes while the container runs, so its volumes are always
// archived stopped (the same rule #800's batch spec states).
func liveCopyBeforeStop(settings map[string]any) bool {
	return databaseDumpEnabled(settings) || SQLiteOnlineBackupEnabled("container", settings)
}

// LiveCopyBeforeStop is liveCopyBeforeStop for a container item's own
// settings, so a batch (#800 Container Groups) applies the same "never
// unchanged" rule as the container's backup.
func LiveCopyBeforeStop(settings map[string]any) bool { return liveCopyBeforeStop(settings) }

// restart starts the container again if this backup stopped it. It is
// detached from cancellation (StartContainer) and runs at most once.
func (q *quiesce) restart() {
	if !q.stopped {
		return
	}
	q.stopped = false
	if err := q.h.StartContainer(q.ctx, q.id); err != nil {
		q.restartErr = fmt.Errorf("restarting container: %w", err)
	} else {
		q.report.Restarted = true
	}
	q.report.Downtime = time.Since(q.stoppedAt)
}

// release destroys this backup's own snapshots (never a shared view).
func (q *quiesce) release() {
	q.once.Do(func() {
		if q.session != nil {
			q.session.Release()
		}
	})
}

// finish ends a normal backup: restart a container still stopped (the
// stop-and-archive path), destroy the snapshots, and join any restart
// failure to the archive's error.
func (q *quiesce) finish(runErr error) error {
	if q.stopped {
		q.note(92, "restarting container")
		q.restart()
	}
	q.release()
	if q.restartErr == nil {
		return runErr
	}
	if runErr != nil {
		return errors.Join(runErr, q.restartErr)
	}
	return q.restartErr
}

// cleanup is the deferred safety net for a panic or early return.
func (q *quiesce) cleanup() {
	q.restart()
	q.release()
}

// sharedViewCovers reports whether this backup will archive from a shared
// snapshot view (see beginQuiesce). Volumes read from a snapshot of the
// stopped container are not torn, so such a backup writes no Database Dump
// replay marker even though the container is running again.
func sharedViewCovers(ctx context.Context, needsStop bool, sources func() []string) bool {
	v := SnapshotViewFrom(ctx)
	return v != nil && !needsStop && viewCovers(v, sources())
}

func viewCovers(v SnapshotView, sources []string) bool {
	if len(sources) == 0 {
		return false
	}
	for _, s := range sources {
		if _, ok := v.ReadPath(s); !ok {
			return false
		}
	}
	return true
}

func ineligibleReason(err error) string {
	var inel *snapresume.IneligibleError
	if errors.As(err, &inel) {
		return inel.Reason
	}
	return err.Error()
}

func fsLabel(fs snapresume.Filesystem) string {
	if fs == snapresume.ZFS {
		return "ZFS"
	}
	return string(fs)
}

// snapshotSources lists the resolved source of every volume the archive
// loops of Backup and BackupChunked would read. Snapshot-and-Resume is
// all-or-nothing over this list.
func snapshotSources(mounts []container.MountPoint, exclusions, includedMounts []string, appdataOnly bool, prefixes []string) []string {
	var out []string
	for _, mnt := range mountsToRead(mounts, exclusions, includedMounts, appdataOnly, prefixes) {
		out = append(out, mnt.Source)
	}
	return out
}

// mountsToRead lists the mounts that those loops would read, each with its
// resolved source. It applies the same filters in the same order.
func mountsToRead(mounts []container.MountPoint, exclusions, includedMounts []string, appdataOnly bool, prefixes []string) []container.MountPoint {
	var out []container.MountPoint
	for _, mnt := range mounts {
		if !backupableMount(string(mnt.Type)) || mnt.Source == "" || mnt.Destination == "" {
			continue
		}
		if !restorableVolume(string(mnt.Type), mnt.Name) {
			continue
		}
		if skip, _, overridable := shouldSkipVolumeFiltered(mnt.Source, string(mnt.Type), appdataOnly, prefixes); skip &&
			(!overridable || !isMountForceIncluded(includedMounts, mnt.Destination)) {
			continue
		}
		if shouldExcludeMount(exclusions, mnt.Destination) {
			continue
		}
		resolved := resolveMountSource(mnt.Source)
		if resolvesIntoProtectedTree(mnt, resolved) {
			continue
		}
		mnt.Source = resolved
		out = append(out, mnt)
	}
	return out
}
