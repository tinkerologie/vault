package engine

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DeriveIncremental makes, from the full capture of an item in fullDir, the
// staged files that an incremental or differential capture stores, in outDir. A
// Classic Destination keeps its Backup Chain that way when another Destination
// of the same Backup Run needs the full capture (#1127).
//
// item has the settings of an incremental Backup: changed_since and the baseline
// of the parent. Nothing is read from the source again, so what depends on
// it is decided with the listing of the full capture, and in doubt a file is
// stored again. That is always so for a SQLite snapshot: its new content can come
// from a -wal file that the listing does not show.
//
// fullDir is not changed. Files that stay whole are linked, not copied. beat is
// called often while the work goes on.
func DeriveIncremental(ctx context.Context, item BackupItem, full *BackupResult, fullDir, outDir string, beat func()) (*BackupResult, error) {
	since, ok := parseChangedSince(item.Settings)
	if !ok {
		return nil, errors.New("no reference time")
	}
	d := &derivation{ctx: ctx, from: fullDir, to: outDir, since: since, compression: item.Compression, beat: beat}
	var err error
	switch item.Type {
	case "folder":
		err = d.single("data.tar", prevListingSet(item.Settings))
	case "plugin":
		err = d.single("config.tar", prevListingSet(item.Settings))
	case "container":
		err = d.container(item, full)
	default:
		err = fmt.Errorf("a %s backup has no files to compare", item.Type)
	}
	if err != nil {
		return nil, err
	}
	if err := d.linkRest(); err != nil {
		return nil, err
	}

	out := *full
	out.Files, out.Meta = nil, maps.Clone(full.Meta)
	for _, f := range full.Files {
		if _, err := os.Lstat(filepath.Join(outDir, f.Name)); err == nil {
			out.Files = append(out.Files, backupFileInfo(filepath.Join(outDir, f.Name)))
		}
	}
	if d.unchanged {
		if out.Meta == nil {
			out.Meta = map[string]any{}
		}
		out.Meta[MetaUnchanged] = true
	}
	return &out, nil
}

type derivation struct {
	ctx         context.Context
	from, to    string
	since       time.Time
	compression string
	beat        func()
	// done names the files of from that are dealt with: written, or left out.
	done map[string]bool
	// unchanged is set when nothing of the item changed.
	unchanged bool
}

func (d *derivation) settle(names ...string) {
	if d.done == nil {
		d.done = map[string]bool{}
	}
	for _, name := range names {
		d.done[name] = true
	}
}

// single filters the only archive of an item. A folder always has one. A plugin
// without settings has none, and is kept as it is.
func (d *derivation) single(base string, prev map[string]struct{}) error {
	archive, err := findArchive(d.from, base)
	if err != nil {
		if base == "data.tar" {
			return fmt.Errorf("reading the full capture: %w", err)
		}
		return nil // there is nothing to filter
	}
	name := filepath.Base(archive)
	delta, err := d.compare(name, prev, nil)
	if err != nil {
		return err
	}
	return d.filter(name, delta)
}

// container filters each volume that has a baseline, and leaves out the volumes
// and the image that did not change, as ContainerHandler.Backup does.
func (d *derivation) container(item BackupItem, full *BackupResult) error {
	changed, err := d.containerImage(item, full)
	if err != nil {
		return err
	}
	// A dump is taken fresh in every run.
	if rep, ok := DatabaseDumpReportFrom(full); ok && rep.Captured {
		changed = true
	}
	templateChanged, err := d.containerTemplate(item.Name)
	if err != nil {
		return err
	}
	changed = changed || templateChanged

	raw, err := os.ReadFile(filepath.Join(d.from, volumesFile))
	if errors.Is(err, fs.ErrNotExist) {
		d.unchanged = !changed
		return nil // a container without volumes
	}
	if err != nil {
		return fmt.Errorf("reading the volume list: %w", err)
	}
	var volumes []VolumeManifestEntry
	if err := json.Unmarshal(raw, &volumes); err != nil {
		return fmt.Errorf("reading the volume list: %w", err)
	}
	prevBySource, prevResolved := prevVolumeListingSet(item.Settings), prevVolumeResolvedSources(item.Settings)
	itemSince := d.since
	defer func() { d.since = itemSince }()
	same := map[string]bool{} // by archive: a source can be mounted twice
	for i, v := range volumes {
		if !v.BackedUp || v.Archive == "" {
			continue
		}
		leaveOut, seen := same[v.Archive]
		if !seen {
			prev, hasBaseline := prevBySource[v.Source]
			if !v.IsFile && hasBaseline && reuseParentVolumeListing(v.Source, v.ResolvedSource, prevResolved) {
				root := &TarIndexEntry{Path: ".", IsDir: true, Mode: fmt.Sprintf("%04o", v.RootMode), UID: &v.RootUID, GID: &v.RootGID}
				d.since = volumeSince(item.Settings, itemSince)(v.Source)
				delta, err := d.compare(v.Archive, prev, root)
				if err != nil {
					return fmt.Errorf("volume %s: %w", v.Source, err)
				}
				if leaveOut = !delta.changed; leaveOut {
					d.settle(v.Archive, v.Archive+IndexSuffix, v.Archive+ListingSuffix)
				} else if err := d.filter(v.Archive, delta); err != nil {
					return fmt.Errorf("volume %s: %w", v.Source, err)
				}
			}
			same[v.Archive] = leaveOut
		}
		if !leaveOut {
			changed = true
			continue
		}
		volumes[i] = VolumeManifestEntry{
			Index: v.Index, Source: v.Source, Destination: v.Destination, ResolvedSource: v.ResolvedSource,
			SkipReason: SkipReasonUnchanged, RootModTime: v.RootModTime,
		}
	}
	d.unchanged = !changed
	if raw, err = json.MarshalIndent(volumes, "", "  "); err != nil {
		return fmt.Errorf("encoding the volume list: %w", err)
	}
	if err := os.WriteFile(filepath.Join(d.to, volumesFile), raw, 0o600); err != nil {
		return fmt.Errorf("writing the volume list: %w", err)
	}
	d.settle(volumesFile)
	return nil
}

// containerImage leaves out the image of a container that was not created again
// since the parent, and reports whether the image changed.
func (d *derivation) containerImage(item BackupItem, full *BackupResult) (changed bool, err error) {
	raw, err := os.ReadFile(filepath.Join(d.from, "config.json"))
	if err != nil {
		return false, fmt.Errorf("reading the container settings: %w", err)
	}
	var config struct{ Created string }
	if err := json.Unmarshal(raw, &config); err != nil {
		return false, fmt.Errorf("reading the container settings: %w", err)
	}
	created, err := time.Parse(time.RFC3339Nano, config.Created)
	if err != nil || created.After(d.since) {
		return true, nil //nolint:nilerr // in doubt the image is kept
	}
	if digest, _ := full.Meta[MetaContainerImageDigest].(string); digest != "" {
		prev, _ := item.Settings[SettingPrevImageDigest].(string)
		if canonical, err := ParseCanonicalSHA256Digest(prev); err == nil {
			prev = canonical
		}
		return prev != digest, nil
	}
	if archive, err := findArchive(d.from, "image.tar"); err == nil {
		d.settle(filepath.Base(archive), "image_meta.json")
	}
	return false, nil
}

// containerTemplate leaves out the Unraid template when it did not change.
func (d *derivation) containerTemplate(name string) (changed bool, err error) {
	if _, err := os.Lstat(filepath.Join(d.from, "template.xml")); err != nil {
		return false, nil //nolint:nilerr // it has none
	}
	changed, err = pathChangedSince(d.ctx, containerTemplatePath(name), d.since.Add(-flashClockStep))
	if err != nil {
		if d.ctx.Err() != nil {
			return false, err
		}
		return true, nil // it is gone by now, so the copy is kept
	}
	if !changed {
		d.settle("template.xml")
	}
	return changed, nil
}

// archiveDelta is how an archive of the full capture differs from the parent.
type archiveDelta struct {
	same    map[string]bool // files to leave out
	changed bool
}

// compare reads the listing of an archive. root describes the folder itself,
// nil when the caller does not need to know whether anything changed at all.
func (d *derivation) compare(archive string, prev map[string]struct{}, root *TarIndexEntry) (archiveDelta, error) {
	delta := archiveDelta{same: map[string]bool{}}
	if prev == nil {
		return delta, errors.New("the parent has no list of files")
	}
	listing, err := readStagedList(filepath.Join(d.from, archive+ListingSuffix))
	if err != nil {
		return delta, fmt.Errorf("reading the list of files: %w", err)
	}
	delta.changed = root != nil && entryAccessChanged(prev, *root)
	listed := make(map[string]bool, len(listing.Files))
	for _, e := range listing.Files {
		// Two names that are not valid UTF-8 can look the same here.
		twice := listed[e.Path]
		listed[e.Path] = true
		modified, err := time.Parse(time.RFC3339, e.ModTime)
		// The listing has whole seconds, so the same second counts as changed.
		if err == nil && modified.Before(d.since.Truncate(time.Second)) && !twice && !e.SQLiteSnapshot && d.held(prev, e) {
			if !e.IsDir && !e.IsSymlink {
				delta.same[e.Path] = true
			}
			continue
		}
		delete(delta.same, e.Path)
		delta.changed = true
	}
	for p := range prev {
		if !strings.HasPrefix(p, "/") && !listed[p] {
			delta.changed = true // deleted, or excluded now
			break
		}
	}
	if !delta.changed {
		// A file that could not be read is in the archive but not in the listing.
		index, err := readStagedList(filepath.Join(d.from, archive+IndexSuffix))
		if err != nil {
			delta.changed = true
			return delta, nil //nolint:nilerr // in doubt it is stored
		}
		for _, e := range index.Files {
			if !listed[ListedName(strings.TrimSuffix(e.Path, "/"))] {
				delta.changed = true
				break
			}
		}
	}
	return delta, nil
}

func (d *derivation) held(prev map[string]struct{}, e TarIndexEntry) bool {
	if e.IsDir {
		_, known := prev[e.Path]
		return known && !entryAccessChanged(prev, e)
	}
	return !prevSnapshotted(prev, e.Path) && parentHoldsEntry(prev, e)
}

// filter writes the archive again without the files that did not change. Folders
// and links always stay, as in every incremental archive.
func (d *derivation) filter(name string, delta archiveDelta) (err error) {
	in, err := os.Open(filepath.Join(d.from, name))
	if err != nil {
		return fmt.Errorf("opening the full capture: %w", err)
	}
	defer in.Close()
	dr, closeReader, err := detectingReader(&beatingReader{ctx: d.ctx, r: in, beat: d.beat})
	if err != nil {
		return err
	}
	defer func() { _ = closeReader() }()

	target := filepath.Join(d.to, name)
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("creating the incremental archive: %w", err)
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	compression := d.compression
	if !strings.HasSuffix(name, ".tar"+archiveExt(compression)) {
		compression = CompressionNone // the capture did not compress this one
	}
	cw, finish, err := compressedWriter(out, compression)
	if err != nil {
		return err
	}
	tr, tw := NewTarReader(dr), tar.NewWriter(cw)
	copyErr := func() error {
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				return tw.Close()
			}
			if err != nil {
				return fmt.Errorf("reading the full capture: %w", err)
			}
			if hdr.Typeflag == tar.TypeReg && delta.same[ListedName(hdr.Name)] {
				continue
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return fmt.Errorf("writing %s: %w", hdr.Name, err)
			}
			if _, err := io.Copy(tw, tr); err != nil {
				return fmt.Errorf("copying %s: %w", hdr.Name, err)
			}
		}
	}()
	if err := errors.Join(copyErr, finish()); err != nil {
		return err
	}
	if err := WriteTarIndex(target); err != nil {
		return err
	}
	d.settle(name, name+IndexSuffix)
	return nil
}

// linkRest gives outDir the files that are not dealt with yet.
func (d *derivation) linkRest() error {
	entries, err := os.ReadDir(d.from)
	if err != nil {
		return fmt.Errorf("reading the full capture: %w", err)
	}
	for _, e := range entries {
		if d.done[e.Name()] || !e.Type().IsRegular() {
			continue
		}
		if err := d.ctx.Err(); err != nil {
			return err
		}
		d.beat()
		src, dst := filepath.Join(d.from, e.Name()), filepath.Join(d.to, e.Name())
		if os.Link(src, dst) == nil {
			continue
		}
		if err := mergeCopyFile(src, dst); err != nil {
			return fmt.Errorf("copying %s: %w", e.Name(), err)
		}
	}
	return nil
}

// beatingReader stops at a cancel and says that the work goes on.
type beatingReader struct {
	ctx  context.Context
	r    io.Reader
	beat func()
}

func (b *beatingReader) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	b.beat()
	return b.r.Read(p)
}
