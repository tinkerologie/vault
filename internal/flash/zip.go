package flash

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
)

// WriteZIP streams dir, a restored tree in boot-drive layout, as a ZIP with
// root-relative entries (bzimage, syslinux/..., config/...), the layout the
// Unraid USB Flash Creator and Unraid's own boot backup use. Only directories
// and regular files are written; symlinks and special files are skipped (the
// boot drive is FAT and has none). It reads through a handle confined to dir
// and returns the number of files written.
func WriteZIP(ctx context.Context, w io.Writer, dir string) (int, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, fmt.Errorf("opening export tree: %w", err)
	}
	defer root.Close()
	zw := zip.NewWriter(w)
	files := 0
	walkErr := fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			hdr := &zip.FileHeader{Name: name + "/", Modified: info.ModTime()}
			hdr.SetMode(info.Mode())
			_, err = zw.CreateHeader(hdr)
			return err
		case info.Mode().IsRegular():
			files++
			return writeZIPFile(zw, root, name, info)
		default:
			return nil
		}
	})
	if walkErr != nil {
		return files, fmt.Errorf("writing ZIP: %w", walkErr)
	}
	if err := zw.Close(); err != nil {
		return files, fmt.Errorf("finishing ZIP: %w", err)
	}
	return files, nil
}

func writeZIPFile(zw *zip.Writer, root *os.Root, name string, info fs.FileInfo) error {
	hdr, err := zip.FileInfoHeader(info)
	if err != nil {
		return err
	}
	hdr.Name = name
	hdr.Method = zip.Deflate
	out, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(out, f)
	return err
}
