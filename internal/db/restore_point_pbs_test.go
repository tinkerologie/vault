package db

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestPBSSnapshotOfARestorePoint(t *testing.T) {
	want := PBSSnapshot{
		Version: 1, ServerID: "tower-0a1b2c3d", ServerName: "Tower",
		Namespace: "vault", BackupType: "host", BackupID: "tower-0a1b2c3d-job-7", BackupTime: 1767000000,
		Items: []PBSItem{{Name: "My docs", Type: "folder", Archive: "folder-My_docs-11223344", Size: 42}},
	}
	record := RestorePointRecord{BackupType: "full", ItemsDone: 1, PBS: &want}
	got, found, err := record.RestorePoint("docs").PBSSnapshot()
	if err != nil || !found || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("PBSSnapshot() = %+v, %t, %v; want %+v", got, found, err, want)
	}
	if _, found, err := (RestorePointRecord{BackupType: "full"}).RestorePoint("docs").PBSSnapshot(); found || err != nil {
		t.Errorf("a point on another Destination: found = %t, %v", found, err)
	}

	raw, err := record.Manifest(Job{ID: 7, Name: "docs"}, []JobItem{{ItemType: "folder", ItemName: "My docs"}}, 3, "stamp")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Version int         `json:"version"`
		JobName string      `json:"job_name"`
		PBS     PBSSnapshot `json:"pbs"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil || manifest.Version != 2 || manifest.JobName != "docs" || fmt.Sprint(manifest.PBS) != fmt.Sprint(want) {
		t.Errorf("manifest = %+v, %v", manifest, err)
	}
}

// A record that cannot be trusted must not look like a point without a
// snapshot: that one would be restored as a folder of files.
func TestPBSSnapshotRefusesADamagedRecord(t *testing.T) {
	valid := `"version":1,"backup_type":"host","backup_id":"tower-1-job-1","backup_time":1767000000`
	for name, tc := range map[string]struct{ record, want string }{
		"not an object":     {`"x"`, "cannot be read"},
		"null":              {`null`, "no version"},
		"newer":             {`{"version":2}`, "update Vault"},
		"backup type":       {`{"version":1,"backup_type":"vm"}`, "backup type"},
		"path in the group": {`{"version":1,"backup_type":"host","backup_id":"../x","backup_time":1}`, "group name"},
		"no time":           {`{"version":1,"backup_type":"host","backup_id":"x"}`, "backup time"},
		"key fingerprint":   {`{` + valid + `,"key_fingerprint":"ab:cd"}`, "key fingerprint"},
		"path in a name":    {`{` + valid + `,"items":[{"name":"a","type":"folder","archive":"a/../b"}]}`, `item "a"`},
		"archive twice":     {`{` + valid + `,"items":[{"name":"a","type":"folder","archive":"a"},{"name":"b","type":"folder","archive":"a"}]}`, `item "b"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, found, err := RestorePoint{Metadata: `{"pbs":` + tc.record + `}`}.PBSSnapshot()
			if !found || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("found = %t, error = %v; want %q", found, err, tc.want)
			}
		})
	}
}

func TestPBSSnapshotItem(t *testing.T) {
	snap := PBSSnapshot{Items: []PBSItem{
		{Name: "plex", Type: "container", Archive: "container-plex"},
		{Name: "plex", Type: "folder", Archive: "folder-plex"},
		{Name: "docs", Type: "folder", Archive: "folder-docs"},
	}}
	for _, tc := range []struct{ name, itemType, want string }{
		{"plex", "folder", "folder-plex"}, {"docs", "", "folder-docs"}, {"plex", "", ""}, {"docs", "vm", ""}, {"gone", "", ""},
	} {
		if got, found := snap.Item(tc.name, tc.itemType); got.Archive != tc.want || found != (tc.want != "") {
			t.Errorf("Item(%q, %q) = %+v, %t; want archive %q", tc.name, tc.itemType, got, found, tc.want)
		}
	}
}

func TestNewestPBSBackupTime(t *testing.T) {
	d := setupTestDB(t)
	dest, err := d.CreateStorageDestination(StorageDestination{Name: "pbs", Type: "pbs", Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	job, err := d.CreateJob(Job{Name: "docs", StorageDestID: dest})
	if err != nil {
		t.Fatal(err)
	}
	add := func(namespace string, at int64) {
		t.Helper()
		run, err := d.CreateJobRun(JobRun{JobID: job, Status: "completed", BackupType: "full"})
		if err != nil {
			t.Fatal(err)
		}
		rp := RestorePointRecord{BackupType: "full", PBS: &PBSSnapshot{Version: 1, Namespace: namespace, BackupType: "host", BackupID: "g", BackupTime: at}}.RestorePoint("docs")
		rp.JobRunID, rp.JobID, rp.StorageDestID = run, job, dest
		if _, err := d.CreateRestorePoint(rp); err != nil {
			t.Fatal(err)
		}
	}
	add("a", 20)
	add("a", 10)
	add("b", 30)
	for ns, want := range map[string]int64{"a": 20, "b": 30, "c": 0} {
		if got, err := d.NewestPBSBackupTime(t.Context(), job, ns, "g"); got != want || err != nil {
			t.Errorf("namespace %q: %d, %v; want %d", ns, got, err, want)
		}
	}
}

func TestSetSettingOnceIsCreatedOnce(t *testing.T) {
	d := setupTestDB(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	stored, created := map[string]bool{}, 0
	for i := range 16 {
		wg.Go(func() {
			value, isNew, err := d.SetSettingOnce("k", fmt.Sprint("value ", i))
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Error(err)
			}
			stored[value] = true
			if isNew {
				created++
			}
		})
	}
	wg.Wait()
	if len(stored) != 1 || created != 1 {
		t.Errorf("values = %v, created %d times; want one value, created once", stored, created)
	}
}
