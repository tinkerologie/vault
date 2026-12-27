package db

import "testing"

func TestRestorePointBackedUpItems(t *testing.T) {
	tests := []struct {
		name      string
		metadata  string
		wantItems []string
		wantKnown bool
	}{
		{
			name:      "item_sizes lists membership",
			metadata:  `{"item_sizes":{"plex":100,"sonarr":200}}`,
			wantItems: []string{"plex", "sonarr"},
			wantKnown: true,
		},
		{
			name:      "item_manifests lists membership for dedup",
			metadata:  `{"item_manifests":{"radarr":"ab12","seerr":"cd34"}}`,
			wantItems: []string{"radarr", "seerr"},
			wantKnown: true,
		},
		{
			name:      "union of item_sizes and item_manifests",
			metadata:  `{"item_sizes":{"plex":1},"item_manifests":{"radarr":"ab"}}`,
			wantItems: []string{"plex", "radarr"},
			wantKnown: true,
		},
		{
			name:      "item in both fields is counted once",
			metadata:  `{"item_sizes":{"plex":1},"item_manifests":{"plex":"ab","radarr":"cd"}}`,
			wantItems: []string{"plex", "radarr"},
			wantKnown: true,
		},
		{
			name:      "legacy restore point with no item metadata is unknown",
			metadata:  `{"size_bytes":1234}`,
			wantItems: nil,
			wantKnown: false,
		},
		{
			// v2026.05.03 to v2026.12.00: the manifest does not say whether the
			// classic VM was backed up.
			name:      "import of a mixed point from an earlier release is incomplete",
			metadata:  `{"imported":true,"item_manifests":{"docs":"ab"},"manifest_items":[{"name":"docs","type":"folder"},{"name":"win11","type":"vm"}]}`,
			wantItems: []string{"docs"},
			wantKnown: false,
		},
		{
			name:      "import of a deduplicated point from an earlier release is complete",
			metadata:  `{"imported":true,"item_manifests":{"docs":"ab"},"manifest_items":[{"name":"docs","type":"folder"},{"name":""}]}`,
			wantItems: []string{"docs"},
			wantKnown: true,
		},
		{
			name:      "item_sizes of an import tell which items failed",
			metadata:  `{"imported":true,"item_sizes":{"docs":1},"manifest_items":[{"name":"docs"},{"name":"failed"}]}`,
			wantItems: []string{"docs"},
			wantKnown: true,
		},
		{
			name:      "unreadable manifest_items do not hide the others",
			metadata:  `{"item_manifests":{"docs":"ab"},"manifest_items":7}`,
			wantItems: []string{"docs"},
			wantKnown: true,
		},
		{
			name:      "empty metadata is unknown",
			metadata:  ``,
			wantItems: nil,
			wantKnown: false,
		},
		{
			name:      "malformed metadata is unknown, not a panic",
			metadata:  `{not json`,
			wantItems: nil,
			wantKnown: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rp := RestorePoint{Metadata: tt.metadata}
			got, known := rp.BackedUpItems()
			if known != tt.wantKnown {
				t.Fatalf("known = %v, want %v", known, tt.wantKnown)
			}
			if len(got) != len(tt.wantItems) {
				t.Fatalf("got %d items %v, want %d %v", len(got), keys(got), len(tt.wantItems), tt.wantItems)
			}
			for _, name := range tt.wantItems {
				if _, ok := got[name]; !ok {
					t.Errorf("missing item %q in %v", name, keys(got))
				}
			}
		})
	}
}

func TestRestorePointLacks(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, metadata string
		lacks, may     []string
	}{
		{"recorded items", `{"item_sizes":{"plex":1}}`, []string{"added"}, []string{"plex"}},
		{"mixed point of an older import", `{"imported":true,"item_manifests":{"docs":"ab"},"manifest_items":[{"name":"docs"},{"name":"win11"}]}`, []string{"added"}, []string{"docs", "win11"}},
		{"classic point of an older import", `{"imported":true,"manifest_items":[{"name":"plex"}]}`, []string{"added"}, []string{"plex"}},
		{"import without an item list", `{"imported":true}`, nil, []string{"plex"}},
		{"import with an empty item list", `{"imported":true,"manifest_items":[]}`, nil, []string{"plex"}},
		{"import with an unnamed item", `{"imported":true,"manifest_items":[{"name":"plex"},{"type":"vm"}]}`, nil, []string{"plex", "win11"}},
		{"import with an unreadable item", `{"imported":true,"manifest_items":[{"name":"plex"},7]}`, nil, []string{"plex", "win11"}},
		{"unreadable metadata", `{not json`, nil, []string{"plex"}},
		{"no metadata", ``, nil, []string{"plex"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lacks := RestorePoint{Metadata: tt.metadata}.Lacks()
			for _, name := range tt.lacks {
				if !lacks(name) {
					t.Errorf("%q may be in the point, want it certain to be absent", name)
				}
			}
			for _, name := range tt.may {
				if lacks(name) {
					t.Errorf("%q is said to be absent, want it possible", name)
				}
			}
		})
	}
}

func keys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestRestorePointImageFormatAndDigestHelpers(t *testing.T) {
	if !IsSupportedImageFormat("") || !IsSupportedImageFormat(ImageFormatArchive) || !IsSupportedImageFormat(ImageFormatDigest) {
		t.Fatal("expected empty, archive, and digest formats to be supported")
	}
	if IsSupportedImageFormat("oci-v2") {
		t.Fatal("expected unknown format oci-v2 to be unsupported")
	}

	t.Run("empty and malformed metadata", func(t *testing.T) {
		for _, meta := range []string{"", "{", `{"item_sizes":{"app":1}}`} {
			rp := RestorePoint{Metadata: meta}
			if got := rp.ItemImageFormats(); len(got) != 0 {
				t.Errorf("meta %q: ItemImageFormats = %v, want empty", meta, got)
			}
			if got := rp.ItemImageDigests(); len(got) != 0 {
				t.Errorf("meta %q: ItemImageDigests = %v, want empty", meta, got)
			}
			if got := rp.UnsupportedImageFormats(); len(got) != 0 {
				t.Errorf("meta %q: UnsupportedImageFormats = %v, want empty", meta, got)
			}
		}
	})

	t.Run("supported formats and digests", func(t *testing.T) {
		rp := RestorePoint{
			Metadata: `{"item_image_formats":{"nginx":"digest","localapp":"archive"},"item_image_digests":{"nginx":"docker.io/library/nginx@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}}`,
		}
		formats := rp.ItemImageFormats()
		if formats["nginx"] != ImageFormatDigest || formats["localapp"] != ImageFormatArchive {
			t.Fatalf("ItemImageFormats = %v", formats)
		}
		digests := rp.ItemImageDigests()
		if digests["nginx"] != "docker.io/library/nginx@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" {
			t.Fatalf("ItemImageDigests = %v", digests)
		}
		if unsup := rp.UnsupportedImageFormats(); len(unsup) != 0 {
			t.Fatalf("UnsupportedImageFormats = %v, want empty", unsup)
		}
	})

	t.Run("unsupported string and non-string formats", func(t *testing.T) {
		rp := RestorePoint{
			Metadata: `{"item_image_formats":{"nginx":"digest","future":"oci-v2","weird":123}}`,
		}
		unsup := rp.UnsupportedImageFormats()
		if len(unsup) != 2 {
			t.Fatalf("UnsupportedImageFormats = %v, want 2 entries", unsup)
		}
		if unsup["future"] != "oci-v2" {
			t.Errorf("unsup[future] = %q, want oci-v2", unsup["future"])
		}
		if unsup["weird"] != "123" {
			t.Errorf("unsup[weird] = %q, want 123", unsup["weird"])
		}
	})

	t.Run("ValidateImageFormats accepts valid and rejects malformed or unsupported", func(t *testing.T) {
		validMetas := []string{
			"",
			"{",
			`{}`,
			`{"item_image_formats":null}`,
			`{"item_image_formats":{"web":"digest","local":"archive","legacy":"","empty":null}}`,
		}
		for _, meta := range validMetas {
			rp := RestorePoint{Metadata: meta}
			if bi, bf, err := rp.ValidateImageFormats(""); err != nil || bi != "" || bf != "" {
				t.Errorf("ValidateImageFormats('') on %s = (%q, %q, %v), want nil", meta, bi, bf, err)
			}
			if bi, bf, err := rp.ValidateImageFormats("web"); err != nil || bi != "" || bf != "" {
				t.Errorf("ValidateImageFormats('web') on %s = (%q, %q, %v), want nil", meta, bi, bf, err)
			}
		}

		// Malformed non-object item_image_formats rejected for both scoped and unscoped checks.
		for _, meta := range []string{
			`{"item_image_formats":["oci-v2"]}`,
			`{"item_image_formats":"oci-v2"}`,
			`{"item_image_formats":123}`,
		} {
			rp := RestorePoint{Metadata: meta}
			for _, item := range []string{"", "web"} {
				bi, bf, err := rp.ValidateImageFormats(item)
				if err == nil || bi != "" || bf == "" {
					t.Errorf("ValidateImageFormats(%q) on %s = (%q, %q, %v), want top-level error", item, meta, bi, bf, err)
				}
			}
		}

		// Per-item malformed and unsupported entries.
		rpMixed := RestorePoint{Metadata: `{"item_image_formats":{"good":"archive","num":123,"future":"oci-v2"}}`}
		if bi, bf, err := rpMixed.ValidateImageFormats("good"); err != nil || bi != "" || bf != "" {
			t.Errorf("ValidateImageFormats('good') = (%q, %q, %v), want nil", bi, bf, err)
		}
		if bi, bf, err := rpMixed.ValidateImageFormats("absent"); err != nil || bi != "" || bf != "" {
			t.Errorf("ValidateImageFormats('absent') = (%q, %q, %v), want nil", bi, bf, err)
		}
		if bi, bf, err := rpMixed.ValidateImageFormats("num"); err == nil || bi != "num" || bf != "123" {
			t.Errorf("ValidateImageFormats('num') = (%q, %q, %v), want (num, 123, err)", bi, bf, err)
		}
		if bi, bf, err := rpMixed.ValidateImageFormats("future"); err == nil || bi != "future" || bf != "oci-v2" {
			t.Errorf("ValidateImageFormats('future') = (%q, %q, %v), want (future, oci-v2, err)", bi, bf, err)
		}
		// Unscoped check reports deterministically in sorted item-name order ("future" before "num").
		if bi, bf, err := rpMixed.ValidateImageFormats(""); err == nil || bi != "future" || bf != "oci-v2" {
			t.Errorf("ValidateImageFormats('') = (%q, %q, %v), want (future, oci-v2, err)", bi, bf, err)
		}
	})
}

func TestArchivesEncrypted(t *testing.T) {
	for _, tc := range []struct {
		metadata         string
		encrypted, known bool
	}{
		{"", false, false},
		{"{", false, false},
		{`{"items":1}`, false, false},
		{`{"encryption":"age"}`, true, true},
		{`{"encryption":"none","checksums":{"a":{"x.age":"1"}}}`, false, true},
		{`{"checksums":{"a":{"data.tar.zst.age":"1"}}}`, true, true},
		{`{"checksums":{"a":{"data.tar.zst":"1"}}}`, false, true},
		{`{"checksums":{"a":{}}}`, false, false},
	} {
		encrypted, known := RestorePoint{Metadata: tc.metadata}.ArchivesEncrypted()
		if encrypted != tc.encrypted || known != tc.known {
			t.Errorf("%s = %v, %v; want %v, %v", tc.metadata, encrypted, known, tc.encrypted, tc.known)
		}
	}
}
