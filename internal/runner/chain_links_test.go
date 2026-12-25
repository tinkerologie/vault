//go:build unix

package runner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// A link that a later run no longer had stays gone after a classic chain is
// restored, as a deleted file does. Links the chain did not make are kept.
func TestClassicChainDropsDeletedLinks(t *testing.T) {
	for _, chain := range []string{"incremental", "differential"} {
		t.Run(chain, func(t *testing.T) {
			j := newLinkJob(t, chain)
			if _, err := j.d.Exec("UPDATE storage_destinations SET dedup_enabled = 0"); err != nil {
				t.Fatal(err)
			}
			at := func(name string) string { return filepath.Join(j.src, name) }
			mustWrite(t, at("a.txt"), "a")
			mustWrite(t, at("gone.txt"), "gone")
			mustWrite(t, at("dir/keep.txt"), "keep")
			mustSymlink(t, "a.txt", at("kept"))
			mustSymlink(t, "a.txt", at("to-file"))
			mustSymlink(t, "dir", at("to-dir"))
			mustSymlink(t, "not/there", at("dangling"))
			mustSymlink(t, "../../outside", at("refused"))
			j.backup(t)
			mustWrite(t, at("b.txt"), "b")
			j.backup(t)
			for _, p := range []string{"gone.txt", "to-file", "to-dir", "dangling", "refused"} {
				mustRemove(t, at(p))
			}
			rp, _ := j.backup(t)
			if rp.BackupType != chain {
				t.Fatalf("backup type = %q, want %q", rp.BackupType, chain)
			}

			out := t.TempDir()
			mustSymlink(t, "dir", filepath.Join(out, "mine"))
			// The backup has this very link, but it is refused, so the restore
			// did not make the one that is here.
			mustSymlink(t, "../../outside", filepath.Join(out, "refused"))
			warnings := &engine.RestoreWarnings{}
			ctx := engine.WithRestoreWarnings(t.Context(), warnings)
			if err := j.r.restoreItemWithReporter(ctx, rp, "src", "folder", out, "", nil, false, restoreProgressReporter{}); err != nil {
				t.Fatal(err)
			}
			if got := warnings.List(); len(got) != 0 {
				t.Errorf("warnings about a link that this Restore Point does not have: %q", got)
			}
			for _, p := range []string{"mine", "refused"} {
				if _, err := os.Lstat(filepath.Join(out, p)); err != nil {
					t.Errorf("a link the restore did not make is gone: %v", err)
				}
				mustRemove(t, filepath.Join(out, p))
			}
			requireSameTree(t, "restored", treeOf(t, out), treeOf(t, j.src))
		})
	}
}

// A chmod alone is recorded, and restored by every later step (#1020).
func TestClassicChainRestoresChangedModes(t *testing.T) {
	for _, chain := range []string{"incremental", "differential"} {
		t.Run(chain, func(t *testing.T) {
			j := newLinkJob(t, chain)
			if _, err := j.d.Exec("UPDATE storage_destinations SET dedup_enabled = 0"); err != nil {
				t.Fatal(err)
			}
			at := func(name string) string { return filepath.Join(j.src, name) }
			mustWrite(t, at("dir/f"), "f")
			mustWrite(t, at("same"), "same")
			modes := func(root string) map[string]string {
				got := map[string]string{}
				for _, p := range []string{"dir", "dir/f", "same"} {
					info, err := os.Lstat(filepath.Join(root, p))
					if err != nil {
						t.Fatal(err)
					}
					got[p] = info.Mode().String()
				}
				return got
			}
			j.age(t)
			full, _ := j.backup(t)
			before := modes(j.src)
			for p, mode := range map[string]os.FileMode{"dir/f": 0o640, "dir": 0o750 | os.ModeSetgid} {
				if err := os.Chmod(at(p), mode); err != nil {
					t.Fatal(err)
				}
			}
			second, _ := j.backup(t)
			third, _ := j.backup(t)
			after := modes(j.src)
			for _, step := range []struct {
				rp   db.RestorePoint
				want map[string]string
			}{{full, before}, {second, after}, {third, after}} {
				out := t.TempDir()
				if err := j.restore(t, step.rp, out); err != nil {
					t.Fatal(err)
				}
				requireSameTree(t, step.rp.BackupType, modes(out), step.want)
			}
		})
	}
}
