package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

// errIncompleteBackup refuses a restore that needs a file which the backup
// recorded and the Destination does not hold any more (#1085).
var errIncompleteBackup = errors.New("the backup is incomplete")

// storedFiles is what checkStoredFiles found out for the restore.
type storedFiles struct {
	// unneeded names, by Restore Point, what is gone and what the restore can do
	// without: an archive by its name up to ".tar", or volumes.json.
	unneeded map[int64][]string
	// unpicked holds, by Restore Point, the volume archives of a container that a
	// partial restore takes nothing from, by their names up to ".tar". It does not
	// download them, so a fault in one does not matter either (#1088).
	unpicked map[int64]map[string]bool
	// newest is the last step of a container's chain, when its volumes.json can
	// be read. A drill picks the archives of the other steps by its volumes.
	newest *engine.VolumeStep
	// deciding holds, by Restore Point, the archives whose listing a drill
	// downloads for the merge, by their names up to ".tar" (#1090).
	deciding map[int64]map[string]bool
}

type storedFilesKey struct{}

func storedFilesFrom(ctx context.Context) storedFiles {
	found, _ := ctx.Value(storedFilesKey{}).(storedFiles)
	return found
}

// unneededIn gives the merge and the restore the files that a step staged in dir
// can lack.
func (s storedFiles) unneededIn(dir string, point int64, into map[string]bool) {
	for _, base := range s.unneeded[point] {
		into[filepath.Join(dir, base)] = true
	}
	for base := range s.unpicked[point] {
		into[filepath.Join(dir, base)] = true
	}
}

// withoutUnpicked drops the archives, and their lists, that the restore takes
// nothing from.
func (s storedFiles) withoutUnpicked(files []storage.FileInfo, point int64) []storage.FileInfo {
	unpicked := s.unpicked[point]
	return slices.DeleteFunc(files, func(f storage.FileInfo) bool {
		return unpicked[engine.TarBaseName(filepath.Base(f.Path))]
	})
}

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
// container's volumes.json names those of its volumes; see also alwaysStored and
// engine.LostVolumes. What cannot be judged is left to the restore itself. A
// Restore Drill is not refused here, because it needs fewer files and makes its own
// checks, but it can do without the same archives as a restore.
func (r *Runner) checkStoredFiles(ctx context.Context, chain []db.RestorePoint, itemName, itemType, passphrase string, filePaths []string) (storedFiles, error) {
	files := &recordedFiles{ctx: ctx, points: map[string]recordedPoint{}, opened: map[int64]storage.Adapter{}, listed: map[string]recordedPoint{}}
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
			return storedFiles{}, err
		}
		item, err := rd.Open(q.Chain[i].Dir)
		if err != nil {
			return storedFiles{}, fmt.Errorf("listing restore files: %w", err)
		}
		for _, f := range item.Files() {
			s.stored = append(s.stored, path.Base(f.Path))
		}
		for name := range rp.ItemChecksums(itemName) {
			s.recorded = append(s.recorded, name)
			if !slices.Contains(s.stored, name) {
				s.missing = append(s.missing, name)
			}
		}
		slices.Sort(s.missing)
		switch {
		case len(s.stored) == 0 && (itemType == "folder" || itemType == "plugin" && s.recorded != nil):
			// The step stays in the chain, so that lostArchives reports its archive.
		case len(s.stored) == 0:
			q.Chain[i].Absent = true
			// An old Restore Point does not record its items. If it stores
			// nothing of this one, the item was added to the Job later (#355).
			// Only a merged chain can go without the step.
			sizes, _ := rp.ItemSizes()
			_, recorded := sizes[itemName]
			if s.recorded == nil && (recorded || i == len(chain)-1 || !usesMergedRestoreChain(itemType)) {
				gone = append(gone, fmt.Sprintf("restore point %d no longer holds any file of it", rp.ID))
			}
		case s.recorded == nil:
			for _, file := range alwaysStored(itemType, s.stored, i == len(chain)-1) {
				gone = append(gone, fmt.Sprintf("restore point %d no longer holds %s", rp.ID, file))
			}
		}
	}

	if n := len(steps); n == 0 || q.Chain[n-1].Absent {
		// Nothing of the last step is left to compare with, and what it
		// recorded is reported below.
		q.Chain = nil
	}
	lost, mapped, err := lostArchives(ctx, rd, q, steps, filePaths)
	if err != nil {
		return storedFiles{}, err
	}
	found := storedFiles{unneeded: map[int64][]string{}}
	if itemType == "container" && len(q.Chain) > 0 {
		if last, err := rd.Open(q.Chain[len(q.Chain)-1].Dir); err == nil {
			if volumes, err := last.Volumes(); err == nil {
				found.newest = volumeStep(volumes)
			}
		}
		if len(filePaths) > 0 && !engine.IsIsolatedDrill(ctx) {
			if found.unpicked, err = unpickedArchives(ctx, rd, q, steps, filePaths); err != nil {
				return storedFiles{}, err
			}
		}
		// A drill of the whole item gets none: its restore would then delete the
		// files that the listings do not name.
		if len(filePaths) > 0 && engine.IsIsolatedDrill(ctx) {
			if found.deciding, err = decidingListings(ctx, rd, q, chain); err != nil {
				return storedFiles{}, err
			}
		}
	}
	var neverStored []contents.LostArchive
	for _, l := range lost {
		s := steps[l.Step]
		if l.Loss == engine.NeverStored {
			neverStored = append(neverStored, l)
			continue
		}
		// The last step of a folder also restores the folder's own details.
		if !l.Needed && (itemType != "folder" || l.Step < len(steps)-1 || len(filePaths) > 0) {
			found.unneeded[s.point.ID] = append(found.unneeded[s.point.ID], engine.TarBaseName(l.Name))
			continue
		}
		name := l.Name
		if l.Loss == engine.ArchiveUnknown {
			name = "an archive"
		}
		file := fmt.Sprintf("restore point %d no longer holds %s", s.point.ID, name)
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
	if engine.IsIsolatedDrill(ctx) {
		return found, nil
	}
	if len(gone) == 0 {
		for _, l := range neverStored {
			if l.Needed {
				engine.RestoreWarningsFrom(ctx).Add(fmt.Sprintf(
					"Volume %s of %s was not restored. Restore point %d left it out as unchanged, but no earlier one in the backup chain holds it.", l.Volume, itemName, chain[len(chain)-1].ID))
			}
		}
		return found, nil
	}
	const named = 5
	more := ""
	if n := len(gone) - named; n > 0 {
		gone, more = gone[:named], fmt.Sprintf(", and %d more", n)
	}
	return storedFiles{}, fmt.Errorf("%w: cannot restore %s, because %s%s. Nothing of it was changed. Choose another restore point or Destination, or save what is left with `vault recover`",
		errIncompleteBackup, itemName, strings.Join(gone, ", "), more)
}

// alwaysStored returns what a backup without checksums lost of the files that every
// backup of its type has and that a restore needs from the step. For a folder and a
// container's volumes lostArchives says more.
func alwaysStored(itemType string, stored []string, last bool) (gone []string) {
	switch itemType {
	case "zfs":
		for _, name := range []string{engine.ZFSSendFile, engine.ZFSMetaFile} {
			if !hasLocal(stored, name) {
				gone = append(gone, name)
			}
		}
	case "plugin":
		if !slices.ContainsFunc(stored, func(n string) bool { return strings.HasSuffix(localRestoreName(n), ".plg") }) {
			gone = append(gone, "the plugin's .plg file")
		}
	case "container":
		if last && !hasLocal(stored, "config.json") {
			gone = append(gone, "config.json")
		}
	}
	return gone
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
	if q.Type == "container" {
		lost = recordedLosses(lost, steps)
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

// unpickedArchives fills in storedFiles.unpicked. Without a list of the volumes it
// names nothing, and the restore downloads everything.
func unpickedArchives(ctx context.Context, rd *contents.Reader, q contents.Query, steps []storedStep, filePaths []string) (map[int64]map[string]bool, error) {
	byStep, err := rd.UnpickedArchives(ctx, q, filePaths)
	if err != nil {
		return nil, ctx.Err()
	}
	return byPoint(byStep, func(i int) int64 { return steps[i].point.ID }), nil
}

// byPoint keys what the steps of a chain name by their Restore Points.
func byPoint(byStep []map[string]bool, id func(step int) int64) map[int64]map[string]bool {
	out := make(map[int64]map[string]bool, len(byStep))
	for i, archives := range byStep {
		out[id(i)] = archives
	}
	return out
}

// decidingListings fills in storedFiles.deciding. When the volumes are not known it
// names nothing, and the merge does without the listings.
func decidingListings(ctx context.Context, rd *contents.Reader, q contents.Query, chain []db.RestorePoint) (map[int64]map[string]bool, error) {
	byStep, err := rd.DecidingListings(ctx, q)
	if err != nil {
		return nil, ctx.Err()
	}
	return byPoint(byStep, func(i int) int64 { return chain[i].ID }), nil
}

// recordedLosses corrects what was worked out for the steps without a volumes.json
// by what they recorded.
func recordedLosses(lost []contents.LostArchive, steps []storedStep) []contents.LostArchive {
	var out []contents.LostArchive
	for _, l := range lost {
		s := steps[l.Step]
		stored := hasLocal(s.stored, "volumes.json")
		switch {
		case l.Loss == engine.NeverStored, l.Loss == engine.ArchiveLost && stored:
		case stored:
			continue // under a name that only the restore can read
		case s.recorded == nil:
		case l.Loss == engine.ArchiveLost:
			continue // the checksums name it too; see neededFile
		default:
			// They show whether it was ever there. The merge does not know them.
			if l.Loss == engine.ArchiveUnknown {
				out = append(out, contents.LostArchive{Loss: engine.NeverStored, Step: len(steps) - 1, Volume: l.Volume, Needed: l.Needed})
			}
			l.Needed = false
		}
		out = append(out, l)
	}
	return out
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
		return !isArchive(name, "config.tar") && local != engine.PluginMetaFile // see readPluginMeta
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
	points          map[string]recordedPoint  // by the item's folder
	opened          map[int64]storage.Adapter // by Destination
	listed          map[string]recordedPoint  // by the path of a file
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
		if adapter, err = newRunAdapter(f.ctx, dest, destsupport.Restore); err != nil {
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
	if storage.IsNotExist(err) {
		return nil, nil // object storage lists a step that lost everything as empty
	}
	if err != nil {
		return nil, err
	}
	files, _, err = selectRestoreObjects(files, p.expected)
	for _, file := range files {
		f.listed[filepath.ToSlash(file.Path)] = p
	}
	return files, err
}

func (f *recordedFiles) Read(name string) (io.ReadCloser, error) {
	point, ok := f.listed[name]
	if !ok {
		return nil, fmt.Errorf("%s is not a file of this backup", name)
	}
	rc, err := storage.ReadContext(f.ctx, point.adapter, name)
	if err != nil {
		return nil, err
	}
	want, ok := point.expected[path.Base(name)]
	if !ok {
		return rc, nil
	}
	return &checkedReader{ReadCloser: rc, name: path.Base(name), want: want, sum: sha256.New()}, nil
}

// checkedReader fails at the end of a file that does not match its checksum. The
// check of stored files decides from lists that the restore itself may never
// download, and so never verify.
type checkedReader struct {
	io.ReadCloser
	name, want string
	sum        hash.Hash
}

func (c *checkedReader) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	_, _ = c.sum.Write(p[:n])
	if errors.Is(err, io.EOF) {
		if got := hex.EncodeToString(c.sum.Sum(nil)); got != c.want {
			return n, fmt.Errorf("checksum mismatch for %s: expected %s, got %s", c.name, c.want, got)
		}
	}
	return n, err
}
