package datastore

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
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

// Patch 5: a chunk must hold what the index says.
func TestDecodeSizedBlob(t *testing.T) {
	cc, err := NewCryptConfig([32]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"compressed": bytes.Repeat([]byte("ab"), 5000), "too small to compress": []byte("abc"),
	} {
		plain, err := EncodeCompressedBlob(nil, data)
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := EncodeEncryptedBlob(nil, data, cc, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, blob := range []struct {
			raw []byte
			cc  *CryptConfig
		}{{plain, nil}, {sealed, cc}} {
			if got, err := DecodeSizedBlob(blob.raw, blob.cc, len(data)); err != nil || !bytes.Equal(got, data) {
				t.Errorf("%s: %d bytes, %v", name, len(got), err)
			}
			for _, max := range []int{len(data), len(data) + 1} {
				if got, err := DecodeBlobMax(blob.raw, blob.cc, max); err != nil || !bytes.Equal(got, data) {
					t.Errorf("%s: at most %d: %d bytes, %v", name, max, len(got), err)
				}
			}
			if _, err := DecodeBlobMax(blob.raw, blob.cc, len(data)-1); !errors.Is(err, ErrBlobTooLarge) {
				t.Errorf("%s: a blob past the limit: %v", name, err)
			}
			for _, size := range []int{0, len(data) - 1, len(data) + 1} {
				if _, err := DecodeSizedBlob(blob.raw, blob.cc, size); err == nil {
					t.Errorf("%s: accepted as %d bytes", name, size)
				}
			}
		}
	}
}

// Patch 4: the signature covers the text as it was downloaded, and the result
// holds only what was signed.
func TestVerifyManifest(t *testing.T) {
	cc, err := NewCryptConfig([32]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewCryptConfig([32]byte{2})
	if err != nil {
		t.Fatal(err)
	}
	signed := `"backup-type":"host","backup-id":"x","backup-time":1,"files":[{"filename":"a.blob","crypt-mode":"encrypt","csum":"00","size":1}]`
	canonical := `{"backup-id":"x","backup-time":1,"backup-type":"host","files":[{"crypt-mode":"encrypt","csum":"00","filename":"a.blob","size":1}]%s}`
	sign := func(extra string) string {
		tag := cc.AuthTag([]byte(strings.Replace(canonical, "%s", extra, 1)))
		return hex.EncodeToString(tag[:])
	}
	sig := sign("")
	for name, tc := range map[string]struct {
		raw string
		cc  *CryptConfig
		ok  bool
	}{
		"as signed":              {`{` + signed + `,"signature":"` + sig + `","unprotected":{"key-fingerprint":"aa"}}`, cc, true},
		"a field of a later PBS": {`{` + signed + `,"later":7,"signature":"` + sign(`,"later":7`) + `"}`, cc, true},
		"added field":            {`{` + signed + `,"later":7,"signature":"` + sig + `"}`, cc, false},
		"field in other case":    {`{` + signed + `,"Files":[],"signature":"` + sig + `"}`, cc, false},
		"another key":            {`{` + signed + `,"signature":"` + sig + `"}`, other, false},
		"changed":                {`{` + strings.Replace(signed, "encrypt", "none", 1) + `,"signature":"` + sig + `"}`, cc, false},
		"no signature":           {`{` + signed + `}`, cc, false},
		"empty signature":        {`{` + signed + `,"signature":""}`, cc, false},
		"null":                   {`null`, cc, false},
		"null field":             {`{` + signed + `,"x":null,"signature":"` + sig + `"}`, cc, false},
		"no JSON":                {`x`, cc, false},
	} {
		m, err := VerifyManifest([]byte(tc.raw), tc.cc)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), sig) {
			t.Errorf("%s: the error holds the signature", name)
		}
		if err == nil && (m.BackupID != "x" || len(m.Files) != 1 || m.Files[0].Filename != "a.blob" || m.Signature == "") {
			t.Errorf("%s: %+v", name, m)
		}
	}

	// The first of two lists must not leave anything in the second one.
	twice := `{"files":[{"filename":"evil","crypt-mode":"none","csum":"11","size":9}],` + signed + `,"signature":"` + sig + `"}`
	if m, err := VerifyManifest([]byte(twice), cc); err != nil || m.Files[0] != (BackupFileInfo{Filename: "a.blob", CryptMode: "encrypt", CSum: "00", Size: 1}) {
		t.Errorf("repeated key: %+v, %v", m, err)
	}
	m := &Manifest{BackupID: "y", Files: []BackupFileInfo{}, Signature: sig}
	if err := VerifyManifestSignature(m, cc); err == nil || strings.Contains(err.Error(), "expected") {
		t.Errorf("changed manifest: %v", err)
	}
}
