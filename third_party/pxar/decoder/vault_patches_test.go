package decoder

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/pbs-plus/pxar/format"
)

func TestEntryContentIsLimited(t *testing.T) {
	header := func(raw []byte, kind, content uint64) []byte {
		return binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint64(raw, kind), content+format.HeaderSize)
	}
	stat := binary.LittleEndian.AppendUint64(nil, 0o040755)
	stat = append(stat, make([]byte, 32)...)
	name := []byte("f\x00")
	value := append([]byte("user.x\x00"), make([]byte, 60_000)...)
	// attributes is an archive with a folder that has n attributes, and then 20
	// folders with 100 each, which together are over the limit too.
	attributes := func(n int) []byte {
		raw := append(header(nil, format.PXAREntry, 40), stat...)
		for range n {
			raw = append(header(raw, format.PXARXAttr, uint64(len(value))), value...)
		}
		for range 20 {
			raw = append(header(raw, format.PXARFilename, uint64(len(name))), name...)
			raw = append(header(raw, format.PXAREntry, 40), stat...)
			for range 100 {
				raw = append(header(raw, format.PXARXAttr, uint64(len(value))), value...)
			}
			raw = header(raw, format.PXARGoodbye, 0)
		}
		return header(raw, format.PXARGoodbye, 0)
	}
	read := func(raw []byte) (entries int, err error) {
		dec := NewDecoder(bytes.NewReader(raw), nil)
		for {
			if _, err := dec.Next(); err != nil {
				return entries, err
			}
			entries++
		}
	}
	if n, err := read(attributes(1)); n != 21 || err != io.EOF {
		t.Errorf("%d entries, %v", n, err)
	}
	if n, err := read(attributes(1200)); n != 0 || err == nil || err == io.EOF {
		t.Errorf("one entry with 72 MB of attributes: %d entries, %v", n, err)
	}
	prelude := binary.LittleEndian.AppendUint64(header(nil, format.Version, 8), 2)
	if _, err := read(header(prelude, format.PXARPrelude, 1<<50)); err == nil || err == io.EOF {
		t.Errorf("a prelude of 1 PiB: %v", err)
	}
}
