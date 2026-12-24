package engine

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/dedup"
)

// escapingLinks has five relative links that lead outside the item, and two
// that are restored.
var escapingLinks = map[string]string{
	"real.txt": "file real",
	"ok":       "link real.txt",
	"abs":      "link /outside/secret-target",
	"a":        "link ../secret-target",
	"b":        "link ../secret-target",
	"c":        "link ../secret-target",
	"d":        "link ../secret-target",
	"sub/e":    "link ../../secret-target",
}

func requireSkippedLinksWarning(t *testing.T, w *RestoreWarnings, want ...string) {
	t.Helper()
	got := w.List()
	if len(got) != 1 {
		t.Fatalf("warnings = %q, want exactly one for the item", got)
	}
	for _, part := range want {
		if !strings.Contains(got[0], part) {
			t.Errorf("warning %q does not contain %q", got[0], part)
		}
	}
	if strings.Contains(got[0], "secret-target") {
		t.Errorf("warning %q names a link target", got[0])
	}
}

func TestRestoreWarnsOnceAboutLinksLeftOut(t *testing.T) {
	want := []string{"5 symbolic links", `"a", "b", "c"`, "and 2 more"}

	t.Run("dedup", func(t *testing.T) {
		repo, _, cleanup := dedup.NewTestRepoForEngine(t)
		defer cleanup()
		_, id := linkManifest(t, repo, escapingLinks)
		w := &RestoreWarnings{}
		if err := restoreLinkManifest(WithRestoreWarnings(t.Context(), w), repo, id, t.TempDir(), nil); err != nil {
			t.Fatal(err)
		}
		requireSkippedLinksWarning(t, w, want...)
	})

	src := t.TempDir()
	linkFixture(t, src, escapingLinks)
	step := func(name string) string {
		dir := t.TempDir()
		if err := tarDirectory(t.Context(), src, filepath.Join(dir, name), nil, CompressionNone); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	// Folder, plugin and single-point container restores all extract here. A
	// chain extracts each step in turn, and the item still gets one warning.
	t.Run("classic chain", func(t *testing.T) {
		archive := filepath.Join(step("data.tar"), "data.tar")
		w, dest := &RestoreWarnings{}, t.TempDir()
		for range 2 {
			if err := untarDirectoryFiltered(WithRestoreWarnings(t.Context(), w), archive, dest, nil); err != nil {
				t.Fatal(err)
			}
		}
		requireSkippedLinksWarning(t, w, want...)
	})

	// The merge of a container chain drops the links before the restore sees
	// them.
	t.Run("container chain merge", func(t *testing.T) {
		w := &RestoreWarnings{}
		steps := []string{step("volume_0.tar"), step("volume_0.tar")}
		if err := MergeContainerChainStaging(WithRestoreWarnings(t.Context(), w), steps, t.TempDir()); err != nil {
			t.Fatal(err)
		}
		requireSkippedLinksWarning(t, w, want...)
	})
}

// A left-out link that a later step replaced or no longer has is not reported.
func TestContainerChainMergeForgetsLinksThatAreGone(t *testing.T) {
	src := t.TempDir()
	step := func() string {
		archive := filepath.Join(t.TempDir(), "volume_0.tar")
		if err := tarDirectory(t.Context(), src, archive, nil, CompressionNone); err != nil {
			t.Fatal(err)
		}
		if err := WriteEffectiveListing(src, archive, nil); err != nil {
			t.Fatal(err)
		}
		return filepath.Dir(archive)
	}
	linkFixture(t, src, escapingLinks)
	steps := []string{step()}
	for _, name := range []string{"a", "b", "c", "d"} {
		if err := os.Remove(filepath.Join(src, name)); err != nil {
			t.Fatal(err)
		}
	}
	linkFixture(t, src, map[string]string{"a": "file now a file", "b": "dir"})
	steps = append(steps, step())

	w := &RestoreWarnings{}
	if err := MergeContainerChainStaging(WithRestoreWarnings(t.Context(), w), steps, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	requireSkippedLinksWarning(t, w, "1 symbolic link,", `"sub/e"`)
}

// Without a listing, a file or directory at the path still settles it.
func TestExtractedEntriesSettleSkippedLinks(t *testing.T) {
	src, dest := t.TempDir(), t.TempDir()
	linkFixture(t, src, map[string]string{"a": "file a", "b": "dir"})
	if err := os.Link(filepath.Join(src, "a"), filepath.Join(src, "c")); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "data.tar")
	if err := tarDirectory(t.Context(), src, archive, nil, CompressionNone); err != nil {
		t.Fatal(err)
	}
	w := &RestoreWarnings{}
	for _, name := range []string{"a", "b", "c", "other"} {
		w.linkSkipped(filepath.Join(dest, name), name)
	}
	if err := untarDirectoryFiltered(WithRestoreWarnings(t.Context(), w), archive, dest, nil); err != nil {
		t.Fatal(err)
	}
	requireSkippedLinksWarning(t, w, "1 symbolic link,", `"other"`)
}

// A link that a later step of the chain restores is not reported.
func TestRestoreWarningsForgetALinkRestoredLater(t *testing.T) {
	base := t.TempDir()
	w := &RestoreWarnings{}
	w.add("first")
	ctx := WithRestoreWarnings(t.Context(), w)
	target := filepath.Join(base, "link")
	if created, err := restoreSymlink(ctx, base, target, "link", "../out", -1, -1); err != nil || created {
		t.Fatalf("created = %v, err = %v", created, err)
	}
	if got := w.List(); len(got) != 2 || got[0] != "first" || !strings.Contains(got[1], "1 symbolic link,") {
		t.Fatalf("warnings = %q", got)
	}
	if err := os.WriteFile(filepath.Join(base, "in"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if created, err := restoreSymlink(ctx, base, target, "link", "in", -1, -1); err != nil || !created {
		t.Fatalf("created = %v, err = %v", created, err)
	}
	if got := w.List(); !slices.Equal(got, []string{"first"}) {
		t.Fatalf("warnings = %q", got)
	}
}
