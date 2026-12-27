package recovery

import (
	"errors"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/contents"
)

// A container's volumes are listed under their paths in the container, across
// a chain whose runs have no effective listing. A path that leaves its volume
// is not listed, and a damaged index is an error that names the run.
func TestContentsContainerVolumes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	c := Item{Name: "app", Type: "container"}
	const volumes = `[{"destination":"/config","backed_up":true,"archive":"volume_0.tar"},` +
		`{"destination":"/data","backed_up":true,"archive":"volume_1.tar"}]`
	idx := func(paths ...string) string {
		files := make([]string, 0, len(paths))
		for _, p := range paths {
			files = append(files, `{"path":"`+p+`","size":1,"mode":"0644"}`)
		}
		return `{"version":1,"files":[` + strings.Join(files, ",") + `]}`
	}
	writeClassicRun(t, root, "C", "2026-10-01_020000", "full", "2026-10-01T02:00:00Z", c, map[string]string{
		"volumes.json":            volumes,
		"volume_0.tar.index.json": idx("app.yml", "../../etc/shadow", "../configuration"),
		"volume_1.tar.index.json": idx("a.db"),
	})
	writeClassicRun(t, root, "C", "2026-10-02_020000", "incremental", "2026-10-02T02:00:00Z", c, map[string]string{
		"volumes.json":            volumes,
		"volume_1.tar.index.json": idx("b.db"),
	})
	writeClassicRun(t, root, "Bad", "2026-10-01_020000", "full", "2026-10-01T02:00:00Z", c, map[string]string{
		"volumes.json":            volumes,
		"volume_0.tar.index.json": "{",
	})
	writeClassicRun(t, root, "BadMap", "2026-10-01_020000", "full", "2026-10-01T02:00:00Z", c, map[string]string{
		"volumes.json": "{",
	})

	s := openPlain(t, root, nil)
	p, err := s.FindPoint("C/latest")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := s.Contents(p, "app")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Path, metadataDir) {
			got = append(got, e.Path)
		}
	}
	if want := "config/app.yml,data/a.db,data/b.db"; strings.Join(got, ",") != want {
		t.Errorf("contents = %v, want %s", got, want)
	}

	for ref, want := range map[string]string{"Bad/latest": "2026-10-01_020000", "BadMap/latest": "app volume map"} {
		p, err := s.FindPoint(ref)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Contents(p, "app"); !errors.Is(err, contents.ErrCorrupt) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s = %v, want ErrCorrupt naming %q", ref, err, want)
		}
	}
}
