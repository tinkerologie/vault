package runner

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
)

func TestRestoreDestinations(t *testing.T) {
	for _, tc := range []struct {
		name, destination string
		names             []string
		want              map[string]string
	}{
		{"one item goes to the location itself", "/mnt/out", []string{"data"}, map[string]string{"data": "/mnt/out"}},
		{"one item named twice", "/mnt/out", []string{"data", "data"}, map[string]string{"data": "/mnt/out"}},
		{"original locations", "", []string{"a", "b"}, map[string]string{"a": "", "b": ""}},
		{"several items", "/mnt/out", []string{"a", "b"}, map[string]string{"a": "/mnt/out/a", "b": "/mnt/out/b"}},
		{"same last folder name", "/mnt/out", []string{"/x/data", "/y/Data", "data (2)"}, map[string]string{
			"/x/data": "/mnt/out/data", "/y/Data": "/mnt/out/Data (2)", "data (2)": "/mnt/out/data (2) (2)",
		}},
		{"names that are no folder", "/mnt/out", []string{"..", "."}, map[string]string{"..": "/mnt/out/item", ".": "/mnt/out/item (2)"}},
	} {
		if got := RestoreDestinations(tc.destination, tc.names); !maps.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// folderJob1037 is a Job with one folder item per path, all of its own name.
func folderJob1037(t *testing.T, kind string, names []string, paths []string) *linkJob {
	t.Helper()
	j := newLinkJob(t, "full")
	if kind == "classic" {
		if _, err := j.d.Exec("UPDATE storage_destinations SET dedup_enabled = 0"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := j.d.Exec("DELETE FROM job_items"); err != nil {
		t.Fatal(err)
	}
	for i, name := range names {
		settings, err := json.Marshal(map[string]any{"path": paths[i]})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := j.d.AddJobItem(db.JobItem{JobID: j.jobID, ItemType: "folder", ItemName: name, ItemID: paths[i], Settings: string(settings)}); err != nil {
			t.Fatal(err)
		}
	}
	return j
}

func (j *linkJob) newestPoint(t *testing.T) db.RestorePoint {
	t.Helper()
	j.r.RunJobManual(j.jobID)
	points, err := j.d.ListRestorePoints(j.jobID)
	if err != nil || len(points) == 0 {
		t.Fatalf("no Restore Point: %v", err)
	}
	return slices.MaxFunc(points, func(a, b db.RestorePoint) int { return cmp.Compare(a.ID, b.ID) })
}

func (j *linkJob) lastRun(t *testing.T) db.JobRun {
	t.Helper()
	runs, err := j.d.GetJobRuns(j.jobID, 1)
	if err != nil || len(runs) != 1 {
		t.Fatalf("no run: %v", err)
	}
	return runs[0]
}

// Several folders restored to one custom location each keep all their files,
// and pre-flight names the folder of each (#1037).
func TestRestoreSeveralFoldersToOneLocation(t *testing.T) {
	stubFreeSpace(t, 1<<40)
	for _, kind := range []string{"classic", "dedup"} {
		t.Run(kind, func(t *testing.T) {
			src := t.TempDir()
			names, paths := []string{"one", "two"}, []string{filepath.Join(src, "one"), filepath.Join(src, "two")}
			for i, path := range paths {
				mustWrite(t, filepath.Join(path, "same.txt"), names[i])
				mustWrite(t, filepath.Join(path, "only-"+names[i]), names[i])
			}
			j := folderJob1037(t, kind, names, paths)
			rp := j.newestPoint(t)
			out := t.TempDir()

			job, err := j.d.GetJob(j.jobID)
			if err != nil {
				t.Fatal(err)
			}
			opts := PreflightRestoreOptions{Destination: out, Items: names, ItemTypes: map[string]string{"one": "folder", "two": "folder"}}
			c := checkByID(j.r.PreflightRestore(t.Context(), job, rp, opts), "locations")
			if c.Status != "ok" || !strings.Contains(c.Detail, filepath.Join(out, "one")) || !strings.Contains(c.Detail, filepath.Join(out, "two")) {
				t.Errorf("locations = %+v", c)
			}

			// Clearing must not remove the item restored just before.
			j.r.RunRestore(rp, []RestoreTarget{{Name: "one", Type: "folder", CleanDestination: true}, {Name: "two", Type: "folder", CleanDestination: true}}, out, "")
			if run := j.lastRun(t); run.Status != "completed" {
				t.Fatalf("restore = %s %s", run.Status, run.Log)
			}
			for i, name := range names {
				requireSameTree(t, name, treeOf(t, filepath.Join(out, name)), treeOf(t, paths[i]))
			}

			single := t.TempDir()
			j.r.RunRestore(rp, []RestoreTarget{{Name: "one", Type: "folder"}}, single, "")
			requireSameTree(t, "one item", treeOf(t, single), treeOf(t, paths[0]))
		})
	}
}

// A name that two folders share does not say which one the backup holds, so
// nothing is written to either original location (#1037).
func TestRestoreRefusesAnAmbiguousOriginalLocation(t *testing.T) {
	stubFreeSpace(t, 1<<40)
	for _, kind := range []string{"classic", "dedup"} {
		t.Run(kind, func(t *testing.T) {
			src := t.TempDir()
			paths := []string{filepath.Join(src, "a", "data"), filepath.Join(src, "b", "data")}
			for _, path := range paths {
				mustWrite(t, filepath.Join(path, "f"), path)
			}
			j := folderJob1037(t, kind, []string{"data", "other"}, paths)
			rp := j.newestPoint(t)
			if _, err := j.d.Exec("UPDATE job_items SET item_name = 'data'"); err != nil {
				t.Fatal(err)
			}
			before := treeOf(t, src)
			err := j.r.RestoreItem(rp, "data", "folder", "", "")
			if !errors.Is(err, ErrAmbiguousRestoreItem) {
				t.Errorf("restore = %v, want a refusal", err)
			}
			requireSameTree(t, "originals", treeOf(t, src), before)

			job, err := j.d.GetJob(j.jobID)
			if err != nil {
				t.Fatal(err)
			}
			res := j.r.PreflightRestore(t.Context(), job, rp, PreflightRestoreOptions{Items: []string{"data"}, ItemTypes: map[string]string{"data": "folder"}})
			if c := checkByID(res, "locations"); res.OK || c.Status != "fail" {
				t.Errorf("pre-flight ok = %v, locations = %+v", res.OK, c)
			}
			out := t.TempDir()
			if err := j.r.RestoreItem(rp, "data", "folder", out, ""); err != nil {
				t.Errorf("a custom location settles it, got %v", err)
			}
		})
	}
	r, d, _ := setupTestRunner(t)
	_ = d.Close()
	if err := r.CheckOriginalLocation(1, "data", "folder", ""); err == nil {
		t.Error("unreadable Job items must stop the restore")
	}
}

// Pre-flight and the restore agree on the passphrase after it was changed, and
// after the Job's encryption was turned off or on (#1038).
func TestPreflightReadsTheRestorePointsOwnEncryption(t *testing.T) {
	stubFreeSpace(t, 1<<40)
	const first, second = "first-1038", "second-1038"
	j := folderJob1037(t, "classic", []string{"src"}, []string{t.TempDir()})
	items, err := j.d.GetJobItems(j.jobID)
	if err != nil {
		t.Fatal(err)
	}
	src := items[0].ItemID
	set := func(encryption, passphrase string) {
		t.Helper()
		hash, err := crypto.HashPassphrase(passphrase)
		if err != nil {
			t.Fatal(err)
		}
		if err := j.d.SetSetting("encryption_passphrase", passphrase); err != nil {
			t.Fatal(err)
		}
		if err := j.d.SetSetting("encryption_passphrase_hash", hash); err != nil {
			t.Fatal(err)
		}
		if _, err := j.d.Exec("UPDATE jobs SET encryption = ?, backup_type_chain = 'incremental'", encryption); err != nil {
			t.Fatal(err)
		}
	}
	capture := func(name string) db.RestorePoint {
		t.Helper()
		mustWrite(t, filepath.Join(src, name), name)
		return j.newestPoint(t)
	}
	set("none", first)
	plain := capture("a")
	if _, err := j.d.Exec("UPDATE restore_points SET backup_type = 'full'"); err != nil {
		t.Fatal(err)
	}
	set("age", first)
	old := capture("b")
	set("age", second)
	// Vault starts a new Full Backup here, so chain the two by hand: an older
	// version could leave such a chain.
	mixed := capture("c")
	mixed.BackupType, mixed.ParentRestorePointID = "incremental", old.ID
	if _, err := j.d.Exec("UPDATE restore_points SET backup_type = 'incremental', parent_restore_point_id = ? WHERE id = ?", old.ID, mixed.ID); err != nil {
		t.Fatal(err)
	}

	noNames := old
	noNames.Metadata = "{}"
	for _, tc := range []struct {
		name, encryption, passphrase string
		rp                           db.RestorePoint
		status, code                 string
	}{
		{"old passphrase", "age", first, old, "ok", ""},
		{"new passphrase", "age", second, old, "fail", PreflightPassphraseWrong},
		{"none", "age", "", old, "fail", PreflightPassphraseRequired},
		{"encryption turned off since", "none", "", old, "fail", PreflightPassphraseRequired},
		{"encryption turned off since, passphrase", "none", first, old, "ok", ""},
		{"file names not recorded", "none", first, noNames, "ok", ""},
		{"file names not recorded, no passphrase", "none", "", noNames, "fail", PreflightPassphraseRequired},
		{"plain backup, encryption turned on since", "age", "", plain, "skip", ""},
		{"chain with two passphrases", "age", second, mixed, "fail", PreflightPassphraseWrong},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set(tc.encryption, second)
			job, err := j.d.GetJob(j.jobID)
			if err != nil {
				t.Fatal(err)
			}
			for _, selection := range [][]string{{"src"}, nil} {
				c := checkByID(j.r.PreflightRestore(t.Context(), job, tc.rp, PreflightRestoreOptions{Passphrase: tc.passphrase, Items: selection}), "decryptable")
				if c.Status != tc.status || c.Code != tc.code {
					t.Errorf("decryptable = %+v, want %s %q", c, tc.status, tc.code)
				}
			}
			err = j.r.RestoreItem(tc.rp, "src", "folder", t.TempDir(), tc.passphrase)
			if (err == nil) != (tc.status != "fail") {
				t.Errorf("pre-flight says %s but the restore gives %v", tc.status, err)
			}
			if tc.code == PreflightPassphraseRequired && (err == nil || !strings.Contains(err.Error(), "enter the Backup Passphrase")) {
				t.Errorf("restore without a passphrase = %v", err)
			}
		})
	}

	t.Run("damaged file", func(t *testing.T) {
		dir := filepath.Join(storagePath1038(t, j), old.StoragePath, "src")
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if err := os.WriteFile(filepath.Join(dir, e.Name()), []byte("junk"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		job, err := j.d.GetJob(j.jobID)
		if err != nil {
			t.Fatal(err)
		}
		opts := PreflightRestoreOptions{Passphrase: first, Items: []string{"src"}}
		if c := checkByID(j.r.PreflightRestore(t.Context(), job, old, opts), "decryptable"); c.Status != "warn" {
			t.Errorf("damaged file: %+v, want warn", c)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		if c := checkByID(j.r.PreflightRestore(t.Context(), job, old, opts), "decryptable"); c.Status != "warn" {
			t.Errorf("missing files: %+v, want warn", c)
		}
	})
}

func storagePath1038(t *testing.T, j *linkJob) string {
	t.Helper()
	dest, err := j.d.GetStorageDestination(j.dest.ID)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(dest.Config), &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg.Path
}

// encryptedFile writes body to path, encrypted with passphrase.
func encryptedFile(t *testing.T, path, passphrase, body string) {
	t.Helper()
	enc, err := crypto.EncryptReader(passphrase, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(enc)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, path, string(data))
}
