package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A Restore Drill's selective chain merge leaves the saved image out: the
// drill never loads it, and a second copy of a large image could push a
// small database's drill over its staging budget. A full merge keeps it.
func TestSelectiveChainMergeLeavesTheImageOut(t *testing.T) {
	t.Parallel()
	step := t.TempDir()
	writeFile458(t, filepath.Join(step, "config.json"), "{}")
	writeFile458(t, filepath.Join(step, "image.tar"), "image bytes")
	selective, full := t.TempDir(), t.TempDir()
	if err := MergeContainerChainStagingSelected(context.Background(), []string{step}, selective, []string{"/config/app.db"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(selective, "image.tar")); !os.IsNotExist(err) {
		t.Fatalf("the selective merge copied the image: %v", err)
	}
	if err := MergeContainerChainStaging(context.Background(), []string{step}, full); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(full, "image.tar")); err != nil {
		t.Fatalf("the full merge lost the image: %v", err)
	}
}

// An isolated drill restores the volumes without the saved image; an
// ordinary restore still needs it.
func TestIsolatedDrillRestoreNeedsNoImage(t *testing.T) {
	t.Parallel()
	fx := newRestoreFixture458(t, true)
	matches, _ := filepath.Glob(filepath.Join(fx.sourceDir, "image.tar*"))
	if len(matches) == 0 {
		t.Fatal("the fixture saved no image")
	}
	for _, m := range matches {
		if err := os.Remove(m); err != nil {
			t.Fatal(err)
		}
	}
	f, _ := newRestoreDaemon458()
	dest := t.TempDir()
	item := BackupItem{Name: "app", Settings: map[string]any{"restore_destination": dest}}
	ctx := WithRestoreSelection(WithIsolatedDrill(sameServerRestore(t)), []string{"/config/a.txt"})
	if err := (&ContainerHandler{cli: f}).Restore(ctx, item, fx.sourceDir, noopProgress); err != nil {
		t.Fatalf("isolated drill restore without an image: %v", err)
	}
	if err := (&ContainerHandler{cli: f}).Restore(sameServerRestore(t), BackupItem{Name: "app"}, fx.sourceDir, noopProgress); err == nil {
		t.Fatal("an ordinary restore without the image must fail")
	}
}
