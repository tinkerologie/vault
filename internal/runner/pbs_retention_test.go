package runner

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/health"
	"github.com/tinkerologie/vault/internal/maintlock"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
	"github.com/tinkerologie/vault/internal/pbsdest"
)

func pbsPoint(id int64, group string, at int64, seenOn string) db.RestorePoint {
	raw, _ := json.Marshal(map[string]any{"pbs": db.PBSSnapshot{Version: 1, BackupType: "host", BackupID: group, BackupTime: at}})
	return db.RestorePoint{ID: id, Metadata: string(raw), PBSSeenOn: seenOn}
}

// TestJudgePBSPoint is the rule for removing the record of a backup: only when
// PBS answered, still lists another backup of the group, and lacks this one.
func TestJudgePBSPoint(t *testing.T) {
	const here = "pbs:8007/store"
	listed := func(group string, at int64, files ...string) pbs.SnapshotInfo {
		s := pbs.SnapshotInfo{Ref: pbs.Ref{Group: pbs.Group{Type: "host", ID: group}, Time: at}}
		for _, f := range files {
			s.Files = append(s.Files, pbs.File{Name: f})
		}
		return s
	}
	done := func(group string, at int64) pbs.SnapshotInfo {
		return listed(group, at, "folder-docs.mpxar.didx", "folder-docs.ppxar.didx", "index.json.blob")
	}
	dest := db.StorageDestination{ID: 3, Type: "pbs", Config: `{"host":"pbs"}`}
	moved, retyped := dest, dest
	moved.Config, retyped.Type = `{"host":"other"}`, "local"
	other := done("mine", 200)
	inNamespace := done("mine", 200)
	inNamespace.Ref.Namespace = "else"
	point := pbsPoint(7, "mine", 100, here)

	for name, tc := range map[string]struct {
		snapshots []pbs.SnapshotInfo
		err       error
		current   *db.StorageDestination
		point     *db.RestorePoint
		recorded  bool // while Vault asked
		want      pbsFinding
	}{
		"the snapshot is listed":                          {snapshots: []pbs.SnapshotInfo{other, done("mine", 100)}, want: pbsPresent},
		"only the snapshot is listed":                     {snapshots: []pbs.SnapshotInfo{done("mine", 100)}, want: pbsPresent},
		"the group is there without it":                   {snapshots: []pbs.SnapshotInfo{other}, want: pbsPruned},
		"the listing failed":                              {err: pbs.ErrPermission, want: pbsUndecided},
		"the listing was cut short":                       {snapshots: []pbs.SnapshotInfo{other}, err: io.ErrUnexpectedEOF, want: pbsUndecided},
		"the listing is empty":                            {want: pbsUnavailable},
		"the whole group is missing":                      {snapshots: []pbs.SnapshotInfo{done("theirs", 200)}, want: pbsUnavailable},
		"a group with the same name in another namespace": {snapshots: []pbs.SnapshotInfo{inNamespace}, want: pbsUnavailable},
		"the only other snapshot still runs":              {snapshots: []pbs.SnapshotInfo{listed("mine", 200)}, want: pbsUnavailable},
		"the only other snapshot still runs, with a file": {snapshots: []pbs.SnapshotInfo{listed("mine", 200, "folder-docs.mpxar.didx")}, want: pbsUnavailable},
		"a finished and a running one":                    {snapshots: []pbs.SnapshotInfo{other, listed("mine", 300)}, want: pbsPruned},
		"the point was recorded while Vault asked":        {snapshots: []pbs.SnapshotInfo{other}, recorded: true, want: pbsUndecided},
		"the Destination changed while Vault asked":       {snapshots: []pbs.SnapshotInfo{other}, current: &moved, want: pbsUndecided},
		"the Destination has another type now":            {snapshots: []pbs.SnapshotInfo{other}, current: &retyped, want: pbsUndecided},
		"the Destination was deleted":                     {snapshots: []pbs.SnapshotInfo{other}, current: &db.StorageDestination{}, want: pbsUndecided},
		"seen before on another server, not on this one":  {snapshots: []pbs.SnapshotInfo{other}, point: new(pbsPoint(7, "mine", 100, "old:8007/store")), want: pbsUnavailable},
		"never seen anywhere, such as an imported point":  {snapshots: []pbs.SnapshotInfo{other}, point: new(pbsPoint(7, "mine", 100, "")), want: pbsUnavailable},
		"seen before on another server, and on this one":  {snapshots: []pbs.SnapshotInfo{done("mine", 100)}, point: new(pbsPoint(7, "mine", 100, "old:8007/store")), want: pbsPresent},
		"the record names no snapshot":                    {snapshots: []pbs.SnapshotInfo{other}, point: &db.RestorePoint{ID: 7}, want: pbsUndecided},
		"the record cannot be read":                       {snapshots: []pbs.SnapshotInfo{other}, point: &db.RestorePoint{ID: 7, Metadata: `{"pbs":{"version":99}}`}, want: pbsUndecided},
	} {
		t.Run(name, func(t *testing.T) {
			look := pbsLook{dest: dest, location: here, known: map[int64]bool{7: !tc.recorded}, snapshots: tc.snapshots, err: tc.err}
			got, reason := judgePBSPoint(look, *cmp.Or(tc.current, &dest), *cmp.Or(tc.point, &point))
			if got != tc.want || (reason != "") != (tc.want == pbsUnavailable) {
				t.Errorf("finding = %v (%s), want %v", got, reason, tc.want)
			}
		})
	}
}

// configure changes the config of the fixture's Destination.
func (f *pbsFixture) configure(change func(*pbsdest.PBSConfig)) {
	f.t.Helper()
	var cfg pbsdest.PBSConfig
	if err := json.Unmarshal([]byte(f.dest.Config), &cfg); err != nil {
		f.t.Fatal(err)
	}
	change(&cfg)
	raw, _ := json.Marshal(cfg)
	f.dest.Config = string(raw)
	if err := f.d.UpdateStorageDestination(f.dest); err != nil {
		f.t.Fatal(err)
	}
}

func (f *pbsFixture) managedByVault() {
	f.configure(func(c *pbsdest.PBSConfig) { c.RetentionMode = pbsdest.RetentionByVault })
}

// keep sets the Job's Retention Policy to the latest n.
func (f *pbsFixture) keep(n int) {
	f.t.Helper()
	job := f.job()
	job.RetentionCount = n
	if err := f.d.UpdateJob(job); err != nil {
		f.t.Fatal(err)
	}
}

func (f *pbsFixture) snapshot(rp db.RestorePoint) pbs.Ref {
	f.t.Helper()
	snap, found, err := rp.PBSSnapshot()
	if err != nil || !found {
		f.t.Fatalf("snapshot of %+v: %v", rp, err)
	}
	return pbsRef(snap)
}

// prune removes the snapshots of points as a prune job on the server does.
func (f *pbsFixture) prune(points ...db.RestorePoint) {
	f.t.Helper()
	for _, rp := range points {
		if err := f.client.Forget(f.t.Context(), f.snapshot(rp)); err != nil {
			f.t.Fatal(err)
		}
	}
}

// protect changes the protection of a snapshot, on the fake or a real server.
func (f *pbsFixture) protect(ref pbs.Ref, on bool) {
	f.t.Helper()
	if os.Getenv("VAULT_PBS_TEST_ADDR") == "" {
		f.srv.Protect(ref.Namespace, ref.Type, ref.ID, ref.Time, on)
		return
	}
	query := url.Values{"backup-type": {ref.Type}, "backup-id": {ref.ID}, "backup-time": {fmt.Sprint(ref.Time)}, "protected": {fmt.Sprint(on)}}
	req, err := http.NewRequestWithContext(context.WithoutCancel(f.t.Context()), "PUT",
		fmt.Sprintf("https://%s:%d/api2/json/admin/datastore/%s/protected?%s", f.srv.Host, f.srv.Port, f.srv.Datastore, query.Encode()), nil)
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Authorization", "PBSAPIToken "+f.srv.TokenID+":"+url.PathEscape(f.srv.TokenSecret))
	client := http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} // #nosec G402 -- a test server
	res, err := client.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	if text, _ := io.ReadAll(res.Body); res.StatusCode != 200 {
		f.t.Fatalf("protecting: %s %s", res.Status, text)
	}
}

// foreign makes a snapshot that no Restore Point names, in group id.
func (f *pbsFixture) foreign(id string, at int64) pbs.Ref {
	f.t.Helper()
	ref := pbs.Ref{Group: pbs.Group{Type: "host", ID: id}, Time: at}
	b, err := f.client.StartBackup(f.t.Context(), ref)
	if err != nil {
		f.t.Fatal(err)
	}
	defer b.Close()
	if _, err := b.AddArchive(f.t.Context(), "data", pbs.Dir(f.t.TempDir())); err != nil {
		f.t.Fatal(err)
	}
	if err := b.Commit(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = f.client.Forget(context.Background(), ref) })
	return ref
}

func (f *pbsFixture) exists(ref pbs.Ref) bool {
	f.t.Helper()
	list, err := f.client.ListSnapshots(f.t.Context(), ref.Group)
	if err != nil {
		f.t.Fatal(err)
	}
	return slices.ContainsFunc(list, func(s pbs.SnapshotInfo) bool { return s.Ref.Time == ref.Time })
}

// ids returns the points by ID, and which of them are unavailable.
func (f *pbsFixture) ids() (all, unavailable []int64) {
	f.t.Helper()
	for _, rp := range f.points() {
		all = append(all, rp.ID)
		if rp.UnavailableReason != "" {
			unavailable = append(unavailable, rp.ID)
		}
	}
	slices.Sort(all)
	slices.Sort(unavailable)
	return all, unavailable
}

func (f *pbsFixture) want(what string, wantAll, wantUnavailable []int64) {
	f.t.Helper()
	if all, unavailable := f.ids(); !slices.Equal(all, wantAll) || !slices.Equal(unavailable, wantUnavailable) {
		f.t.Errorf("%s: points %v (unavailable %v), want %v (%v)", what, all, unavailable, wantAll, wantUnavailable)
	}
}

func mustContain(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("no %q in:\n%s", p, text)
		}
	}
}

// These run against the fake, or against a real server when the variables of
// docs/agents/pbs-testing.md are set.

func TestPBSManagedRetention(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	f.keep(1)
	f.run()
	f.run()
	f.run()
	f.want("PBS manages the retention", []int64{1, 2, 3}, nil)

	points := f.points() // newest first
	f.prune(points[1])
	run := f.run()
	f.want("one was pruned on the server", []int64{1, 3, 4}, nil)
	if text := f.runLog(run.ID); !strings.Contains(text, `info 1 Restore Point removed from the list: the snapshot no longer exists on "Backup Server"`) || strings.Contains(text, "warn ") {
		t.Errorf("log:\n%s", text)
	}

	// The health check finds it too, without a run.
	f.prune(points[2])
	if status, msg := f.r.checkOneStorage(f.dest, false); status != "ok" {
		t.Fatal(msg)
	}
	f.want("the health check", []int64{3, 4}, nil)
}

func TestVaultManagedRetention(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	f.managedByVault()
	f.run()
	f.run()
	_, group := f.group()
	oldest := f.snapshot(f.points()[1])
	unknown := f.foreign(group.ID, f.snapshot(f.points()[0]).Time+1) // in the same group
	other := f.foreign(group.ID+"-other", 1000)
	f.protect(oldest, true)
	t.Cleanup(func() {
		if t.Failed() && os.Getenv("VAULT_PBS_TEST_ADDR") != "" {
			f.protect(oldest, false)
		}
	})

	f.keep(1)
	run := f.run()
	f.want("the protected one stays", []int64{1, 3}, nil)
	if run.Status != "completed" {
		t.Errorf("run = %+v", run)
	}
	mustContain(t, f.runLog(run.ID), `info Retention deleted 1 Restore Point from "Backup Server"`,
		`info Retention kept 1 expired Restore Point on "Backup Server", because the snapshot is protected in Proxmox Backup Server`)
	if list, _ := f.group(); len(list) != 3 || !f.exists(oldest) || !f.exists(unknown) || !f.exists(other) {
		t.Errorf("snapshots = %+v", list)
	}

	f.protect(oldest, false)
	f.run()
	f.want("after the protection ended", []int64{4}, nil)
	if f.exists(oldest) || !f.exists(unknown) || !f.exists(other) {
		t.Error("retention did not delete exactly the snapshots of its Restore Points")
	}
}

// The only backup was pruned: nothing tells that from a token without rights.
func TestPBSOnlyBackupIsGone(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	f.managedByVault()
	f.keep(1)
	f.run()
	f.prune(f.points()...)
	f.r.checkPBSPointsOn(t.Context(), f.dest.ID)
	f.want("the group is gone", []int64{1}, []int64{1})
	f.r.checkPBSPointsOn(t.Context(), f.dest.ID)
	logs, err := f.d.ListActivityLogs(50, "system", 0)
	if err != nil {
		t.Fatal(err)
	}
	var warnings int
	for _, l := range logs {
		if l.Level == "warn" && strings.Contains(l.Message, "My documents: 1 Restore Point unavailable") {
			warnings++
		}
	}
	if warnings != 1 {
		t.Errorf("%d warnings after two checks, want 1", warnings)
	}
	items, _ := f.d.GetJobItems(f.jobID)
	if backed := health.NewestRestorePoints(items, f.points()); len(backed) != 0 {
		t.Errorf("an unavailable backup protects %v", slices.Collect(maps.Keys(backed)))
	}
	if counts, err := f.d.CountRetainedRestorePointsByDestination(t.Context()); err != nil || counts[f.dest.ID] != 0 {
		t.Errorf("offsite copies = %v, %v", counts, err)
	}

	// The next backup makes the group exist again, so now it is certain.
	f.run()
	f.want("the group is back", []int64{2}, nil)
}

func TestPBSTokenLostItsRights(t *testing.T) {
	srv := pbsServer(t)
	other, secret := os.Getenv("VAULT_PBS_TEST_OTHER_TOKEN"), os.Getenv("VAULT_PBS_TEST_OTHER_SECRET")
	if os.Getenv("VAULT_PBS_TEST_ADDR") == "" {
		other, secret = "vault@pbs!other", "other"
		srv.AddToken(other, secret, pbstest.PowerUser)
		srv.AddToken("vault@pbs!none", "none", pbstest.NoAccess)
	}
	f := newPBSFixture(t, srv, "docs")
	f.managedByVault()
	f.keep(1)
	f.run()
	own := f.dest.Config

	f.configure(func(c *pbsdest.PBSConfig) { c.TokenID, c.TokenSecret = other, secret })
	f.r.checkPBSPointsOn(t.Context(), f.dest.ID)
	f.want("a token that sees no group", []int64{1}, []int64{1})

	none, noneSecret := cmp.Or(os.Getenv("VAULT_PBS_TEST_NONE_TOKEN"), "vault@pbs!none"), cmp.Or(os.Getenv("VAULT_PBS_TEST_NONE_SECRET"), "none")
	f.dest.Config = own
	f.configure(func(*pbsdest.PBSConfig) {})
	f.r.checkPBSPointsOn(t.Context(), f.dest.ID)
	f.want("the rights are back", []int64{1}, nil)
	f.configure(func(c *pbsdest.PBSConfig) { c.TokenID, c.TokenSecret = none, noneSecret })
	f.r.checkPBSPointsOn(t.Context(), f.dest.ID)
	f.want("a token that is refused", []int64{1}, nil)
	if list, _ := f.group(); len(list) != 1 {
		t.Errorf("snapshots = %+v", list)
	}
}

// A backup of the same Job that still runs shows the group, but not that this
// token can see all of it.
func TestPBSRunningBackupProvesNothing(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	f.run()
	ref := f.snapshot(f.points()[0])
	f.prune(f.points()...)
	ref.Time++
	b, err := f.client.StartBackup(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	f.r.checkPBSPointsOn(t.Context(), f.dest.ID)
	f.want("only a running snapshot", []int64{1}, []int64{1})
}

func TestPBSListingFails(t *testing.T) {
	srv := pbstest.New(t)
	f := newPBSFixture(t, srv, "docs")
	f.run()
	f.run()
	f.prune(f.points()[1])
	for name, answer := range map[string]func(http.ResponseWriter){
		"error": func(w http.ResponseWriter) { http.Error(w, "datastore is locked", 400) },
		"cut short": func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "5000")
			_, _ = io.WriteString(w, `{"data":[{"backup-type":"host","backup-id":"`)
		},
		"no list": func(w http.ResponseWriter) { _, _ = io.WriteString(w, `{"data":{}}`) },
	} {
		srv.SetHook(func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/snapshots") {
				return false
			}
			answer(w)
			return true
		})
		f.r.checkPBSPointsOfJob(t.Context(), f.jobID, 2)
		f.want(name, []int64{1, 2}, nil)
	}
	srv.SetHook(nil)
	mustContain(t, f.runLog(2), `info Vault could not check which Restore Points still exist on "Backup Server", so it changed none`)

	// Another operation holds the Destination, or a restore of the Job runs.
	release := maintlock.HoldDestination(f.d, f.dest.ID)
	f.r.checkPBSPointsOn(t.Context(), f.dest.ID)
	f.want("the Destination is held", []int64{1, 2}, nil)
	release()
	f.r.setRunStatus(&RunStatus{Active: true, RunType: "restore", JobID: f.jobID})
	f.r.checkPBSPointsOn(t.Context(), f.dest.ID)
	f.want("a restore runs", []int64{1, 2}, nil)
	f.r.setRunStatus(nil)
	f.r.checkPBSPointsOn(t.Context(), f.dest.ID)
	f.want("nothing in the way", []int64{2}, nil)
}

// The Destination was pointed at a copy of the datastore that holds only the
// newest snapshots, as a sync job with a limit makes it.
func TestPBSOtherDatastoreRemovesNothing(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t), "docs")
	f.run()
	f.run()
	copied := pbstest.New(t)
	f.configure(func(c *pbsdest.PBSConfig) { c.Port, c.Fingerprint = copied.Port, copied.Fingerprint })
	server, err := pbsdest.Open(f.dest.Config)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	old := f.client
	f.client = server.Client
	_, group := f.group()
	f.foreign(group.ID, f.snapshot(f.points()[0]).Time)
	f.r.checkPBSPointsOn(t.Context(), f.dest.ID)
	f.want("the copy lacks the older one", []int64{1, 2}, []int64{1})
	f.client = old
}

func TestVaultManagedFormerDestination(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t), "docs")
	f.managedByVault()
	f.run()
	f.run()
	f.run()
	f.moveToLocal()
	f.keep(1)
	f.prune(f.points()[0]) // the newest one there
	run := f.run()
	if list, _ := f.group(); len(list) != 1 || list[0].Ref != f.snapshot(f.pbsPoints()[0]) || len(f.pbsPoints()) != 1 {
		t.Errorf("snapshots = %+v, points = %+v, want the newest one that exists\n%s", list, f.pbsPoints(), f.runLog(run.ID))
	}
	mustContain(t, f.runLog(run.ID), `info Retention pruned 1 Restore Point(s) from "Backup Server", which is no longer one of this Job's Destinations`)
}

func (f *pbsFixture) pbsPoints() []db.RestorePoint {
	return slices.DeleteFunc(f.points(), func(rp db.RestorePoint) bool { return rp.StorageDestID != f.dest.ID })
}

// moveToLocal gives the Job another Primary Destination.
func (f *pbsFixture) moveToLocal() {
	f.t.Helper()
	local := f.id(f.d.CreateStorageDestination(db.StorageDestination{Name: "Local", Type: "local", Config: fmt.Sprintf(`{"path":%q}`, f.t.TempDir())}))
	job := f.job()
	job.StorageDestID, job.BackupTypeChain = local, "full"
	if err := f.d.UpdateJob(job); err != nil {
		f.t.Fatal(err)
	}
}

// Retention keeps a record whose snapshot it could not delete, and stops when
// the operator hands the retention to PBS.
func TestVaultManagedSweepFails(t *testing.T) {
	srv := pbstest.New(t)
	f := newPBSFixture(t, srv, "docs")
	f.managedByVault()
	f.run()
	f.run()
	job := f.job()
	job.RetentionCount = 1
	onDelete := func(do func(http.ResponseWriter) bool) {
		srv.SetHook(func(w http.ResponseWriter, r *http.Request) bool { return r.Method == "DELETE" && do(w) })
	}
	onDelete(func(w http.ResponseWriter) bool { http.Error(w, "datastore is full", 400); return true })
	f.r.enforceRetention(t.Context(), f.dest, job, 2)
	f.want("PBS refused", []int64{1, 2}, nil)
	mustContain(t, f.runLog(2), `warn Retention could not delete 1 Restore Point from "Backup Server"; a later run tries again: refused by Proxmox Backup Server (HTTP 400: datastore is full`)

	onDelete(func(http.ResponseWriter) bool { return false })
	stale := f.dest
	f.configure(func(c *pbsdest.PBSConfig) { c.RetentionMode = pbsdest.RetentionByPBS })
	res := f.r.deleteRestorePointsHeld(t.Context(), stale, f.jobID, "retention", f.points(), heldDeleteOptions{})
	if !res.stopped || res.deleted != 0 {
		t.Errorf("sweep = %+v", res)
	}
	f.r.reportPBSSweep(2, stale, res)
	mustContain(t, f.runLog(2), `Retention stopped on "Backup Server", because the Destination was changed`)
	f.want("the mode changed", []int64{1, 2}, nil)
}

func TestDeletePBSRestorePoint(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	f.run()
	f.run()
	f.run()
	f.run()
	points := f.points() // newest first
	remove := func(rp db.RestorePoint, wantDeleted bool, want error) {
		t.Helper()
		if deleted, err := f.r.DeletePBSRestorePoint(t.Context(), f.dest.ID, rp); deleted != wantDeleted || !errors.Is(err, want) {
			t.Errorf("deleted = %v, %v, want %v, %v", deleted, err, wantDeleted, want)
		}
	}
	remove(points[0], false, nil)
	if !f.exists(f.snapshot(points[0])) {
		t.Error("Vault deleted a snapshot that PBS manages")
	}
	f.want("only the record", []int64{1, 2, 3}, nil)

	f.managedByVault()
	ref := f.snapshot(points[1])
	f.protect(ref, true)
	remove(points[1], false, pbs.ErrProtected)
	f.protect(ref, false)
	release := maintlock.HoldDestination(f.d, f.dest.ID)
	remove(points[1], false, ErrRestorePointBusy)
	release()
	f.r.setRunStatus(&RunStatus{Active: true, RunType: "restore", JobID: f.jobID})
	remove(points[1], false, ErrRestorePointBusy)
	f.r.setRunStatus(nil)
	f.want("nothing was deleted", []int64{1, 2, 3}, nil)
	remove(points[1], true, nil)
	if f.exists(ref) {
		t.Error("the snapshot is still there")
	}
	f.prune(points[2])
	remove(points[2], false, nil) // nothing left to delete
	f.want("the rest", []int64{1}, nil)

	// Another Job that knows the same snapshot keeps it.
	shared := points[3]
	shared.JobID = f.id(f.d.CreateJob(db.Job{Name: "Imported", StorageDestID: f.dest.ID, BackupTypeChain: "full"}))
	shared.JobRunID = f.id(f.d.CreateJobRun(db.JobRun{JobID: shared.JobID, Status: "completed"}))
	f.id(f.d.CreateRestorePoint(shared))
	remove(points[3], false, nil)
	if !f.exists(f.snapshot(points[3])) {
		t.Error("the snapshot of another Restore Point was deleted")
	}
}

func TestForgetJobSnapshots(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	f.managedByVault()
	f.run()
	f.run()
	points := f.points()
	_, group := f.group()
	unknown := f.foreign(group.ID, f.snapshot(points[0]).Time+1)
	protected := f.snapshot(points[1])
	f.protect(protected, true)
	// forget returns the reason in the activity log, or nothing when it worked.
	forget := func(dest db.StorageDestination, during func()) string {
		t.Helper()
		if _, err := f.d.Exec("DELETE FROM activity_log"); err != nil {
			t.Fatal(err)
		}
		f.r.ForgetJobSnapshotsAsync(f.jobID, "My documents", dest, points)
		during()
		f.r.WaitForBackgroundWork()
		logs, err := f.d.ListActivityLogs(10, "system", 0)
		if err != nil || len(logs) > 1 {
			t.Fatalf("logs = %+v, %v", logs, err)
		}
		if len(logs) == 0 {
			return ""
		}
		mustContain(t, logs[0].Message, `the deleted job "My documents"`, `"Backup Server"`)
		return logs[0].Level + " " + logs[0].Message + logs[0].Details
	}
	nothing := func() {}
	if err := f.d.DeleteJob(f.jobID); err != nil {
		t.Fatal(err)
	}

	release := maintlock.HoldDestination(f.d, f.dest.ID)
	mustContain(t, forget(f.dest, func() {
		time.Sleep(300 * time.Millisecond)
		if !f.exists(f.snapshot(points[0])) {
			t.Error("a snapshot was deleted while the Destination was held")
		}
		release()
	}), `"protected":1`)
	if f.exists(f.snapshot(points[0])) || !f.exists(protected) || !f.exists(unknown) {
		t.Error("the cleanup did not delete exactly the unprotected snapshots of the Job")
	}
	f.protect(protected, false)
	if text := forget(f.dest, nothing); text != "" || f.exists(protected) {
		t.Errorf("the snapshot is still there: %s", text)
	}
	// Both are gone from the server where Vault saw them: nothing to say. On
	// another server, nobody knows.
	if text := forget(f.dest, nothing); text != "" {
		t.Errorf("deleted there before: %s", text)
	}
	points[0].PBSSeenOn, points[1].UnavailableReason = "old:8007/store", "not found"
	mustContain(t, forget(f.dest, nothing), "warn 2 snapshots", "were not found", `"not_found":2`)
	points[0].Metadata = `{"pbs":{"version":99}}`
	mustContain(t, forget(f.dest, nothing), "error Not all backups", "1 of 2 snapshots: ")

	stale := f.dest
	f.configure(func(c *pbsdest.PBSConfig) { c.RetentionMode = pbsdest.RetentionByPBS })
	mustContain(t, forget(stale, nothing), "changed or deleted meanwhile")

	wait := pbsCleanupWait
	pbsCleanupWait = 0
	t.Cleanup(func() { pbsCleanupWait = wait })
	defer maintlock.HoldDestination(f.d, f.dest.ID)()
	mustContain(t, forget(stale, nothing), "did not release the Destination in time")
}

// A classic Primary and a PBS Secondary, each with its own Retention Policy.
func TestPBSSecondaryWithItsOwnRetention(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want int // snapshots after five runs
	}{{pbsdest.RetentionByVault, 1}, {pbsdest.RetentionByPBS, 5}} {
		t.Run(tc.mode, func(t *testing.T) {
			f := newPBSFixture(t, pbsServer(t), "docs")
			f.configure(func(c *pbsdest.PBSConfig) { c.RetentionMode = tc.mode })
			classic := f.addDest("Local", false, true)
			f.keep(3)
			job := f.job()
			job.BackupTypeChain = "full" // a Backup Chain would keep its older steps
			if err := f.d.UpdateJob(job); err != nil {
				t.Fatal(err)
			}
			own := []db.JobDestination{{StorageDestID: f.dest.ID, RetentionCount: 1}}
			if err := f.d.SetJobDestinations(t.Context(), f.jobID, own); err != nil {
				t.Fatal(err)
			}
			for range 5 {
				f.completed()
			}
			onClassic := slices.DeleteFunc(f.points(), func(rp db.RestorePoint) bool { return rp.StorageDestID != classic.ID })
			list, _ := f.group()
			if len(onClassic) != 3 || len(f.pbsPoints()) != tc.want || len(list) != tc.want {
				t.Errorf("%d points on the classic Primary and %d on PBS with %d snapshots, want 3, %d and %d", len(onClassic), len(f.pbsPoints()), len(list), tc.want, tc.want)
			}
			f.restores(f.last(f.dest), "docs")
			f.restores(onClassic[len(onClassic)-1], "docs")
		})
	}
}

// The Backup Chain on the classic Destination stays whole when PBS loses points.
func TestPBSPruneLeavesTheClassicBackupChain(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t), "docs")
	classic := f.addDest("Local", false, true)
	f.completed()
	f.write("docs/second.txt", "two")
	f.completed()
	f.prune(f.pbsPoints()[1])
	f.write("docs/third.txt", "three")
	f.completed()
	if n := len(f.pbsPoints()); n != 2 {
		t.Errorf("%d points on PBS, want 2", n)
	}
	if rp := f.last(classic); rp.BackupType != "incremental" {
		t.Errorf("newest classic point = %s, want incremental", rp.BackupType)
	}
	f.restores(f.last(classic), "docs")
	f.restores(f.last(f.dest), "docs")
}

func TestUnavailablePointInTheCatalog(t *testing.T) {
	status, _, warning := RestorePointChainHealth(db.RestorePoint{UnavailableReason: "not found"}, nil, false)
	if status != "unavailable" || warning != "not found" {
		t.Errorf("status = %q, warning = %q", status, warning)
	}
}

// Nothing is checked, and nothing is deleted, on a Destination that cannot be
// opened or has another type.
func TestPBSCheckLeavesOtherDestinationsAlone(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t), "docs")
	f.managedByVault()
	f.run()
	f.run()
	point := f.points()[1]
	f.configure(func(c *pbsdest.PBSConfig) { c.TokenSecret = "" })
	f.r.checkPBSPointsOn(t.Context(), f.dest.ID)
	if deleted, err := f.r.DeletePBSRestorePoint(t.Context(), f.dest.ID, point); deleted || err == nil {
		t.Errorf("deleted = %v, %v", deleted, err)
	}
	if res := f.r.deleteRestorePointsHeld(t.Context(), f.dest, f.jobID, "retention", f.points(), heldDeleteOptions{}); res.kept != 2 || res.err == nil {
		t.Errorf("sweep = %+v", res)
	}
	f.r.ForgetJobSnapshotsAsync(f.jobID, "My documents", f.dest, f.points())
	f.r.WaitForBackgroundWork()
	f.want("without a secret", []int64{1, 2}, nil)
	f.r.checkPBSPointsOn(t.Context(), 9999)

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	f.r.checkPBSPointsOfJob(cancelled, f.jobID, 2)
	f.r.checkPBSPointsOn(cancelled, f.dest.ID)
	f.want("cancelled", []int64{1, 2}, nil)
}

// Retention needs the names of the snapshots only, so a keyfile changes nothing,
// and the snapshot that stays can still be restored.
func TestVaultManagedRetentionWithAKeyfile(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	file, _ := pbstest.Keyfile(t, "scrypt", "pass")
	f.setKeyfile(file, "pass")
	f.managedByVault()
	f.keep(1)
	f.run()
	expired := f.snapshot(f.points()[0])
	f.run()
	f.want("with a keyfile", []int64{2}, nil)
	if f.exists(expired) {
		t.Error("the expired snapshot is still there")
	}
	f.restores(f.points()[0], "docs")
}

func TestReportCrash(t *testing.T) {
	var got error
	func() {
		defer reportCrash(func(err error) { got = err })
		panic("a mistake")
	}()
	if got == nil || got.Error() != "the cleanup crashed: a mistake" {
		t.Errorf("error = %v", got)
	}
}

// An imported Restore Point can name a snapshot under another name of the server.
func TestPBSSnapshotOfAnImportedPointStays(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t), "docs")
	f.managedByVault()
	f.run()
	point := f.points()[0]
	other := f.dest
	other.Name = "By another name"
	other.Config = strings.Replace(strings.Replace(other.Config, f.srv.Host, "pbs.lan", 1), f.srv.Fingerprint, "", 1)
	other.ID = f.id(f.d.CreateStorageDestination(other))
	twin := point
	twin.StorageDestID = other.ID
	twin.JobID = f.id(f.d.CreateJob(db.Job{Name: "Imported", StorageDestID: other.ID, BackupTypeChain: "full"}))
	forgets := func(metadata string, want bool) {
		t.Helper()
		twin.Metadata = metadata
		twin.ID = f.id(f.d.CreateRestorePoint(twin))
		server, err := openPBS(f.dest, destsupport.DeleteBackups)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = server.Close() }()
		if deleted, err := f.r.forgetPBSPointHeld(t.Context(), server, f.dest, point); deleted != want || err != nil {
			t.Errorf("deleted = %v, %v, want %v", deleted, err, want)
		}
		if err := f.d.DeleteRestorePoint(twin.ID); err != nil {
			t.Fatal(err)
		}
	}
	forgets(strings.Replace(point.Metadata, "{", `{"imported":true,`, 1), false)
	forgets(point.Metadata, true) // two backups of one run, on two servers
}
