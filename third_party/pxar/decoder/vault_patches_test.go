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

func item(raw []byte, kind uint64, content []byte) []byte {
	raw = binary.LittleEndian.AppendUint64(raw, kind)
	raw = binary.LittleEndian.AppendUint64(raw, uint64(len(content))+format.HeaderSize)
	return append(raw, content...)
}

func folderStat() []byte {
	return append(binary.LittleEndian.AppendUint64(nil, 0o040755), make([]byte, 32)...)
}

// Tiny attributes cost more memory than their bytes, so each one counts.
func TestTinyAttributesAreLimited(t *testing.T) {
	read := func(attributes int) error {
		raw := item(nil, format.PXAREntry, folderStat())
		for range attributes {
			raw = item(raw, format.PXARXAttr, []byte{0})
		}
		_, err := NewDecoder(bytes.NewReader(item(raw, format.PXARGoodbye, nil)), nil).Next()
		return err
	}
	if err := read(1000); err != nil {
		t.Errorf("1000 attributes: %v", err)
	}
	if err := read(maxEntryContent/itemCost + 1); err == nil {
		t.Error("an entry with a million attributes was accepted")
	}
}

// The archive ends only with the GOODBYE of its root. A cut anywhere else is an
// error that cannot be taken for the end.
func TestCutArchiveIsNoCleanEnd(t *testing.T) {
	raw := item(nil, format.PXAREntry, folderStat())
	for range 2 {
		raw = item(raw, format.PXARFilename, []byte("d\x00"))
		raw = item(raw, format.PXAREntry, folderStat())
		raw = item(raw, format.PXARXAttr, []byte("user.x\x00value"))
		raw = item(raw, format.PXARGoodbye, make([]byte, 24))
	}
	raw = item(raw, format.PXARGoodbye, make([]byte, 24))
	read := func(raw []byte) error {
		dec := NewDecoder(bytes.NewReader(raw), nil)
		for {
			if _, err := dec.Next(); err != nil {
				return err
			}
		}
	}
	if err := read(raw); err != io.EOF {
		t.Fatalf("the whole archive: %v", err)
	}
	for n := range raw {
		if err := read(raw[:n]); err == io.EOF {
			t.Errorf("cut at %d of %d bytes: a clean end", n, len(raw))
		}
	}
}
