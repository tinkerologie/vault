package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
	"github.com/tinkerologie/vault/internal/pbsdest"
)

// newServer is a new Vault with the same Destination as f and its own Job 1,
// which has the ID and the name of the Job on the lost server.
func (f *pbsFixture) newServer() *pbsFixture {
	f.t.Helper()
	n := newPBSFixture(f.t, f.srv, "other")
	n.dest.Config = f.dest.Config
	if err := n.d.UpdateStorageDestination(n.dest); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *pbsFixture) scan() ManifestScan {
	f.t.Helper()
	scan, err := f.r.ScanStorageManifestsContext(f.t.Context(), f.dest)
	if err != nil {
		f.t.Fatal(err)
	}
	return scan
}

func (f *pbsFixture) importAll(scan ManifestScan) ImportResult {
	f.t.Helper()
	result, err := f.r.ImportBackups(f.dest.ID, scan.Manifests)
	if err != nil {
		f.t.Fatal(err)
	}
	return result
}

// imported returns the Restore Points that are not of the fixture's own Job.
func (f *pbsFixture) imported() []db.RestorePoint {
	f.t.Helper()
	all, err := f.d.ListPBSRestorePoints(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	all = slices.DeleteFunc(all, func(rp db.RestorePoint) bool { return rp.JobID == f.jobID })
	for i := range all { // the list leaves out most of the metadata
		if all[i], err = f.d.GetRestorePoint(all[i].ID); err != nil {
			f.t.Fatal(err)
		}
	}
	return all
}

func TestPBSImportIntoANewServer(t *testing.T) {
	for name, encrypted := range map[string]bool{"unencrypted": false, "encrypted": true} {
		t.Run(name, func(t *testing.T) {
			setHostname(t, "Tower")
			old := newPBSFixture(t, pbsServer(t), "docs")
			want := "none"
			if encrypted {
				file, _ := pbstest.Keyfile(t, "none", "")
				old.setKeyfile(file, "")
				want = db.EncryptionKeyfile
			}
			old.completed()
			old.write("docs/second.txt", "later")
			old.completed()
			setHostname(t, "Replacement")
			f := old.newServer()

			scan := f.scan()
			if len(scan.Manifests) != 2 || len(scan.Skipped) != 0 || scan.Notice != "" {
				t.Fatalf("scan = %+v", scan)
			}
			newest := scan.Manifests[0]
			for key, value := range map[string]any{"job_name": "My documents", "job_id": int64(1), "server_name": "Tower", "this_server": false, "encryption": want, "items_total": 1} {
				if newest[key] != value {
					t.Errorf("scan: %s = %v, want %v", key, newest[key], value)
				}
			}
			if got := f.importAll(scan); got.Count(ImportStatusImported) != 2 {
				t.Fatalf("import = %+v", got)
			}

			points := f.imported()
			if len(points) != 2 {
				t.Fatalf("%d imported Restore Points, want 2", len(points))
			}
			job, err := f.d.GetJob(points[0].JobID)
			if err != nil || job.Enabled || job.Name != "My documents (Tower)" || !strings.Contains(job.Description, "Tower") {
				t.Errorf("Job = %+v, %v", job, err)
			}
			if own := f.points(); len(own) != 0 {
				t.Errorf("the local Job with the same ID got %d Restore Points", len(own))
			}
			originals := old.points()
			for _, rp := range points {
				snap, _, _ := rp.PBSSnapshot()
				at := slices.IndexFunc(originals, func(o db.RestorePoint) bool {
					other, _, _ := o.PBSSnapshot()
					return other.SameSnapshot(snap)
				})
				if at < 0 {
					t.Fatalf("no original for %+v", snap)
				}
				if !rp.CreatedAt.Equal(time.Unix(snap.BackupTime, 0)) || rp.PBSSeenOn == "" || rp.SizeBytes != originals[at].SizeBytes || !rp.ImportedFromPBS() {
					t.Errorf("Restore Point = %+v", rp)
				}
			}
			last := slices.MaxFunc(points, func(a, b db.RestorePoint) int { return a.CreatedAt.Compare(b.CreatedAt) })
			target := filepath.Join(t.TempDir(), "restored")
			if err := f.r.RestoreItem(last, "docs", "folder", target, ""); err != nil {
				t.Fatal(err)
			}
			if got, want := tree(t, target), tree(t, old.source("docs")); got != want {
				t.Errorf("restored\n%swant\n%s", got, want)
			}

			// Again: nothing new, in the scan or in the import.
			again := f.scan()
			if len(again.Manifests) != 0 || again.AlreadyImported != 2 || !strings.Contains(again.Notice, "already has every backup") {
				t.Errorf("second scan = %+v", again)
			}
			if got := f.importAll(scan); got.Count(ImportStatusAlreadyImported) != 2 || len(f.imported()) != 2 {
				t.Errorf("second import = %+v", got)
			}

			// New backups of the imported Job go to a group of the new server.
			id := points[0].JobID
			if _, err := f.d.Exec("UPDATE jobs SET enabled = 1 WHERE id = ?", id); err != nil {
				t.Fatal(err)
			}
			f.r.RunJob(id)
			before, _ := old.group()
			if len(before) != 2 {
				t.Errorf("the group of the old server has %d snapshots, want 2", len(before))
			}
			fresh := slices.DeleteFunc(f.imported(), db.RestorePoint.ImportedFromPBS)
			if len(fresh) != 1 {
				t.Fatalf("%d new Restore Points, want 1", len(fresh))
			}
			snap, _, _ := fresh[0].PBSSnapshot()
			own, _ := f.d.GetSetting(db.PBSServerIDSetting, "")
			if own == "" || snap.BackupID != fmt.Sprintf("%s-job-%d", own, id) {
				t.Errorf("the new backup is in %q", snap.BackupID)
			}
		})
	}
}

// A snapshot that another server made is never deleted by the policy of the Job
// here, and does not push out a backup that this server made.
func TestPBSRetentionLeavesImportedPoints(t *testing.T) {
	old := newPBSFixture(t, pbstest.New(t), "docs")
	for range 3 {
		old.completed()
	}
	f := old.newServer()
	f.managedByVault()
	if got := f.importAll(f.scan()); got.Count(ImportStatusImported) != 3 {
		t.Fatalf("import = %+v", got)
	}
	id := f.imported()[0].JobID
	if _, err := f.d.Exec("UPDATE jobs SET enabled = 1, retention_count = 1, retention_days = 1 WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
	// All of them are far older than the policy keeps.
	if _, err := f.d.Exec("UPDATE restore_points SET created_at = '2020-01-01 00:00:00'"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		f.r.RunJob(id)
	}
	if left, _ := old.group(); len(left) != 3 {
		t.Errorf("%d snapshots of the old server are left, want 3", len(left))
	}
	var imported, own int
	for _, rp := range f.imported() {
		if rp.ImportedFromPBS() {
			imported++
		} else {
			own++
		}
	}
	if imported != 3 || own != 1 {
		t.Errorf("%d imported and %d own Restore Points, want 3 and 1", imported, own)
	}
}

func TestPBSImportNeedsTheKeyfile(t *testing.T) {
	old := newPBSFixture(t, pbstest.New(t), "docs")
	file, fingerprint := pbstest.Keyfile(t, "none", "")
	old.setKeyfile(file, "")
	old.completed()
	f := old.newServer()
	other, _ := pbstest.Keyfile(t, "none", "")
	for name, key := range map[string]string{"no keyfile": "", "another keyfile": other} {
		f.setKeyfile(key, "")
		scan := f.scan()
		if len(scan.Manifests) != 0 || len(scan.Skipped) != 1 || scan.Notice != "" {
			t.Fatalf("%s: scan = %+v", name, scan)
		}
		if got := scan.Skipped[0]; got.Reason != ImportReasonLocked || got.JobName != "My documents" || !strings.Contains(got.Message, fingerprint) {
			t.Errorf("%s: skipped = %+v", name, got)
		}
		result, err := f.r.ImportBackups(f.dest.ID, []map[string]any{{"storage_path": scan.Skipped[0].StoragePath}})
		if err != nil || result.Outcomes[0].Reason != ImportReasonLocked || len(f.imported()) != 0 {
			t.Errorf("%s: import = %+v, %v", name, result, err)
		}
	}
}

func TestPBSScanExplainsMissingRights(t *testing.T) {
	old := newPBSFixture(t, pbstest.New(t), "docs")
	old.completed()
	f := old.newServer()
	login := func(role pbstest.Role) {
		f.srv.AddToken("vault@pbs!new", "secret", role)
		f.configure(func(c *pbsdest.PBSConfig) { c.TokenID, c.TokenSecret = "vault@pbs!new", "secret" })
	}
	login(pbstest.PowerUser)
	scan := f.scan()
	if len(scan.Manifests)+len(scan.Skipped) != 0 || !strings.Contains(scan.Notice, "DatastoreReader") || !strings.Contains(scan.Notice, "owner") {
		t.Errorf("scan = %+v", scan)
	}
	login(pbstest.PowerReader)
	if got := f.importAll(f.scan()); got.Count(ImportStatusImported) != 1 {
		t.Errorf("import with the right = %+v", got)
	}
	login(pbstest.NoAccess)
	_, err := f.r.ScanStorageManifestsContext(t.Context(), f.dest)
	if source, ok := errors.AsType[*ImportSourceError](err); !ok || !strings.Contains(source.Error(), "denied access") {
		t.Errorf("without any right: %v", err)
	}
}

// hostileManifest is a valid manifest for group srv-job-7 at 1000, to be changed.
func hostileManifest(change func(m, record map[string]any)) []byte {
	record := map[string]any{
		"version": 1, "server_id": "srv", "server_name": "Tower", "namespace": "elsewhere", "backup_type": "host",
		"backup_id": "srv-job-7", "backup_time": 1000,
		"items": []any{map[string]any{"name": "docs", "type": "folder", "archive": "folder-docs", "size": 5}},
	}
	m := map[string]any{
		"version": 2, "job_name": "Documents", "job_id": 7, "encryption": "none", "pbs": record,
		"items": []any{map[string]any{"name": "docs", "type": "folder", "id": "", "settings": map[string]any{"path": "/mnt/user/docs"}}},
	}
	change(m, record)
	raw, _ := json.Marshal(m)
	return raw
}

func TestPBSImportRefusesHostileManifests(t *testing.T) {
	item := func(name, itemType, archive string) any {
		return map[string]any{"name": name, "type": itemType, "archive": archive, "size": 1}
	}
	many := make([]any, maxPBSManifestItems+1)
	for i := range many {
		many[i] = item(fmt.Sprint("i", i), "folder", fmt.Sprint("a", i))
	}
	items := func(list ...any) func(m, record map[string]any) {
		return func(_, record map[string]any) { record["items"] = list }
	}
	set := func(key string, v any) func(m, record map[string]any) {
		return func(m, _ map[string]any) { m[key] = v }
	}
	inRecord := func(key string, v any) func(m, record map[string]any) {
		return func(_, record map[string]any) { record[key] = v }
	}
	for name, tc := range map[string]struct {
		change func(m, record map[string]any)
		want   ImportReason
	}{
		"newer manifest":            {set("version", 99), ImportReasonUnsupportedFormat},
		"newer record":              {inRecord("version", 99), ImportReasonUnsupportedFormat},
		"unknown image format":      {set("item_image_formats", map[string]any{"docs": "future"}), ImportReasonUnsupportedFormat},
		"only a VM":                 {items(item("vm", "vm", "folder-docs")), ImportReasonUnsupportedFormat},
		"unknown item type":         {items(item("x", "future", "folder-docs")), ImportReasonUnsupportedFormat},
		"no record":                 {set("pbs", nil), ImportReasonChanged},
		"record is a list":          {set("pbs", []any{}), ImportReasonChanged},
		"another Job's ID":          {set("job_id", 8), ImportReasonChanged},
		"no Job ID":                 {set("job_id", "7"), ImportReasonChanged},
		"a broken Job ID":           {set("job_id", 7.5), ImportReasonChanged},
		"another group":             {inRecord("backup_id", "srv-job-8"), ImportReasonChanged},
		"another time":              {inRecord("backup_time", 1001), ImportReasonChanged},
		"another server":            {inRecord("server_id", "mine"), ImportReasonChanged},
		"claims a key":              {inRecord("key_fingerprint", strings.TrimSuffix(strings.Repeat("ab:", 32), ":")), ImportReasonChanged},
		"no Job name":               {set("job_name", " "), ImportReasonChanged},
		"Job name with a line feed": {set("job_name", "a\nb"), ImportReasonChanged},
		"endless Job name":          {set("job_name", strings.Repeat("a", maxPBSName+1)), ImportReasonChanged},
		"server name with a tab":    {inRecord("server_name", "a\tb"), ImportReasonChanged},
		"no items":                  {items(), ImportReasonChanged},
		"archive is not there":      {items(item("docs", "folder", "folder-other")), ImportReasonChanged},
		"archive leads out":         {items(item("docs", "folder", "../folder-docs")), ImportReasonChanged},
		"same item twice":           {items(item("docs", "folder", "folder-docs"), item("docs", "folder", "container-web")), ImportReasonChanged},
		"same archive twice":        {items(item("docs", "folder", "folder-docs"), item("b", "folder", "folder-docs")), ImportReasonChanged},
		"folder leads out":          {items(item("../../etc", "folder", "folder-docs")), ImportReasonChanged},
		"container leads out":       {items(item("../web", "container", "container-web")), ImportReasonChanged},
		"container with a path":     {items(item("a/b", "container", "container-web")), ImportReasonChanged},
		"negative size":             {items(map[string]any{"name": "docs", "type": "folder", "archive": "folder-docs", "size": -1}), ImportReasonChanged},
		"too many items":            {items(many...), ImportReasonChanged},
	} {
		t.Run(name, func(t *testing.T) {
			srv := pbstest.New(t)
			f := newPBSFixture(t, srv)
			srv.Put(srv.TokenID, "", "srv-job-7", 1000, []string{"folder-docs", "container-web"}, map[string][]byte{pbsManifestBlob: hostileManifest(tc.change)})
			scan := f.scan()
			if len(scan.Manifests) != 0 || len(scan.Skipped) != 1 || scan.Skipped[0].Reason != tc.want || scan.Skipped[0].Message == "" {
				t.Errorf("scan = %+v, want %s", scan, tc.want)
			}
			result, err := f.r.ImportBackups(f.dest.ID, []map[string]any{{"storage_path": "host/srv-job-7/1970-01-01T00:16:40Z", "job_name": "x", "job_id": 1}})
			if err != nil || result.Outcomes[0].Reason != tc.want {
				t.Errorf("import = %+v, %v, want %s", result, err, tc.want)
			}
			if jobs, _ := f.d.ListJobs(); len(jobs) != 1 || len(f.imported()) != 0 {
				t.Errorf("%d Jobs and %d points after a refusal", len(jobs), len(f.imported()))
			}
		})
	}
}

func TestPBSImportOfBrokenManifests(t *testing.T) {
	srv := pbstest.New(t)
	f := newPBSFixture(t, srv)
	for i, raw := range []string{"", "null", "[]", "{", `"text"`, `{"pbs":1}`} {
		srv.Put(srv.TokenID, "", "srv-job-7", int64(1000+i), []string{"folder-docs"}, map[string][]byte{pbsManifestBlob: []byte(raw)})
	}
	srv.Put(srv.TokenID, "", "srv-job-7", 2000, []string{"folder-docs"}, map[string][]byte{pbsManifestBlob: slices.Concat(hostileManifest(func(_, record map[string]any) { record["backup_time"] = 2000 }), slices.Repeat([]byte(" "), maxPBSManifest))})
	scan := f.scan()
	if len(scan.Manifests) != 0 || len(scan.Skipped) != 7 {
		t.Fatalf("scan = %+v", scan)
	}
	for _, s := range scan.Skipped {
		if s.Reason != ImportReasonChanged {
			t.Errorf("%+v", s)
		}
	}
}

// What the snapshot does not hold is left out, and the rest is imported with the
// place that PBS lists.
func TestPBSImportKeepsWhatIsThere(t *testing.T) {
	srv := pbstest.New(t)
	f := newPBSFixture(t, srv)
	srv.Put(srv.TokenID, "", "srv-job-7", 1000, []string{"folder-docs"}, map[string][]byte{pbsManifestBlob: hostileManifest(func(m, record map[string]any) {
		record["items"] = append(record["items"].([]any), map[string]any{"name": "gone", "type": "folder", "archive": "folder-gone", "size": 1})
		m["item_types"] = map[string]any{"docs": "container"}
		m["retention_count"] = 1e300
		m["pre_script"] = "/boot/evil.sh"
		m["storage_path"] = "../../x"
		m["flash_items"] = map[string]any{"gone": map[string]any{"flash_scope": "full"}}
	})})
	srv.Put(srv.TokenID, "", "vm-100", 1000, []string{"root"}, nil) // another program
	scan := f.scan()
	if len(scan.Manifests) != 1 || scan.Manifests[0]["items_missing"] != 1 {
		t.Fatalf("scan = %+v", scan)
	}
	entry := maps.Clone(scan.Manifests[0]) // what a client adds does not count
	entry["job_name"], entry["server_id"], entry["pbs"] = "Mine", "x", map[string]any{"backup_id": "y"}
	result, err := f.r.ImportBackups(f.dest.ID, []map[string]any{entry, entry, {"storage_path": "host/vm-100/1970-01-01T00:16:40Z"}, {"storage_path": "../x"}, {}})
	if err != nil || result.Count(ImportStatusImported) != 1 || result.Count(ImportStatusAlreadyImported) != 1 || result.Count(ImportStatusNotImported) != 3 {
		t.Fatalf("import = %+v, %v", result, err)
	}
	rp := f.imported()[0]
	snap, _, err := rp.PBSSnapshot()
	if err != nil || snap.Namespace != "" || snap.BackupID != "srv-job-7" || len(snap.Items) != 1 {
		t.Errorf("record = %+v, %v", snap, err)
	}
	if !strings.Contains(rp.Metadata, `"item_types":{"docs":"folder"}`) || strings.Contains(rp.Metadata, "gone") || strings.Contains(rp.Metadata, "evil") {
		t.Errorf("metadata = %s", rp.Metadata)
	}
	job, err := f.d.GetJob(rp.JobID)
	if err != nil || job.Name != "Documents" || job.RetentionCount != 100_000 || job.PreScript != "" || job.Enabled {
		t.Errorf("Job = %+v, %v", job, err)
	}
	if items, _ := f.d.GetJobItems(job.ID); len(items) != 1 || !strings.Contains(items[0].Settings, "/mnt/user/docs") {
		t.Errorf("items = %+v", items)
	}
}

// Two servers with a Job of the same name and ID give two Jobs here. A later
// import finds the right one again and adds its new items.
func TestPBSImportKeepsServersApart(t *testing.T) {
	srv := pbstest.New(t)
	f := newPBSFixture(t, srv)
	put := func(server string, at int64, more ...string) {
		archives := []string{"folder-docs"}
		srv.Put(srv.TokenID, "", server+"-job-7", at, append(archives, more...), map[string][]byte{pbsManifestBlob: hostileManifest(func(_, record map[string]any) {
			record["server_id"], record["server_name"], record["backup_id"], record["backup_time"] = server, "Tower", server+"-job-7", at
			for _, archive := range more {
				record["items"] = append(record["items"].([]any), map[string]any{"name": archive, "type": "folder", "archive": archive, "size": 1})
			}
		})})
	}
	put("a", 1000)
	put("b", 1001)
	put("c", 1002)
	f.importAll(f.scan())
	put("b", 2000, "photos")
	f.importAll(f.scan())
	jobs, err := f.d.ListJobs()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, j := range jobs {
		items, _ := f.d.GetJobItems(j.ID)
		got[j.Name] = len(items)
	}
	want := map[string]int{"My documents": 0, "Documents": 1, "Documents (Tower)": 2, "Documents (Tower 2)": 1}
	if !maps.Equal(got, want) {
		t.Errorf("Jobs and their items = %v, want %v", got, want)
	}
}

// A record that was deleted here only comes back to its own Job.
func TestPBSImportOfAnOwnBackup(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t), "docs")
	f.completed()
	forget := func() {
		for _, rp := range f.points() {
			if err := f.d.DeleteRestorePoint(rp.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	forget()
	scan := f.scan()
	if len(scan.Manifests) != 1 || scan.Manifests[0]["this_server"] != true {
		t.Fatalf("scan = %+v", scan)
	}
	f.importAll(scan)
	if len(f.points()) != 1 || len(f.imported()) != 0 {
		t.Errorf("%d points in the own Job, %d elsewhere", len(f.points()), len(f.imported()))
	}
	// The ID now belongs to a Job with another name.
	forget()
	if _, err := f.d.Exec("UPDATE jobs SET name = 'Something else' WHERE id = ?", f.jobID); err != nil {
		t.Fatal(err)
	}
	f.importAll(scan)
	if len(f.points()) != 0 || len(f.imported()) != 1 {
		t.Errorf("%d points in the other Job, %d elsewhere", len(f.points()), len(f.imported()))
	}
}

func TestPBSScanStopsAndGoesOn(t *testing.T) {
	srv := pbstest.New(t)
	f := newPBSFixture(t, srv)
	const count = 3 * pbsReads
	for i := range int64(count) {
		srv.Put(srv.TokenID, "", "srv-job-7", 1000+i, []string{"folder-docs"}, map[string][]byte{pbsManifestBlob: hostileManifest(func(_, record map[string]any) { record["backup_time"] = 1000 + i })})
	}
	ctx, cancel := context.WithCancel(t.Context())
	reads := make(chan struct{}, 10*count)
	srv.SetHook(func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/download") {
			reads <- struct{}{}
			cancel()
		}
		return false
	})
	if _, err := f.r.ScanStorageManifestsContext(ctx, f.dest); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled scan gave %v", err)
	}
	if len(reads) > 2*pbsReads {
		t.Errorf("%d reads after the scan was cancelled", len(reads))
	}
	srv.SetHook(nil)

	// A slow server: what was read is offered, and the rest is announced.
	previous := pbsImportTime
	t.Cleanup(func() { pbsImportTime = previous })
	var slow bool
	srv.SetHook(func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/download") && len(reads) < cap(reads) {
			reads <- struct{}{}
			if slow {
				<-r.Context().Done()
			}
		}
		return false
	})
	all := f.scan()
	if len(all.Manifests) != count || all.Notice != "" {
		t.Fatalf("%d backups, notice %q", len(all.Manifests), all.Notice)
	}
	slow, pbsImportTime = true, 300*time.Millisecond
	scan := f.scan()
	if len(scan.Manifests) != 0 || !strings.Contains(scan.Notice, "too slow") || scan.Next != "" {
		t.Errorf("slow scan = %d backups, notice %q", len(scan.Manifests), scan.Notice)
	}
	result := f.importAll(all)
	if result.Outcomes[0].Reason != ImportReasonNotReached || len(f.imported()) != 0 {
		t.Errorf("slow import = %+v", result.Outcomes[0])
	}
}

func TestPBSImportOneAtATime(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t))
	f.r.pbsImport.Lock()
	defer f.r.pbsImport.Unlock()
	if _, err := f.r.ImportBackups(f.dest.ID, nil); !errors.Is(err, ErrImportRunning) {
		t.Errorf("import = %v", err)
	}
}

func TestPBSImportWithAnUnusableDestination(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t))
	f.configure(func(c *pbsdest.PBSConfig) { c.TokenSecret = "" })
	_, scanErr := f.r.ScanStorageManifestsContext(t.Context(), f.dest)
	_, importErr := f.r.ImportBackups(f.dest.ID, nil)
	for _, err := range []error{scanErr, importErr} {
		if source, ok := errors.AsType[*ImportSourceError](err); !ok || !strings.Contains(source.Error(), "secret is required") {
			t.Errorf("got %v", err)
		}
	}
}

// PBS lists a backup to a login with only DatastoreAudit, but does not let it read.
func TestPBSImportReadProblems(t *testing.T) {
	old := newPBSFixture(t, pbstest.New(t), "docs")
	old.completed()
	f := old.newServer()
	for text, tc := range map[string]struct {
		status int
		reason ImportReason
		say    string
	}{
		"permission check failed": {http.StatusForbidden, ImportReasonStorageUnreadable, "DatastoreReader"},
		"something broke":         {http.StatusInternalServerError, ImportReasonStorageUnreadable, "could not read"},
	} {
		f.srv.SetHook(func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/download") {
				return false
			}
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(text))
			return true
		})
		scan := f.scan()
		if len(scan.Skipped) != 1 || scan.Skipped[0].Reason != tc.reason || !strings.Contains(scan.Skipped[0].Message, tc.say) {
			t.Errorf("%s: scan = %+v", text, scan)
		}
	}
	f.srv.SetHook(nil)
	scan := f.scan()
	list, _ := old.group()
	f.srv.SetHook(func(w http.ResponseWriter, r *http.Request) bool { // pruned after the listing
		if !strings.HasSuffix(r.URL.Path, "/download") {
			return false
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("ENOENT: No such file or directory"))
		return true
	})
	if gone := f.scan(); len(gone.Skipped)+len(gone.Manifests) != 0 {
		t.Errorf("scan of a deleted snapshot = %+v", gone)
	}
	if got := f.importAll(scan); got.Outcomes[0].Reason != ImportReasonNotVaultBackup || len(list) != 1 {
		t.Errorf("import of a deleted snapshot = %+v", got)
	}
}

// An imported container keeps its image digest and gets no more trust than one
// imported from another Destination.
func TestPBSImportOfAContainer(t *testing.T) {
	volume := filepath.Join(t.TempDir(), "web")
	if err := os.Mkdir(volume, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(volume, "state.txt"), []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	docker := newFakeDockerDigestServer("web", volume, "nginx:1.27", "sha256:img-v1", []string{"nginx@" + runnerTestDigestA})
	digest := "docker.io/library/nginx@" + runnerTestDigestA
	docker.remote[digest], docker.remoteDigests[digest] = "sha256:img-v1", []string{"nginx@" + runnerTestDigestA}
	old := containerOnPBS(t, docker)
	old.completed()
	f := old.newServer()
	f.importAll(f.scan())
	rp := f.imported()[0]
	if rp.ItemImageFormats()["web"] != db.ImageFormatDigest || rp.ItemImageDigests()["web"] != old.points()[0].ItemImageDigests()["web"] {
		t.Errorf("metadata = %s", rp.Metadata)
	}
	if imported, known := rp.Imported(); !imported || !known {
		t.Error("the Restore Point is trusted like one of this server")
	}
	target := t.TempDir()
	for _, approved := range []bool{false, true} {
		f.r.RunRestore(rp, []RestoreTarget{{Name: "web", Type: "container", AllowHostPrivileges: approved}}, target, "")
		runs, err := f.d.GetJobRuns(rp.JobID, 5)
		// The imported run can have started in the same second.
		runs = slices.DeleteFunc(runs, func(run db.JobRun) bool { return run.RunType != "restore" })
		if err != nil || len(runs) == 0 || (runs[0].Status == "completed") != approved {
			t.Fatalf("restore, approved %t: %+v, %v", approved, runs, err)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(target, "web", "state.txt")); err != nil || string(raw) != "v1" {
		t.Errorf("restored %q, %v", raw, err)
	}
}

// The restores of a Flash Drive Backup depend on flash_items, so an import keeps
// it. It drops what the manifest says about items that are not in the snapshot.
func TestPBSImportOfTheFlashDriveAndAPlugin(t *testing.T) {
	remote := pbstest.New(t)
	f := newPBSFixture(t, remote)
	raw := hostileManifest(func(m, record map[string]any) {
		record["items"] = []any{
			map[string]any{"name": "Flash Drive", "type": "folder", "archive": "folder-Flash", "size": 5},
			map[string]any{"name": "tool", "type": "plugin", "archive": "plugin-tool", "size": 6},
		}
		m["items"] = []any{map[string]any{"name": "Flash Drive", "type": "folder", "id": "flash", "settings": map[string]any{"path": "/boot", "preset": "flash", "flash_scope": "config"}}}
		m["flash_items"] = map[string]any{"Flash Drive": map[string]any{"flash_scope": "config", "include_logs": true}, "other": map[string]any{}}
	})
	remote.Put(remote.TokenID, "", "srv-job-7", 1000, []string{"folder-Flash", "plugin-tool"}, map[string][]byte{pbsManifestBlob: raw})
	if got := f.importAll(f.scan()); got.Count(ImportStatusImported) != 1 {
		t.Fatalf("import = %+v", got)
	}
	rp := f.imported()[0]
	flashItem, found, err := rp.FlashItem("Flash Drive")
	if want := (db.FlashItem{Scope: "config", IncludeLogs: true}); err != nil || !found || flashItem != want {
		t.Errorf("flash item = %+v, %t, %v", flashItem, found, err)
	}
	if _, found, _ := rp.FlashItem("other"); found {
		t.Error("an item that is not in the snapshot was imported")
	}
	items, err := f.d.GetJobItems(rp.JobID)
	if err != nil || len(items) != 2 || items[1].ItemType != "plugin" || !strings.Contains(items[0].Settings, `"preset":"flash"`) {
		t.Errorf("items = %+v, %v", items, err)
	}
}

// Only the namespace of the Destination is read, and the Restore Point names it,
// whatever the manifest says.
func TestPBSImportFromANamespace(t *testing.T) {
	remote := pbstest.New(t)
	remote.AddNamespace("unraid/tower")
	f := newPBSFixture(t, remote)
	f.configure(func(c *pbsdest.PBSConfig) { c.Namespace = "unraid/tower" })
	blobs := map[string][]byte{pbsManifestBlob: hostileManifest(func(_, _ map[string]any) {})}
	remote.Put(remote.TokenID, "", "srv-job-7", 1000, []string{"folder-docs"}, blobs)
	if scan := f.scan(); len(scan.Manifests)+len(scan.Skipped) != 0 {
		t.Errorf("a backup in the root was found: %+v", scan)
	}
	remote.Put(remote.TokenID, "unraid/tower", "srv-job-7", 1000, []string{"folder-docs"}, blobs)
	if got := f.importAll(f.scan()); got.Count(ImportStatusImported) != 1 {
		t.Fatalf("import = %+v", got)
	}
	if snap, _, err := f.imported()[0].PBSSnapshot(); err != nil || snap.Namespace != "unraid/tower" {
		t.Errorf("snapshot = %+v, %v", snap, err)
	}
}
