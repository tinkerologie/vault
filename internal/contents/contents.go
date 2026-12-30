// Package contents works out which files a Backup Item holds at a Restore
// Point. Reader.List reads the file lists of classic backups and the manifests
// of deduplicated ones, and merges a Backup Chain. The restore file picker,
// Restore Drills and `vault recover` all list through it. Item reads the single
// files that a classic backup stores beside its archives.
//
// It needs only a storage adapter and a passphrase, so it also works without
// Vault's database. It reports faults and leaves it to the caller to refuse a
// partial result or to show what could be read.
package contents

import (
	"bytes"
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
	byTar      map[string]string // kind and name up to ".tar", to name; see named
	// volumes.json is kept as it is stored, because it is read for the volumes
	// and copied out as a file.
	volumesJSON []byte
	volumes     *volumesResult
	// lists holds the lists of an UnpackedItem by the name of the sidecar.
	lists map[string]engine.TarIndex
}

type volumesResult struct {
	volumes []Volume
	err     error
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

// UnpackedItem is an item on storage that keeps its trees unpacked, so that the
// storage itself lists them. files are the names of its other files. trees maps
// the name of each archive, without ".tar", to what it holds. volumesJSON is the
// content of a container's volumes.json, or nil. Other files cannot be opened.
func UnpackedItem(files []string, volumesJSON []byte, trees map[string]engine.TarIndex) *Item {
	it := &Item{byName: map[string]string{}, volumesJSON: volumesJSON, lists: make(map[string]engine.TarIndex, len(trees))}
	add := func(name string) {
		it.files = append(it.files, storage.FileInfo{Path: name})
		it.byName[name] = name
	}
	for _, name := range files {
		add(name)
	}
	if volumesJSON != nil {
		add(volumesFile)
	}
	for name, idx := range trees {
		archive := name + ".tar"
		add(archive)
		add(archive + engine.IndexSuffix)
		idx.Archive = archive
		it.lists[archive+engine.IndexSuffix] = idx
	}
	return it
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

// OpenStored opens one of Files as it is stored, without decrypting it.
func (it *Item) OpenStored(f storage.FileInfo) (io.ReadCloser, error) {
	if it.adapter == nil && (it.volumesJSON == nil || f.Path != volumesFile) {
		return nil, ErrMissing
	}
	if strings.TrimSuffix(path.Base(f.Path), encryptedSuffix) != volumesFile {
		return it.adapter.Read(f.Path)
	}
	if it.volumesJSON == nil {
		rc, err := it.adapter.Read(f.Path)
		if err != nil {
			return nil, err
		}
		defer rc.Close() //nolint:errcheck // read-only
		// Encryption adds less than a thousandth.
		if it.volumesJSON, err = bounded.ReadAll(rc, bounded.ManifestBytes+bounded.ManifestBytes>>9); err != nil {
			it.volumesJSON = nil
			return nil, err
		}
	}
	return io.NopCloser(bytes.NewReader(it.volumesJSON)), nil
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
	rc, err := it.OpenStored(storage.FileInfo{Path: stored})
	if errors.Is(err, bounded.ErrTooLarge) {
		return nil, "", fmt.Errorf("%s: %w: %w", base, ErrCorrupt, err)
	}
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

// finish reads what a decoder left of the stored file. Storage that verifies a file
// can say only at the end that it is damaged.
func (r *storedReader) finish(name string) error {
	n, err := io.Copy(io.Discard, io.LimitReader(r, bounded.IndexBytes))
	if err == nil && n == bounded.IndexBytes {
		err = bounded.ErrTooLarge
	}
	if err != nil {
		return r.fault(name, err)
	}
	return nil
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
	return rc.src.finish(stored)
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
	if idx, ok := it.lists[name]; ok {
		return idx, nil
	}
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
type Volume engine.VolumeManifestEntry

// DecodeVolumes reads a plain volumes.json.
func DecodeVolumes(r io.Reader) ([]Volume, error) {
	return decodeVolumes(r, bounded.ManifestBytes)
}

func decodeVolumes(r io.Reader, limit int64) ([]Volume, error) {
	var volumes []Volume
	if err := bounded.DecodeJSON(r, limit, &volumes); err != nil {
		return nil, fmt.Errorf("reading %s: %w", volumesFile, err)
	}
	return volumes, nil
}

// Volumes reads the container's volumes.json. ErrMissing means that the backup
// was made before Vault wrote one, so nothing says which volume an archive is.
func (it *Item) Volumes() ([]Volume, error) {
	if it.volumes == nil {
		it.volumes = &volumesResult{}
		it.volumes.err = it.read(volumesFile, func(r io.Reader) (err error) {
			it.volumes.volumes, err = DecodeVolumes(r)
			return err
		})
	}
	return it.volumes.volumes, it.volumes.err
}

// config reads the container's config.json.
func (it *Item) config() (data []byte, err error) {
	err = it.read("config.json", func(r io.Reader) (err error) {
		data, err = bounded.ReadAll(r, bounded.ManifestBytes)
		return err
	})
	return data, err
}

// PluginMeta reads the details of a classic plugin backup.
func (it *Item) PluginMeta() (engine.PluginMeta, error) {
	var meta engine.PluginMeta
	err := it.read(engine.PluginMetaFile, func(r io.Reader) error {
		return bounded.DecodeJSON(r, bounded.ManifestBytes, &meta)
	})
	return meta, err
}

// volumeArchive returns the name of the archive that holds the volume, without
// the encryption suffix, by the rule of a restore, and whether it is stored. The
// name is empty when the backup recorded none and there is none.
func (it *Item) volumeArchive(v Volume) (name string, stored bool) {
	for _, base := range engine.VolumeArchiveCandidates(v.Archive, v.Source, v.Index) {
		if name := it.named("", base); name != "" {
			if v.Archive != "" && base == engine.TarBaseName(v.Archive) {
				return v.Archive, true
			}
			return strings.TrimSuffix(name, encryptedSuffix), true
		}
	}
	return v.Archive, false
}

// volumeSidecar names the sidecar of a volume archive. volumes may come from
// another step of the Backup Chain, which may have used another compression,
// so without an exact match the name up to ".tar" decides.
func (it *Item) volumeSidecar(archive, kind string) string {
	name := archive + kind
	if it.byName[name] != "" || it.byName[name+encryptedSuffix] != "" {
		return name
	}
	if other := it.named(kind, engine.TarBaseName(archive)); other != "" {
		return other
	}
	return name
}

// named returns the stored name of the archive, or of its sidecar of one kind,
// whose name up to ".tar" is base. The first in order wins.
func (it *Item) named(kind, base string) string {
	if it.byTar == nil {
		it.byTar = make(map[string]string, len(it.byName))
		for name := range it.byName {
			of := ""
			for _, k := range []string{engine.IndexSuffix, engine.ListingSuffix} {
				if IsSidecar(name, k) {
					of = k
				}
			}
			if of == "" && !strings.Contains(name, ".tar") {
				continue
			}
			key := of + "/" + engine.TarBaseName(name)
			if first, ok := it.byTar[key]; !ok || name < first {
				it.byTar[key] = name
			}
		}
	}
	return it.byTar[kind+"/"+base]
}
