// Package contents reads what a classic Restore Point stores about the files
// of a Backup Item: its tar indexes and effective listings, and a container's
// volumes.json. The restore file picker, Restore Drills, `vault recover` and
// incremental backups all read them here.
//
// It needs only a storage adapter and a passphrase, so it also works without
// Vault's database. It reports faults and leaves it to the caller to refuse a
// partial result or to show what could be read.
package contents

import (
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

// Why a stored file could not be read. An error that is none of these comes
// from the storage itself, and a later attempt may succeed.
var (
	ErrMissing         = errors.New("the backup does not hold this file")
	ErrNoPassphrase    = errors.New("the file is encrypted and no passphrase is configured")
	ErrWrongPassphrase = errors.New("the passphrase does not match")
	ErrCorrupt         = errors.New("the file is damaged")
)

const encryptedSuffix = ".age"

// Item is what one Restore Point stores for one Backup Item. The zero Item
// holds no files.
type Item struct {
	adapter    storage.Adapter
	passphrase string
	files      []storage.FileInfo
	byName     map[string]string // base name to stored path
}

// OpenItem lists the item's directory. An error is the adapter's own, so
// storage.IsNotExist tells an absent directory apart on storage that has them.
// The Item holds nothing open.
func OpenItem(adapter storage.Adapter, dir, passphrase string) (*Item, error) {
	entries, err := adapter.List(dir)
	if err != nil {
		return nil, err
	}
	it := &Item{adapter: adapter, passphrase: passphrase, byName: make(map[string]string, len(entries))}
	for _, f := range entries {
		if f.IsDir {
			continue
		}
		// Adapters built on filepath return OS separators.
		f.Path = filepath.ToSlash(f.Path)
		it.files = append(it.files, f)
		it.byName[path.Base(f.Path)] = f.Path
	}
	return it, nil
}

// Files returns the item's stored files in the adapter's order.
func (it *Item) Files() []storage.FileInfo { return it.files }

// Open opens a stored file by its name without the encryption suffix, and
// decrypts it if that is how it is stored. The full stored name works too.
// Closing the reader also closes the storage reader.
func (it *Item) Open(name string) (io.ReadCloser, error) {
	rc, _, err := it.open(name)
	if err != nil {
		return nil, err
	}
	return rc, nil
}

func (it *Item) open(name string) (*plainReader, string, error) {
	stored, ok := it.byName[name]
	if !ok {
		if stored, ok = it.byName[name+encryptedSuffix]; !ok {
			return nil, "", fmt.Errorf("%s: %w", name, ErrMissing)
		}
	}
	base := path.Base(stored)
	encrypted := strings.HasSuffix(base, encryptedSuffix)
	if encrypted && it.passphrase == "" {
		return nil, "", fmt.Errorf("%s: %w", base, ErrNoPassphrase)
	}
	rc, err := it.adapter.Read(stored)
	if err != nil {
		return nil, "", fmt.Errorf("reading %s: %w", base, err)
	}
	src := &storedReader{ReadCloser: rc}
	if !encrypted {
		return &plainReader{Reader: src, src: src}, base, nil
	}
	plain, err := crypto.DecryptReader(it.passphrase, src)
	if err != nil {
		_ = src.Close()
		if crypto.IsWrongPassphrase(err) {
			return nil, "", fmt.Errorf("%s: %w: %w", base, ErrWrongPassphrase, err)
		}
		return nil, "", src.fault(base, err)
	}
	return &plainReader{Reader: plain, src: src, plain: plain}, base, nil
}

// storedReader remembers a failure of the storage, so that a dropped
// connection is not taken for a damaged file.
type storedReader struct {
	io.ReadCloser
	err error
}

func (r *storedReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.err = err
	}
	return n, err
}

// fault says why the content of the stored file could not be used.
func (r *storedReader) fault(name string, err error) error {
	if r.err != nil {
		return fmt.Errorf("reading %s: %w", name, r.err)
	}
	return fmt.Errorf("%s: %w: %w", name, ErrCorrupt, err)
}

type plainReader struct {
	io.Reader
	src   *storedReader
	plain io.Closer // nil when the file is not encrypted
}

func (r *plainReader) Close() error {
	var err error
	if r.plain != nil {
		err = r.plain.Close()
	}
	return errors.Join(err, r.src.Close())
}

// read opens a stored file, decodes all of it and closes it.
func (it *Item) read(name string, decode func(io.Reader) error) error {
	rc, stored, err := it.open(name)
	if err != nil {
		return err
	}
	defer rc.Close() //nolint:errcheck // read-only
	if err := decode(rc); err != nil {
		return rc.src.fault(stored, err)
	}
	return nil
}

// IsSidecar reports whether a stored name is an archive's sidecar of the given
// kind (engine.IndexSuffix or engine.ListingSuffix), encrypted or not. Every
// archive name has ".tar" in it, which keeps out files that only end alike.
func IsSidecar(name, kind string) bool {
	archive, ok := strings.CutSuffix(strings.TrimSuffix(path.Base(name), encryptedSuffix), kind)
	return ok && strings.Contains(archive, ".tar")
}

// Sidecars returns the stored names of the item's sidecars of one kind, sorted.
func (it *Item) Sidecars(kind string) []string {
	var names []string
	for name := range it.byName {
		if IsSidecar(name, kind) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// Index reads one sidecar, named as for Open. Its paths are relative to the
// root of the archive.
func (it *Item) Index(name string) (engine.TarIndex, error) {
	var idx engine.TarIndex
	err := it.read(name, func(r io.Reader) (err error) {
		idx, err = engine.ReadTarIndex(r)
		return err
	})
	if err != nil {
		return engine.TarIndex{}, err
	}
	return idx, nil
}

const volumesFile = "volumes.json"

// Volume is one mount of a container, as its volumes.json records it.
type Volume struct {
	Source string `json:"source"`
	// ResolvedSource is Source without symbolic links, which is what the
	// volume's listing describes. Empty in older backups (#353).
	ResolvedSource string `json:"resolved_source,omitempty"`
	Destination    string `json:"destination"`
	// BackedUp is false for a mount left out on purpose, and in an incremental
	// or differential backup for one that had not changed
	// (engine.SkipReasonUnchanged). The data of the latter is in an earlier
	// step of the Backup Chain.
	BackedUp   bool   `json:"backed_up"`
	SkipReason string `json:"skip_reason,omitempty"`
	Archive    string `json:"archive,omitempty"`
	// IsFile marks a single-file bind mount: Destination is the file itself.
	IsFile   bool   `json:"is_file,omitempty"`
	RootMode uint32 `json:"root_mode,omitempty"`
	RootUID  int    `json:"root_uid,omitempty"`
	RootGID  int    `json:"root_gid,omitempty"`
}

// DecodeVolumes reads a plain volumes.json.
func DecodeVolumes(r io.Reader) ([]Volume, error) {
	return decodeVolumes(r, bounded.ManifestBytes)
}

func decodeVolumes(r io.Reader, limit int64) ([]Volume, error) {
	var volumes []Volume
	if err := bounded.DecodeJSON(r, limit, &volumes); err != nil {
		return nil, fmt.Errorf("decoding %s: %w", volumesFile, err)
	}
	return volumes, nil
}

// Volumes reads the container's volumes.json. ErrMissing means that the backup
// was made before Vault wrote one, so nothing says which volume an archive is.
func (it *Item) Volumes() ([]Volume, error) {
	var volumes []Volume
	err := it.read(volumesFile, func(r io.Reader) (err error) {
		volumes, err = DecodeVolumes(r)
		return err
	})
	return volumes, err
}

// VolumeFiles is what the item holds about one backed-up volume.
type VolumeFiles struct {
	Volume Volume
	// Files have container-internal absolute paths ("/config/app.yml").
	Files []engine.TarIndexEntry
	// Err says why Files is empty: ErrMissing when the item has no sidecar for
	// this volume, otherwise the sidecar could not be read.
	Err error
}

// VolumeFiles reads the sidecar of one kind for every volume in volumes that
// was backed up, in order. A volume that cannot be read does not stop the
// others: its Err is set, and the caller decides whether that is acceptable.
//
// A symbolic link that a deeper mount covers is left out, because a restore of
// that path takes it from the deeper mount.
func (it *Item) VolumeFiles(volumes []Volume, kind string) []VolumeFiles {
	mounts := make([]string, 0, len(volumes))
	for _, v := range volumes {
		if v.Destination != "" {
			mounts = append(mounts, v.Destination)
		}
	}
	out := make([]VolumeFiles, 0, len(volumes))
	for _, v := range volumes {
		if !v.BackedUp || v.Archive == "" || v.Destination == "" {
			continue
		}
		idx, err := it.Index(it.volumeSidecar(v.Archive, kind))
		vf := VolumeFiles{Volume: v, Files: idx.Files[:0], Err: err}
		for _, f := range idx.Files {
			if v.IsFile {
				f.Path = engine.ContainerVolumePath(v.Destination, "")
			} else {
				f.Path = engine.ContainerVolumePath(v.Destination, f.Path)
				if f.IsSymlink && !engine.ContainerVolumeOwns(v.Destination, f.Path, mounts) {
					continue
				}
			}
			vf.Files = append(vf.Files, f)
		}
		out = append(out, vf)
	}
	return out
}

// volumeSidecar names the sidecar of a volume archive. volumes may come from
// another step of the Backup Chain, which may have used another compression,
// so without an exact match the name up to ".tar" decides.
func (it *Item) volumeSidecar(archive, kind string) string {
	name := archive + kind
	if it.byName[name] != "" || it.byName[name+encryptedSuffix] != "" {
		return name
	}
	for _, other := range it.Sidecars(kind) {
		if engine.TarBaseName(other) == engine.TarBaseName(archive) {
			return other
		}
	}
	return name
}
