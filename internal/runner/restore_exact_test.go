//go:build unix

package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// exactJobs runs test for a classic and a Deduplicated Destination.
func exactJobs(t *testing.T, chain string, test func(t *testing.T, j *linkJob)) {
	for _, kind := range []string{"classic", "dedup"} {
		t.Run(kind+" "+chain, func(t *testing.T) {
			j := newLinkJob(t, chain)
			if kind == "classic" {
				if _, err := j.d.Exec("UPDATE storage_destinations SET dedup_enabled = 0"); err != nil {
					t.Fatal(err)
				}
			}
			test(t, j)
		})
	}
}

// Every point of a chain restores as the folder was, also when a path was a
// file, a folder and a link in turn (#1032).
func TestChainRestoresPathsThatChangedType(t *testing.T) {
	for _, chain := range []string{"incremental", "differential"} {
		exactJobs(t, chain, func(t *testing.T, j *linkJob) {
			at := func(name string) string { return filepath.Join(j.src, name) }
			remove := func(name string) {
				if err := os.RemoveAll(at(name)); err != nil {
					t.Fatal(err)
				}
			}
			type captured struct {
				rp   db.RestorePoint
				tree map[string]string
			}
			var points []captured
			capture := func() {
				j.age(t)
				rp, _ := j.backup(t)
				points = append(points, captured{rp, treeOf(t, j.src)})
			}

			mustWrite(t, at("real/in"), "real")
			mustWrite(t, at("file-dir"), "file")
			mustWrite(t, at("dir-file/in/deep"), "deep")
			mustWrite(t, at("dir-link/in"), "in")
			mustWrite(t, at("gone-between"), "file")
			mustSymlink(t, "real", at("link-dir"))
			capture()

			remove("file-dir")
			mustWrite(t, at("file-dir/in"), "in")
			remove("dir-file")
			mustWrite(t, at("dir-file"), "file")
			if err := os.Chmod(at("dir-file"), 0o755); err != nil {
				t.Fatal(err)
			}
			remove("dir-link")
			mustSymlink(t, "real", at("dir-link"))
			remove("gone-between")
			mustWrite(t, at("gone-between/in"), "in")
			remove("link-dir")
			mustWrite(t, at("link-dir/in"), "in")
			capture()

			remove("gone-between")
			remove("file-dir")
			mustSymlink(t, "real", at("file-dir"))
			capture()

			for i, p := range points {
				out := t.TempDir()
				if err := j.restore(t, p.rp, out); err != nil {
					t.Fatalf("restore point %d: %v", i+1, err)
				}
				requireSameTree(t, "restored", treeOf(t, out), p.tree)
			}
		})
	}
}

// Names keep their spaces and their bytes (#1033, #1034).
func TestRestoreKeepsExactNames(t *testing.T) {
	exactJobs(t, "incremental", func(t *testing.T, j *linkJob) {
		names := []string{"same.txt", " same.txt", "same.txt ", " ", "d/f", " d/f", "d /f", "x/ ", "new\nline", "back\\slash", "caf\xe9.txt", "caf\xe8.txt", "\xff/f", "\xfe/f"}
		for _, name := range names {
			if err := os.MkdirAll(filepath.Join(j.src, filepath.Dir(name)), 0o755); err != nil {
				t.Skipf("this filesystem does not take %q: %v", name, err)
			}
			if err := os.WriteFile(filepath.Join(j.src, name), []byte("body of "+name), 0o644); err != nil {
				t.Skipf("this filesystem does not take %q: %v", name, err)
			}
		}
		mustSymlink(t, "same.txt", filepath.Join(j.src, " link"))
		j.age(t)
		full, _ := j.backup(t)
		want := treeOf(t, j.src)
		mustWrite(t, filepath.Join(j.src, "later"), "later")
		second, _ := j.backup(t)
		wantSecond := treeOf(t, j.src)
		for _, step := range []struct {
			rp   db.RestorePoint
			want map[string]string
		}{{full, want}, {second, wantSecond}} {
			out := t.TempDir()
			if err := j.restore(t, step.rp, out); err != nil {
				t.Fatal(err)
			}
			requireSameTree(t, step.rp.BackupType, treeOf(t, out), step.want)
		}

		// The picker names a file as the listing shows it.
		out := t.TempDir()
		if err := j.restore(t, second, out, " same.txt", "caf\uFFFD.txt"); err != nil {
			t.Fatal(err)
		}
		if got := treeOf(t, out); len(got) != 3 || got[" same.txt"] != want[" same.txt"] || got["caf\xe9.txt"] != want["caf\xe9.txt"] {
			t.Fatalf("partial restore gave %q", got)
		}
	})
}

// The backed-up folder itself gets its mode and owner back, unless the user
// chose a folder that was there before (#1035).
func TestRestoreSetsModeAndOwnerOfTheFolderItself(t *testing.T) {
	access := func(t *testing.T, dir string) string {
		t.Helper()
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		return info.Mode().String() + " " + linkTestOwner(info)
	}
	exactJobs(t, "incremental", func(t *testing.T, j *linkJob) {
		mustWrite(t, filepath.Join(j.src, "a"), "a")
		set := func(mode os.FileMode, id int) string {
			if os.Geteuid() == 0 {
				if err := os.Chown(j.src, id, id+1); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(j.src, mode); err != nil {
				t.Fatal(err)
			}
			return access(t, j.src)
		}
		wantFull := set(0o770|os.ModeSetgid, 99)
		full, _ := j.backup(t)
		wantSecond := set(0o711, 1000)
		mustWrite(t, filepath.Join(j.src, "b"), "b")
		second, _ := j.backup(t)

		for _, step := range []struct {
			rp   db.RestorePoint
			want string
		}{{full, wantFull}, {second, wantSecond}} {
			out := filepath.Join(t.TempDir(), "new")
			if err := j.restore(t, step.rp, out); err != nil {
				t.Fatal(err)
			}
			if got := access(t, out); got != step.want {
				t.Errorf("new folder: %s, want %s", got, step.want)
			}

			existing := t.TempDir()
			before := access(t, existing)
			if err := j.restore(t, step.rp, existing); err != nil {
				t.Fatal(err)
			}
			if got := access(t, existing); got != before {
				t.Errorf("a folder that was there before changed from %s to %s", before, got)
			}

			if err := j.restore(t, step.rp, ""); err != nil {
				t.Fatal(err)
			}
			if got := access(t, j.src); got != step.want {
				t.Errorf("original location: %s, want %s", got, step.want)
			}
		}
	})
}

// A partial restore of a file that the Restore Point does not have fails and
// names it, also when an older step of the chain has it (#1036).
func TestPartialRestoreRefusesMissingFiles(t *testing.T) {
	exactJobs(t, "incremental", func(t *testing.T, j *linkJob) {
		mustWrite(t, filepath.Join(j.src, "deleted"), "old")
		mustWrite(t, filepath.Join(j.src, "dir/kept"), "kept")
		full, _ := j.backup(t)
		mustRemove(t, filepath.Join(j.src, "deleted"))
		mustWrite(t, filepath.Join(j.src, "new"), "new")
		second, _ := j.backup(t)

		for _, tt := range []struct {
			rp      db.RestorePoint
			missing string
			files   []string
		}{{full, "new", []string{"new"}}, {second, "deleted", []string{"deleted", "dir"}}} {
			err := j.restore(t, tt.rp, t.TempDir(), tt.files...)
			if err == nil || !strings.Contains(err.Error(), "does not contain: "+tt.missing) {
				t.Errorf("%s: %v", tt.missing, err)
			}
		}
		out := t.TempDir()
		if err := j.restore(t, second, out, "dir", "new"); err != nil {
			t.Fatal(err)
		}
		if got := treeOf(t, out); len(got) != 3 {
			t.Fatalf("partial restore gave %v", got)
		}
	})
}
