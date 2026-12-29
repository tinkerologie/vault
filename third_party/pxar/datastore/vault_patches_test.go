package datastore

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// Patch 1: the official client refuses a manifest with fields it does not sign.
func TestManifestHasNoTopLevelCryptMode(t *testing.T) {
	cc, err := NewCryptConfig([32]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	m := &Manifest{BackupType: "host", BackupID: "x", BackupTime: 1, Files: []BackupFileInfo{
		{Filename: "a.mpxar.didx", CryptMode: string(CryptModeEncrypt), CSum: strings.Repeat("0", 64)},
	}}
	if err := SignManifest(m, cc); err != nil {
		t.Fatal(err)
	}
	raw, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	if _, found := top["crypt-mode"]; found {
		t.Fatalf("manifest has a top-level crypt-mode: %s", raw)
	}
	if err := VerifyManifestSignature(m, cc); err != nil {
		t.Fatal(err)
	}
}

// Patch 2: a blob that expands past the largest legal blob is refused.
func TestDecodeBlobRefusesExpansionPastTheLimit(t *testing.T) {
	var packed bytes.Buffer
	enc, err := zstd.NewWriter(&packed)
	if err != nil {
		t.Fatal(err)
	}
	zeros := make([]byte, 1<<20)
	for range MaxBlobSize/len(zeros) + 8 {
		if _, err := enc.Write(zeros); err != nil {
			t.Fatal(err)
		}
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, BlobHeaderSize, BlobHeaderSize+packed.Len())
	copy(raw, MagicCompressedBlob[:])
	binary.LittleEndian.PutUint32(raw[8:], crc32.ChecksumIEEE(packed.Bytes()))
	if _, err := DecodeBlob(nil, append(raw, packed.Bytes()...)); err == nil {
		t.Fatal("a blob past the limit was decoded")
	}
}
