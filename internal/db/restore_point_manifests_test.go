package db

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestManifestIDs(t *testing.T) {
	t.Parallel()
	hexA, hexB := strings.Repeat("ab", 32), strings.Repeat("CD", 32)
	idA, idB := ManifestID(bytes.Repeat([]byte{0xab}, 32)), ManifestID(bytes.Repeat([]byte{0xcd}, 32))
	const all = "*" // any item may be affected

	for name, tc := range map[string]struct {
		metadata   string
		row        []byte
		items      map[string]ManifestID
		ids        []ManifestID
		invalid    string // items named by the error, or all
		unreadable bool
		errText    string
		// What a restore of item "a" sees.
		found  bool
		itemID ManifestID
		refuse bool
	}{
		"no metadata":     {},
		"no manifests":    {metadata: `{"item_sizes":{"a":1}}`},
		"empty map":       {metadata: `{"item_manifests":{}}`},
		"one item":        {metadata: `{"item_manifests":{"a":"` + hexA + `"}}`, items: map[string]ManifestID{"a": idA}, ids: []ManifestID{idA}, found: true, itemID: idA},
		"one item, row":   {metadata: `{"item_manifests":{"a":"` + hexA + `"}}`, row: idA[:], items: map[string]ManifestID{"a": idA}, ids: []ManifestID{idA}, found: true, itemID: idA},
		"several items":   {metadata: `{"item_manifests":{"b":"` + hexB + `","a":"` + hexA + `"}}`, items: map[string]ManifestID{"a": idA, "b": idB}, ids: []ManifestID{idA, idB}, found: true, itemID: idA},
		"placeholder":     {metadata: `{"item_manifests":{"a":"","b":"` + hexB + `"}}`, row: idB[:], items: map[string]ManifestID{"b": idB}, ids: []ManifestID{idB}},
		"item not listed": {metadata: `{"item_manifests":{"b":"` + hexB + `"},"item_sizes":{"a":1,"b":1}}`, row: idB[:], items: map[string]ManifestID{"b": idB}, ids: []ManifestID{idB}},

		"row only":                {row: idA[:], ids: []ManifestID{idA}, found: true, itemID: idA},
		"row, same only member":   {metadata: `{"item_sizes":{"a":1}}`, row: idA[:], ids: []ManifestID{idA}, found: true, itemID: idA},
		"row, other member":       {metadata: `{"item_sizes":{"b":1}}`, row: idA[:], ids: []ManifestID{idA}, refuse: true},
		"row, several members":    {metadata: `{"item_sizes":{"a":1,"b":1}}`, row: idA[:], ids: []ManifestID{idA}, refuse: true},
		"row of the wrong length": {row: []byte{1, 2}, invalid: all, errText: "manifest_id has 2 bytes", refuse: true},

		"malformed ID":         {metadata: `{"item_manifests":{"a":"zz","b":"` + hexB + `"}}`, items: map[string]ManifestID{"b": idB}, ids: []ManifestID{idB}, invalid: "a", errText: `invalid manifest ID for item "a"`, refuse: true},
		"wrong length":         {metadata: `{"item_manifests":{"a":"abcd"}}`, invalid: "a", refuse: true},
		"too long":             {metadata: `{"item_manifests":{"a":"` + hexA + `ab"}}`, invalid: "a", refuse: true},
		"null ID":              {metadata: `{"item_manifests":{"a":null}}`, invalid: "a", refuse: true},
		"number":               {metadata: `{"item_manifests":{"a":5}}`, invalid: "a", refuse: true},
		"object":               {metadata: `{"item_manifests":{"a":{}}}`, invalid: "a", refuse: true},
		"several invalid":      {metadata: `{"item_manifests":{"c":null,"a":"zz"}}`, invalid: "a,c", errText: `invalid manifest ID for item "a", "c"`, refuse: true},
		"another item invalid": {metadata: `{"item_manifests":{"a":"` + hexA + `","b":"zz"}}`, items: map[string]ManifestID{"a": idA}, ids: []ManifestID{idA}, invalid: "b", found: true, itemID: idA},
		"invalid, valid row":   {metadata: `{"item_manifests":{"a":"zz"}}`, row: idA[:], ids: []ManifestID{idA}, invalid: "a", refuse: true},

		"map is null":     {metadata: `{"item_manifests":null}`, invalid: all, errText: "item_manifests is not an object", refuse: true},
		"map is an array": {metadata: `{"item_manifests":["` + hexA + `"]}`, invalid: all, refuse: true},
		"map is text":     {metadata: `{"item_manifests":"` + hexA + `"}`, row: idA[:], ids: []ManifestID{idA}, invalid: all, refuse: true},

		"not JSON":              {metadata: `{`, invalid: all, unreadable: true, errText: "unreadable metadata"},
		"not JSON, row":         {metadata: `{`, row: idA[:], ids: []ManifestID{idA}, invalid: all, unreadable: true, refuse: true},
		"blank":                 {metadata: ` `, invalid: all, unreadable: true},
		"not an object":         {metadata: `[]`, invalid: all, unreadable: true},
		"metadata null":         {metadata: `null`, invalid: all, unreadable: true},
		"metadata null, row":    {metadata: `null`, row: idA[:], ids: []ManifestID{idA}, invalid: all, unreadable: true, found: true, itemID: idA},
		"number does not fit":   {metadata: `{"x":1e999,"item_manifests":{"a":"` + hexA + `"}}`, items: map[string]ManifestID{"a": idA}, ids: []ManifestID{idA}, invalid: all, unreadable: true, found: true, itemID: idA},
		"wrong row, wrong item": {metadata: `{"item_manifests":{"a":"zz"}}`, row: []byte{1}, invalid: all, refuse: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rp := RestorePoint{Metadata: tc.metadata, ManifestID: tc.row}

			ids, err := rp.ManifestIDs()
			if len(ids.Items)+len(tc.items) > 0 && !reflect.DeepEqual(ids.Items, tc.items) {
				t.Errorf("Items = %x, want %x", ids.Items, tc.items)
			}
			if got := ids.All(); len(got)+len(tc.ids) > 0 && !reflect.DeepEqual(got, tc.ids) {
				t.Errorf("All = %x, want %x", got, tc.ids)
			}
			var fault *ManifestIDsError
			if errors.As(err, &fault) != (tc.invalid != "") || (err != nil) != (tc.invalid != "") {
				t.Fatalf("err = %v, want a fault: %t", err, tc.invalid != "")
			}
			if fault != nil {
				named := strings.Join(fault.Items, ",")
				if named == "" {
					named = all
				}
				if named != tc.invalid || fault.Unreadable != tc.unreadable || !strings.Contains(err.Error(), tc.errText) {
					t.Errorf("fault = %+v, want items %q, unreadable %t, text %q", fault, tc.invalid, tc.unreadable, tc.errText)
				}
			}

			id, found, err := rp.ItemManifest("a")
			if found != tc.found || id != tc.itemID || errors.Is(err, ErrInvalidItemManifest) != tc.refuse || (err != nil) != tc.refuse {
				t.Errorf("ItemManifest = %x, %t, %v; want %x, %t, refused %t", id, found, err, tc.itemID, tc.found, tc.refuse)
			}
		})
	}
}

func TestSidecarManifestIDs(t *testing.T) {
	t.Parallel()
	hexA := strings.Repeat("ab", 32)
	idA := ManifestID(bytes.Repeat([]byte{0xab}, 32))
	for name, tc := range map[string]struct {
		manifest string
		ids      []ManifestID
		wantErr  bool
		row      []byte
	}{
		"classic run":  {manifest: `{"items":[]}`},
		"null":         {manifest: `{"item_manifests":null}`},
		"valid":        {manifest: `{"item_manifests":{"a":"` + hexA + `","vm":""}}`, ids: []ManifestID{idA}, row: idA[:]},
		"malformed":    {manifest: `{"item_manifests":{"a":"` + hexA + `","b":"zz"}}`, ids: []ManifestID{idA}, wantErr: true},
		"only invalid": {manifest: `{"item_manifests":{"b":"zz"}}`, wantErr: true},
		"not text":     {manifest: `{"item_manifests":{"b":5}}`, wantErr: true},
		"not a map":    {manifest: `{"item_manifests":["b"]}`, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var m map[string]any
			if err := json.Unmarshal([]byte(tc.manifest), &m); err != nil {
				t.Fatal(err)
			}
			ids, err := SidecarManifestIDs(m)
			var fault *ManifestIDsError
			if errors.As(err, &fault) != tc.wantErr || (err != nil) != tc.wantErr {
				t.Errorf("err = %v, want a fault: %t", err, tc.wantErr)
			}
			if got := ids.All(); len(got)+len(tc.ids) > 0 && !reflect.DeepEqual(got, tc.ids) {
				t.Errorf("ids = %x, want %x", got, tc.ids)
			}
			// An imported point is accepted and refused as its manifest is.
			imported := ImportedRestorePoint(m, ImportedRun{})
			again, err := imported.ManifestIDs()
			if (err != nil) != tc.wantErr || !reflect.DeepEqual(again.All(), ids.All()) {
				t.Errorf("after the import: ids = %x, err = %v", again.All(), err)
			}
			if !bytes.Equal(imported.ManifestID, tc.row) {
				t.Errorf("row = %x, want %x", imported.ManifestID, tc.row)
			}
		})
	}
	if _, err := SidecarManifestIDs(map[string]any{"item_manifests": func() {}}); err == nil {
		t.Error("a value that cannot be encoded was accepted")
	}
}
