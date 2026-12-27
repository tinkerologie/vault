package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

// errIncompleteBackup refuses a restore that needs a file which the backup
// recorded and the Destination does not hold any more (#1085).
var errIncompleteBackup = errors.New("the backup is incomplete")

// unneededArchives names, by Restore Point, the archives that are gone and that
// the restore takes nothing from: their names up to ".tar".
type unneededArchives map[int64][]string

type unneededArchivesKey struct{}

// storedStep is what one step of a Backup Chain recorded and stores of an item.
type storedStep struct {
	point    db.RestorePoint
	recorded []string // names in its checksums, nil when it has none
	stored   []string // names that a restore would download
	missing  []string // recorded and not stored
	unused   bool     // a restore reads no files from it
}

// had returns the names that the step is known to have stored.
func (s storedStep) had() []string {
	if s.recorded != nil {
		return s.recorded
	}
	return s.stored
}

// checkStoredFiles fails with errIncompleteBackup when a file that a restore of
// the last step of chain needs is not stored any more. It runs before anything
// is downloaded or changed. filePaths is what a partial restore picks.
//
// The checksums of a Restore Point say which files there were. Without them
// (Verify backup off, or an old backup) a folder always has its archive, and a
// container's volumes.json names those of its volumes. What cannot be judged is
// left to the restore itself. A Restore Drill makes its own checks, because it
// needs fewer files.
func (r *Runner) checkStoredFiles(ctx context.Context, chain []db.RestorePoint, itemName, itemType, passphrase string, filePaths []string) (unneededArchives, error) {
	if engine.IsIsolatedDrill(ctx) {
		return nil, nil
	}
	files := &recordedFiles{ctx: ctx, points: map[string]recordedPoint{}, opened: map[int64]storage.Adapter{}, listed: map[string]storage.Adapter{}}
	defer files.close()
	q := itemSteps(chain, contents.Query{Name: itemName, Type: itemType})
	unused := func(st contents.Step) bool { return st.Absent || st.Manifest != nil || st.Err != nil }
	for len(chain) > 0 && unused(q.Chain[len(chain)-1]) {
		chain, q.Chain = chain[:len(chain)-1], q.Chain[:len(chain)-1]
	}
	steps := make([]storedStep, len(chain))
	rd := &contents.Reader{Adapter: files, Passphrase: passphrase}
	var gone []string
	for i, rp := range chain {
		s := &steps[i]
		s.point = rp
		if unused(q.Chain[i]) {
			s.unused = true
			continue
		}
		if err := files.add(r, q.Chain[i].Dir, rp, itemName); err != nil {
			return nil, err
		}
		item, err := rd.Open(q.Chain[i].Dir)
		if err != nil && !storage.IsNotExist(err) {
			return nil, fmt.Errorf("listing restore files: %w", err)
		}
		if err == nil {
			for _, f := range item.Files() {
				s.stored = append(s.stored, path.Base(f.Path))
			}
		}
		for name := range rp.ItemChecksums(itemName) {
			s.recorded = append(s.recorded, name)
			if !slices.Contains(s.stored, name) {
				s.missing = append(s.missing, name)
			}
		}
		slices.Sort(s.missing)
		if len(s.stored) == 0 {
			q.Chain[i].Absent = true
			// An old Restore Point does not record its items. If it stores
			// nothing of this one, the item was added to the Job later (#355).
			// Only a merged chain can go without the step.
			sizes, _ := rp.ItemSizes()
			_, recorded := sizes[itemName]
			if s.recorded == nil && (recorded || i == len(chain)-1 || !usesMergedRestoreChain(itemType)) {
				gone = append(gone, fmt.Sprintf("restore point %d no longer holds any file of it", rp.ID))
			}
		}
	}

	if n := len(steps); n == 0 || len(steps[n-1].stored) == 0 {
		// Nothing of the last step is left to compare with, and what it
		// recorded is reported below.
		q.Chain = nil
	}
	lost, mapped, err := lostArchives(ctx, rd, q, steps, filePaths)
	if err != nil {
		return nil, err
	}
	unneeded := unneededArchives{}
	for _, l := range lost {
		s := steps[l.Step]
		if l.Name == "" {
			if l.Needed {
				engine.RestoreWarningsFrom(ctx).Add(fmt.Sprintf(
					"Volume %s of %s was not restored. Restore point %d left it out as unchanged, but no earlier one in the backup chain holds it.", l.Volume, itemName, s.point.ID))
			}
			continue
		}
		// The last step of a folder also restores the folder's own details.
		if !l.Needed && (itemType != "folder" || l.Step < len(steps)-1 || len(filePaths) > 0) {
			unneeded[s.point.ID] = append(unneeded[s.point.ID], engine.TarBaseName(l.Name))
			continue
		}
		file := fmt.Sprintf("restore point %d no longer holds %s", s.point.ID, l.Name)
		if l.Volume != "" {
			file += fmt.Sprintf(" (volume %s)", l.Volume)
		}
		gone = append(gone, file)
	}
	for i, s := range steps {
		for _, name := range s.missing {
			if neededFile(steps, i, itemType, name, len(filePaths) > 0, mapped[i]) {
				gone = append(gone, fmt.Sprintf("restore point %d no longer holds %s", s.point.ID, name))
			}
		}
	}
	if len(gone) == 0 {
		return unneeded, nil
	}
	const named = 5
	more := ""
	if n := len(gone) - named; n > 0 {
		gone, more = gone[:named], fmt.Sprintf(", and %d more", n)
	}
	return nil, fmt.Errorf("%w: cannot restore %s, because %s%s. Nothing of it was changed. Choose another restore point or Destination, or save what is left with `vault recover`",
		errIncompleteBackup, itemName, strings.Join(gone, ", "), more)
}

// lostArchives finds the archives of the item's file trees that are gone. mapped
// says for which steps that is known, so that their other missing archives do not
// count.
func lostArchives(ctx context.Context, rd *contents.Reader, q contents.Query, steps []storedStep, filePaths []string) (lost []contents.LostArchive, mapped []bool, err error) {
	mapped = make([]bool, len(steps))
	switch q.Type {
	case "container", "folder", "plugin":
	default:
		return nil, mapped, nil
	}
	lost, err = rd.LostArchives(ctx, q, filePaths)
	switch {
	case ctx.Err() != nil:
		return nil, nil, ctx.Err()
	case err == nil, errors.Is(err, contents.ErrMissing):
	case errors.Is(err, contents.ErrNoPassphrase), errors.Is(err, contents.ErrWrongPassphrase), errors.Is(err, contents.ErrCorrupt):
		// The restore fails on the same file and says what to do.
	default:
		return nil, nil, fmt.Errorf("reading what the backup of %s holds: %w", q.Name, err)
	}
	for i, s := range steps {
		mapped[i] = q.Type != "container" || !errors.Is(err, contents.ErrMissing) && hasLocal(s.stored, "volumes.json")
	}
	if q.Type == "plugin" {
		had := make([]bool, len(steps))
		for _, l := range lost {
			if had[l.Step], err = hadPluginConfig(rd, q.Chain[l.Step].Dir, steps[l.Step]); err != nil {
				return nil, nil, fmt.Errorf("reading what the backup of %s holds: %w", q.Name, err)
			}
		}
		lost = slices.DeleteFunc(lost, func(l contents.LostArchive) bool { return !had[l.Step] })
	}
	for i, l := range lost {
		at := slices.IndexFunc(steps[l.Step].recorded, func(name string) bool { return isArchive(name, l.Name) })
		if at >= 0 {
			lost[i].Name = steps[l.Step].recorded[at]
		}
	}
	return lost, mapped, nil
}

// hadPluginConfig reports whether a step of a plugin stored a configuration, which
// a plugin can be without (#1025). Its checksums say so, and otherwise a list
// beside the archive or its details do (#1086).
func hadPluginConfig(rd *contents.Reader, dir string, s storedStep) (bool, error) {
	if slices.ContainsFunc(s.had(), func(name string) bool { return strings.HasPrefix(name, "config.tar") }) {
		return true, nil
	}
	if s.recorded != nil {
		return false, nil
	}
	item, err := rd.Open(dir)
	if err != nil {
		return false, err
	}
	meta, err := item.PluginMeta()
	if errors.Is(err, contents.ErrMissing) || errors.Is(err, contents.ErrNoPassphrase) || errors.Is(err, contents.ErrWrongPassphrase) || errors.Is(err, contents.ErrCorrupt) {
		return false, nil // the restore does without them, or fails on the passphrase
	}
	return meta.HasConfig, err
}

// neededFile reports whether the restore needs a file that step i recorded and
// that is gone. mapped says that lostArchives answers for the item's archives.
func neededFile(steps []storedStep, i int, itemType, name string, partial, mapped bool) bool {
	if contents.IsSidecar(name, engine.IndexSuffix) || contents.IsSidecar(name, engine.ListingSuffix) {
		return false // a restore does without them
	}
	local := localRestoreName(name)
	last := i == len(steps)-1
	// lastWith says that no later step stored a file that takes its place.
	lastWith := func(same func(names []string) bool) bool {
		return !slices.ContainsFunc(steps[i+1:], func(s storedStep) bool { return !s.unused && same(s.had()) })
	}
	switch itemType {
	case "container":
		switch {
		case strings.HasPrefix(local, "volume_"):
			return !mapped
		case local == "volumes.json":
			return last || slices.ContainsFunc(steps[i].recorded, func(n string) bool { return strings.HasPrefix(n, "volume_") })
		case isArchive(name, "image.tar"), local == engine.ContainerImageRefFile:
			return lastWith(func(names []string) bool {
				return hasArchive(names, "image.tar") || hasLocal(names, engine.ContainerImageRefFile)
			})
		case local == "config.json", local == "template.xml":
			return lastWith(func(names []string) bool { return hasLocal(names, local) })
		case local == "image_meta.json":
			return false // it only fills Unraid's update status
		}
		// The Database Dump: only the last step's is reloaded, and a partial
		// restore leaves it alone.
		return last && !partial
	case "folder":
		return local == "folder_meta.json" && last && !partial
	case "plugin":
		return !isArchive(name, "config.tar")
	case "vm":
		// The disks of the earlier steps are the layers below the last one's.
		disk, _, _ := strings.Cut(local, ".")
		return last || strings.HasPrefix(disk, "vdisk") && slices.ContainsFunc(steps[len(steps)-1].had(), func(n string) bool {
			return n == disk || strings.HasPrefix(n, disk+".")
		})
	case "zfs":
		return true
	}
	return false
}

func hasLocal(names []string, local string) bool {
	return slices.ContainsFunc(names, func(n string) bool { return localRestoreName(n) == local })
}

func hasArchive(names []string, archive string) bool {
	return slices.ContainsFunc(names, func(n string) bool { return isArchive(n, archive) })
}

// isArchive reports whether a stored name is the archive's, with any compression
// and encryption, and not that of a sidecar.
func isArchive(name, archive string) bool {
	return engine.TarBaseName(name) == engine.TarBaseName(archive) && strings.Contains(name, ".tar") &&
		!contents.IsSidecar(name, engine.IndexSuffix) && !contents.IsSidecar(name, engine.ListingSuffix)
}

// recordedFiles reads the steps of a Backup Chain as a restore sees them: each
// from the Destination that holds it, without files that it never recorded.
type recordedFiles struct {
	storage.Adapter // nil: a contents.Reader only lists and reads
	ctx             context.Context
	points          map[string]recordedPoint   // by the item's folder
	opened          map[int64]storage.Adapter  // by Destination
	listed          map[string]storage.Adapter // by the path of a file
}

type recordedPoint struct {
	adapter  storage.Adapter
	expected map[string]string
}

func (f *recordedFiles) add(r *Runner, dir string, rp db.RestorePoint, itemName string) error {
	job, err := r.db.GetJob(rp.JobID)
	if err != nil {
		return fmt.Errorf("getting job: %w", err)
	}
	dest, err := r.db.GetStorageDestination(db.EffectiveStorageDestID(rp, job))
	if err != nil {
		return fmt.Errorf("getting storage destination: %w", err)
	}
	adapter, ok := f.opened[dest.ID]
	if !ok {
		if adapter, err = newRunAdapter(f.ctx, dest); err != nil {
			return fmt.Errorf("creating storage adapter: %w", err)
		}
		f.opened[dest.ID] = adapter
	}
	f.points[dir] = recordedPoint{adapter: adapter, expected: rp.ItemChecksums(itemName)}
	return nil
}

func (f *recordedFiles) close() {
	for _, adapter := range f.opened {
		storage.CloseAdapter(adapter)
	}
}

func (f *recordedFiles) List(dir string) ([]storage.FileInfo, error) {
	p := f.points[dir]
	files, err := storage.ListContext(f.ctx, p.adapter, dir)
	if err != nil {
		return nil, err
	}
	files, _, err = selectRestoreObjects(files, p.expected)
	for _, file := range files {
		f.listed[filepath.ToSlash(file.Path)] = p.adapter
	}
	return files, err
}

func (f *recordedFiles) Read(name string) (io.ReadCloser, error) {
	adapter, ok := f.listed[name]
	if !ok {
		return nil, fmt.Errorf("%s is not a file of this backup", name)
	}
	return storage.ReadContext(f.ctx, adapter, name)
}
