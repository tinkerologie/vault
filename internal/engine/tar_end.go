package engine

import (
	"archive/tar"
	"errors"
	"io"
)

// ErrArchiveCutOff reports a tar archive without its end marker. Entries that
// came after the last one read are lost.
var ErrArchiveCutOff = errors.New("it is cut off")

// tarTrailer is how many zero bytes end a tar archive.
const tarTrailer = 1024

// TarReader is a tar.Reader that takes an archive without an end marker for a
// damaged one. A tar.Reader reports the normal end for an archive that is cut off
// between two entries. The check costs no second read, and a caller that stops
// before the end is not affected.
type TarReader struct {
	*tar.Reader
	end tarEnd
}

// NewTarReader reads the plain tar archive r.
func NewTarReader(r io.Reader) *TarReader {
	t := &TarReader{end: tarEnd{r: r}}
	t.Reader = tar.NewReader(&t.end)
	return t
}

// Next is tar.Reader.Next, with ErrArchiveCutOff in place of io.EOF when the end
// marker is not there.
func (t *TarReader) Next() (*tar.Header, error) {
	// Zeros that end the last file are not the marker. Next repeats an error.
	_, _ = io.Copy(io.Discard, t.Reader)
	t.end.zeros, t.end.counting = 0, true
	hdr, err := t.Reader.Next()
	t.end.counting = false
	if errors.Is(err, io.EOF) && t.end.zeros < tarTrailer {
		return nil, ErrArchiveCutOff
	}
	return hdr, err
}

// tarEnd counts the zero bytes at the end of what was read while counting.
type tarEnd struct {
	r        io.Reader
	counting bool
	zeros    int
}

func (e *tarEnd) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if !e.counting {
		return n, err
	}
	i := n
	for i > 0 && p[i-1] == 0 {
		i--
	}
	if i > 0 {
		e.zeros = 0
	}
	e.zeros += n - i
	return n, err
}
