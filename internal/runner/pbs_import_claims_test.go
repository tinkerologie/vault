package runner

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
)

// An imported manifest is only a claim. These tests are the cases of the review
// of #1129: it may not cost much memory, change what a local Job says, or pass as
// something it is not.

// plant stores a snapshot of the group srv-job-7 at the time at.
func plant(srv *pbstest.Server, at int64, change func(m, record map[string]any)) {
	srv.Put(srv.TokenID, "", "srv-job-7", at, []string{"folder-docs"}, map[string][]byte{pbsManifestBlob: hostileManifest(func(m, record map[string]any) {
		record["backup_time"] = at
		if change != nil {
			change(m, record)
		}
	})})
}

// peakHeap returns how much the heap grew at most while do ran.
func peakHeap(do func()) uint64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m)
	before := m.HeapInuse
	var peak atomic.Uint64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		var m runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
				runtime.ReadMemStats(&m)
				peak.Store(max(peak.Load(), m.HeapInuse))
			}
		}
	}()
	do()
	close(stop)
	<-done
	return max(peak.Load(), before) - before
}

func TestPBSImportOfHugeManifestsStaysSmall(t *testing.T) {
	const limit = 400 << 20 // the review measured 1.4 GB and 5.6 GB
	for name, blob := range map[string][]byte{
		"zeros":         make([]byte, 128<<20),
		"empty objects": []byte(`{"x":[` + strings.Repeat(`{},`, 2_700_000) + `{}]}`),
	} {
		t.Run(name, func(t *testing.T) {
			srv := pbstest.New(t)
			f := newPBSFixture(t, srv)
			for i := range int64(16) {
				srv.Put(srv.TokenID, "", "srv-job-7", 1000+i, []string{"folder-docs"}, map[string][]byte{pbsManifestBlob: blob})
			}
			var scan ManifestScan
			grew := peakHeap(func() { scan = f.scan() })
			t.Logf("the heap grew by %d MiB", grew>>20)
			if grew > limit {
				t.Errorf("the heap grew by %d MiB", grew>>20)
			}
			if len(scan.Skipped) != 16 || scan.Skipped[0].Reason != ImportReasonChanged {
				t.Errorf("scan = %d skipped, %+v", len(scan.Skipped), scan.Skipped[:1])
			}
		})
	}
}

func TestPBSImportKeepsOnlySmallSettings(t *testing.T) {
	srv := pbstest.New(t)
	f := newPBSFixture(t, srv)
	const count = 40
	huge := strings.Repeat("x", 7<<20)
	for i := range int64(count) {
		plant(srv, 1000+i, func(m, _ map[string]any) {
			m["compression"], m["notify_on"], m["vm_mode"], m["container_mode"] = "evil", "evil", "evil", "stop_all"
			m["items"] = []any{map[string]any{"name": "docs", "type": "folder", "id": huge[:5000], "settings": map[string]any{
				"exclude_paths": []string{huge}, "path": "/mnt/user/docs", "restore_verify_tcp_host": "192.0.2.1", "unknown": huge[:5000],
			}}}
		})
	}
	if got := f.importAll(f.scan()); got.Count(ImportStatusImported) != count {
		t.Fatalf("import = %+v", got.Outcomes[0])
	}
	var stored int64
	if err := f.d.QueryRow(`SELECT SUM(LENGTH(metadata)) FROM restore_points`).Scan(&stored); err != nil || stored > count<<11 {
		t.Errorf("the database keeps %d bytes, %v", stored, err)
	}
	points := f.imported()
	job, err := f.d.GetJob(points[0].JobID)
	if err != nil || job.Compression != "" && job.Compression != "none" || job.NotifyOn != "failure" || job.VMMode == "evil" || job.ContainerMode != "stop_all" {
		t.Errorf("Job = %+v, %v", job, err)
	}
	items, err := f.d.GetJobItems(job.ID)
	if err != nil || len(items) != 1 || items[0].Settings != `{"path":"/mnt/user/docs"}` || items[0].ItemID != "" {
		t.Errorf("items = %+v, %v", items, err)
	}
	if again := f.scan(); len(again.Manifests) != 0 || again.AlreadyImported != count {
		t.Errorf("second scan = %+v", again)
	}
}

// A long but honest item list is refused as a whole, not stored cut.
func TestPBSImportLimitsOnePoint(t *testing.T) {
	srv := pbstest.New(t)
	f := newPBSFixture(t, srv)
	var archives []string
	var list []any
	for i := range 700 {
		archives = append(archives, fmt.Sprint("a", i))
		list = append(list, map[string]any{"name": fmt.Sprint(i, strings.Repeat("n", 900)), "type": "folder", "archive": fmt.Sprint("a", i), "size": 1})
	}
	srv.Put(srv.TokenID, "", "srv-job-7", 1000, archives, map[string][]byte{pbsManifestBlob: hostileManifest(func(_, record map[string]any) { record["items"] = list })})
	if scan := f.scan(); len(scan.Skipped) != 1 || scan.Skipped[0].Reason != ImportReasonChanged {
		t.Errorf("scan = %+v", scan)
	}
}

func TestPBSImportOfAnUnsignedSnapshot(t *testing.T) {
	srv := pbstest.New(t)
	f := newPBSFixture(t, srv, "docs")
	file, _ := pbstest.Keyfile(t, "none", "")
	f.setKeyfile(file, "")
	f.completed()
	id, _, err := f.r.pbsServerID()
	if err != nil {
		t.Fatal(err)
	}
	// Somebody without the keyfile puts a snapshot into the group of the own Job.
	at := time.Now().Add(-time.Hour).Unix()
	srv.Put(srv.TokenID, "", id+"-job-1", at, []string{"folder-docs"}, map[string][]byte{pbsManifestBlob: hostileManifest(func(m, record map[string]any) {
		m["job_id"], m["job_name"] = 1, "My documents"
		record["server_id"], record["backup_id"], record["backup_time"] = id, id+"-job-1", at
	})})
	scan := f.scan()
	if len(scan.Manifests) != 1 {
		t.Fatalf("scan = %+v", scan)
	}
	if got := scan.Manifests[0]; got["unsigned"] != true || got["signed"] != false || got["this_server"] != false || got["encryption"] != "none" {
		t.Errorf("scan = %v", got)
	}
	if got := f.importAll(scan); got.Count(ImportStatusImported) != 1 {
		t.Fatalf("import = %+v", got)
	}
	if own := f.points(); len(own) != 1 {
		t.Errorf("the encrypted Job of this server has %d Restore Points, want 1", len(own))
	}
	job, err := f.d.GetJob(f.imported()[0].JobID)
	if err != nil || job.Name != "My documents (not encrypted)" || !strings.Contains(job.Description, "anyone who can write to the datastore") {
		t.Errorf("Job = %+v, %v", job, err)
	}

	// Another one goes to the same Job.
	srv.Put(srv.TokenID, "", id+"-job-1", at+1, []string{"folder-docs"}, map[string][]byte{pbsManifestBlob: hostileManifest(func(m, record map[string]any) {
		m["job_id"], m["job_name"] = 1, "My documents"
		record["server_id"], record["backup_id"], record["backup_time"] = id, id+"-job-1", at+1
	})})
	f.importAll(f.scan())
	if points := f.imported(); len(points) != 2 || points[0].JobID != points[1].JobID || len(f.points()) != 1 {
		t.Errorf("points = %+v", points)
	}
}

func TestPBSImportRefusesTheFuture(t *testing.T) {
	srv := pbstest.New(t)
	f := newPBSFixture(t, srv)
	plant(srv, time.Now().Add(25*time.Hour).Unix(), nil)
	plant(srv, time.Now().Add(23*time.Hour).Unix(), nil)
	scan := f.scan()
	if len(scan.Manifests) != 1 || len(scan.Skipped) != 1 || scan.Skipped[0].Reason != ImportReasonFuture || !strings.Contains(scan.Skipped[0].Message, "from the future") {
		t.Errorf("scan = %+v", scan)
	}
	result, err := f.r.ImportBackups(f.dest.ID, []map[string]any{{"storage_path": scan.Skipped[0].StoragePath}})
	if err != nil || result.Outcomes[0].Reason != ImportReasonFuture {
		t.Errorf("import = %+v, %v", result, err)
	}
}

// Snapshots that cannot be imported do not hide the older ones.
func TestPBSScanGoesOnPastRefusedSnapshots(t *testing.T) {
	srv := pbstest.New(t)
	f := newPBSFixture(t, srv)
	const bad = maxPBSScan + 5
	for i := range int64(bad) {
		srv.Put(srv.TokenID, "", "srv-job-7", 2000+i, []string{"folder-docs"}, map[string][]byte{pbsManifestBlob: []byte("{")})
	}
	plant(srv, 1000, nil)
	first := f.scan()
	if len(first.Manifests) != 0 || len(first.Skipped) != maxPBSScan || first.Next == "" || !strings.Contains(first.Notice, "did not look at 6 older ones") {
		t.Fatalf("first scan: %d, %d, next %q, notice %q", len(first.Manifests), len(first.Skipped), first.Next, first.Notice)
	}
	second, err := f.r.ScanPBSAfter(t.Context(), f.dest, first.Next)
	if err != nil || len(second.Manifests) != 1 || len(second.Skipped) != 5 || second.Next != "" || second.Notice != "" {
		t.Errorf("second scan = %+v, %v", second, err)
	}
	third, err := f.r.ScanPBSAfter(t.Context(), f.dest, "host/srv-job-7/1970-01-01T00:16:40Z")
	if err != nil || len(third.Manifests)+len(third.Skipped) != 0 || third.Notice != "There are no older backups." {
		t.Errorf("third scan = %+v, %v", third, err)
	}
	if _, err := f.r.ScanPBSAfter(t.Context(), f.dest, "nonsense"); !errors.Is(err, ErrScanPosition) {
		t.Errorf("a position that is not valid gave %v", err)
	}
}

func TestPBSImportLogsClaimsSafely(t *testing.T) {
	srv := pbstest.New(t)
	f := newPBSFixture(t, srv)
	plant(srv, 1000, func(_, record map[string]any) { record["server_id"] = "srv\nforged line" })
	plant(srv, 1001, func(_, record map[string]any) { record["server_id"] = strings.Repeat("a", 1<<19) })
	plant(srv, 1002, func(_, record map[string]any) {
		record["items"] = []any{map[string]any{"name": "a\nforged line" + strings.Repeat("b", 1<<19), "type": "folder", "archive": "../x", "size": 1}}
	})
	plant(srv, 1003, func(m, _ map[string]any) { m["job_name"] = "Documents\u202egnp" })
	plant(srv, 1004, func(_, record map[string]any) { record["server_name"] = "\u2066this server" })
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	scan := f.scan()
	log.SetOutput(os.Stderr)
	if len(scan.Manifests) != 0 || len(scan.Skipped) != 5 {
		t.Errorf("scan = %+v", scan)
	}
	if strings.Contains(out.String(), "\nforged line") || out.Len() > 10_000 {
		t.Errorf("the log has %d bytes: %.300s", out.Len(), out.String())
	}
}

// A failed import leaves no Job behind, and the next one makes no second Job.
func TestPBSImportIsAtomic(t *testing.T) {
	srv := pbstest.New(t)
	f := newPBSFixture(t, srv)
	plant(srv, 1000, nil)
	for name, trigger := range map[string]string{
		"the point": `CREATE TRIGGER broken BEFORE INSERT ON restore_points BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
		"its time":  `CREATE TRIGGER broken BEFORE UPDATE ON restore_points BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
	} {
		if _, err := f.d.Exec(trigger); err != nil {
			t.Fatal(err)
		}
		if got := f.importAll(f.scan()); got.Outcomes[0].Reason != ImportReasonInternal {
			t.Errorf("%s: import = %+v", name, got)
		}
		if _, err := f.d.Exec(`DROP TRIGGER broken`); err != nil {
			t.Fatal(err)
		}
		if jobs, _ := f.d.ListJobs(); len(jobs) != 1 || len(f.imported()) != 0 {
			t.Errorf("%s: %d Jobs and %d points after a failed import", name, len(jobs), len(f.imported()))
		}
	}
	if got := f.importAll(f.scan()); got.Count(ImportStatusImported) != 1 {
		t.Fatalf("import = %+v", got)
	}
	job, err := f.d.GetJob(f.imported()[0].JobID)
	if err != nil || job.Name != "Documents" {
		t.Errorf("Job = %+v, %v", job, err)
	}
}

// An import between the commit of a run and its Restore Point gives way.
func TestPBSRunTakesOverAnImportedPoint(t *testing.T) {
	srv := pbstest.New(t)
	f := newPBSFixture(t, srv, "docs")
	f.managedByVault()
	var once atomic.Bool
	srv.LoseFinish() // so that the run looks for its snapshot, which exists now
	srv.SetHook(func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/reader") && once.CompareAndSwap(false, true) {
			if got := f.importAll(f.scan()); got.Count(ImportStatusImported) != 1 {
				t.Errorf("import = %+v", got)
			}
		}
		return false
	})
	f.completed()
	points := f.points()
	if len(points) != 1 || points[0].ImportedFromPBS() || !once.Load() {
		t.Errorf("points = %+v", points)
	}
	runs, err := f.d.GetJobRuns(f.jobID, 10)
	if err != nil || len(runs) != 1 {
		t.Errorf("runs = %+v, %v", runs, err)
	}
}

// A Destination that was deleted and added again gets its Job back.
func TestPBSImportReattachesTheJob(t *testing.T) {
	srv := pbstest.New(t)
	f := newPBSFixture(t, srv, "docs")
	f.completed()
	f.write("docs/second.txt", "later")
	f.completed()
	if _, err := f.d.DeleteStorageDestination(f.dest.ID); err != nil {
		t.Fatal(err)
	}
	// One of the two is no longer in the list of this Vault.
	if err := f.d.DeleteRestorePoint(f.points()[0].ID); err != nil {
		t.Fatal(err)
	}
	dest := f.dest
	dest.ID, dest.Name = 0, "Added again"
	id, err := f.d.CreateStorageDestination(dest)
	if err != nil {
		t.Fatal(err)
	}
	f.dest.ID = id
	scan := f.scan()
	if got := f.importAll(scan); got.Count(ImportStatusImported) != 2 {
		t.Fatalf("import = %+v", got)
	}
	job, err := f.d.GetJob(f.jobID)
	if err != nil || job.StorageDestID != id || job.Enabled {
		t.Errorf("Job = %+v, %v", job, err)
	}
	points := f.points()
	if jobs, _ := f.d.ListJobs(); len(jobs) != 1 || len(points) != 2 {
		t.Errorf("%d Jobs, %d points", len(jobs), len(points))
	}
	if err := f.r.RestoreItem(points[1], "docs", "folder", filepath.Join(t.TempDir(), "r"), ""); err != nil {
		t.Error(err)
	}
}

// The folder of an imported backup is a claim, so it never reaches the boot
// drive. The same folder of a Job of this server may.
func TestPBSImportedFolderAvoidsTheBootDrive(t *testing.T) {
	srv := pbstest.New(t)
	old := newPBSFixture(t, srv, "docs")
	old.completed()
	f := old.newServer()
	f.importAll(f.scan())
	rp := f.imported()[0]
	for _, target := range []string{"/boot/config/zz", "/opt/zz", "/boot/config/plugins/vault/zz"} {
		if _, err := f.d.Exec(`UPDATE job_items SET settings = json_object('path', ?) WHERE job_id = ?`, target, rp.JobID); err != nil {
			t.Fatal(err)
		}
		err := f.r.RestoreItem(rp, "docs", "folder", "", "")
		if err == nil || strings.HasPrefix(target, "/boot") != errors.Is(err, flash.ErrBootOverwrite) || strings.Contains(err.Error(), "mkdir") {
			t.Errorf("a restore to %s gave %v", target, err)
		}
		if err := engine.CheckOtherServerFolderTarget(target); (err == nil) != strings.HasPrefix(target, "/opt") {
			t.Errorf("%s: %v", target, err)
		}
	}
	if !slices.ContainsFunc(f.imported(), db.RestorePoint.ImportedFromPBS) {
		t.Error("the point is not an imported one")
	}
}

// The database checks names from a manifest with the rule of the client.
func TestPBSNameRulesAgree(t *testing.T) {
	for _, name := range []string{"srv-job-1", "a", "_a.b-c", "", ".a", "-a", "a b", "a/b", "a\n", "ä", "a:b"} {
		_, clientErr := pbs.ParseName("", "host/"+name+"/2026-10-01T02:00:00Z")
		_, _, dbErr := db.RestorePoint{Metadata: fmt.Sprintf(`{"pbs":{"version":1,"backup_type":"host","backup_id":%q,"backup_time":1}}`, name)}.PBSSnapshot()
		if (clientErr == nil) != (dbErr == nil) {
			t.Errorf("%q: client %v, database %v", name, clientErr, dbErr)
		}
	}
}
