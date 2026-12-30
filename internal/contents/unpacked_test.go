package contents_test

import (
	"errors"
	"testing"

	"github.com/tinkerologie/vault/internal/contents"
	"github.com/tinkerologie/vault/internal/engine"
)

func listOf(names ...string) engine.TarIndex {
	idx := engine.TarIndex{Version: 1}
	for _, n := range names {
		idx.Files = append(idx.Files, file(n))
	}
	return idx
}

// An item whose trees are not packed lists like the same item with archives
// (#1120).
func TestUnpackedItem(t *testing.T) {
	list := func(itemType, archive string, files []string, volumes []byte, trees map[string]engine.TarIndex) (contents.Listing, error) {
		item := contents.UnpackedItem(files, volumes, trees)
		return (&contents.Reader{}).List(t.Context(), contents.Query{
			Name: "x", Type: itemType, Archive: archive, FromArchives: true, Chain: []contents.Step{{Item: item}},
		})
	}
	paths := func(l contents.Listing) string {
		out := ""
		for _, f := range l.Files {
			out += f.Path + " "
		}
		return out
	}
	for name, tc := range map[string]struct {
		itemType, archive string
		files             []string
		volumes           []byte
		trees             map[string]engine.TarIndex
		want              string
		wantErr           error
	}{
		"folder":      {itemType: "folder", files: []string{"folder_meta.json"}, trees: map[string]engine.TarIndex{"data": listOf("b", "a/c")}, want: "b a/c "},
		"by archive":  {itemType: "folder", archive: "data.tar", trees: map[string]engine.TarIndex{"data": listOf("b")}, want: "b "},
		"no such one": {itemType: "folder", archive: "other.tar", trees: map[string]engine.TarIndex{"data": listOf("b")}, wantErr: contents.ErrNoListing},
		"empty":       {itemType: "folder", trees: map[string]engine.TarIndex{"data": listOf()}},
		"nothing":     {itemType: "plugin", files: []string{"x.plg"}, wantErr: contents.ErrNoListing},
		"container": {
			itemType: "container", files: []string{"config.json", "image.tar"},
			volumes: volumesJSON(stored("/config", "volume_a.tar.zst"), stored("/config/cache", "volume_b.tar"), skipped("/media", "excluded")),
			trees:   map[string]engine.TarIndex{"volume_a": listOf("app.db", "cache/hidden"), "volume_b": listOf("f")},
			want:    "/config/app.db /config/cache/f ",
		},
	} {
		t.Run(name, func(t *testing.T) {
			l, err := list(tc.itemType, tc.archive, tc.files, tc.volumes, tc.trees)
			if !errors.Is(err, tc.wantErr) || paths(l) != tc.want || err == nil && l.Incomplete() != nil {
				t.Errorf("listed %q, gaps %v, error %v; want %q, %v", paths(l), l.Gaps, err, tc.want, tc.wantErr)
			}
		})
	}
	l, err := list("container", "", nil, volumesJSON(stored("/config", "volume_a.tar")), nil)
	if err != nil || len(l.Gaps) != 1 || l.Gaps[0].Volume != "/config" {
		t.Errorf("a container that lost a volume: %+v, %v", l, err)
	}
	l, err = list("folder", "", nil, nil, map[string]engine.TarIndex{"data": listOf("b"), "more": listOf("c")})
	if err != nil || len(l.Gaps) != 1 || !errors.Is(l.Gaps[0].Err, contents.ErrAmbiguous) {
		t.Errorf("two trees: %+v, %v", l, err)
	}
	if _, err := contents.UnpackedItem([]string{"config.json"}, nil, nil).Open("config.json"); !errors.Is(err, contents.ErrMissing) {
		t.Errorf("opening a file that was not given: %v", err)
	}
}
