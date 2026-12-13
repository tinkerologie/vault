package db

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

// untypedPointMetadata is an older deduplicated Restore Point: membership in
// item_manifests and item_sizes, and no item_types (#835).
const untypedPointMetadata = `{"item_manifests":{"Plex":"aa","Jellyfin":"bb"},"item_sizes":{"Plex":1,"Jellyfin":2}}`

func logRunEntry(t *testing.T, d *DB, runID int64, data string) {
	t.Helper()
	if _, err := d.AppendRunLog(context.Background(), RunLogEntry{RunID: runID, Level: "info", Message: "line", Data: data}); err != nil {
		t.Fatalf("AppendRunLog: %v", err)
	}
}

func logItem(t *testing.T, d *DB, runID int64, name, kind string) {
	t.Helper()
	data, _ := json.Marshal(map[string]string{"item_name": name, "item_type": kind})
	logRunEntry(t, d, runID, string(data))
}

func TestResolveItemTypes_RunLogEvidence(t *testing.T) {
	d := openRunLogTestDB(t)
	runID := seedRun(t, d, "dockers")
	// Lines that carry no usable evidence are ignored.
	logRunEntry(t, d, runID, "")
	logRunEntry(t, d, runID, "{not json")
	logRunEntry(t, d, runID, `{"item_name":"Jellyfin"}`)
	logRunEntry(t, d, runID, `{"item_name":"Jellyfin","item_type":7}`)
	logRunEntry(t, d, runID, `{"item_name":"","item_type":"container"}`)
	logItem(t, d, runID, "Plex", "container")
	logItem(t, d, runID, "Plex", "container") // repeated lines are one piece of evidence

	points := []RestorePoint{{ID: 1, JobRunID: runID, Metadata: untypedPointMetadata}}
	got, err := d.ResolveItemTypesContext(context.Background(), points)
	if err != nil {
		t.Fatalf("ResolveItemTypesContext: %v", err)
	}
	want := map[int64]map[string]string{1: {"Plex": "container"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resolved = %v, want %v", got, want)
	}
}

func TestResolveItemTypes_OtherPointEvidenceAndConflicts(t *testing.T) {
	d := openRunLogTestDB(t)
	runID := seedRun(t, d, "dockers")
	logItem(t, d, runID, "Jellyfin", "folder")

	points := []RestorePoint{
		// No run: evidence comes only from the other points.
		{ID: 1, Metadata: untypedPointMetadata},
		// Its run logged Jellyfin as a folder, another point records a container.
		{ID: 2, JobRunID: runID, Metadata: untypedPointMetadata},
		{ID: 3, Metadata: `{"item_sizes":{"Plex":1,"Jellyfin":2},"item_types":{"Plex":"container","Jellyfin":"container"}}`},
	}
	got, err := d.ResolveItemTypesContext(context.Background(), points)
	if err != nil {
		t.Fatalf("ResolveItemTypesContext: %v", err)
	}
	want := map[int64]map[string]string{
		1: {"Plex": "container", "Jellyfin": "container"},
		2: {"Plex": "container"},
		3: {"Plex": "container", "Jellyfin": "container"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resolved = %v, want %v", got, want)
	}
}

func TestResolveItemTypes_RecordedPointsNeedNoQuery(t *testing.T) {
	d := openRunLogTestDB(t)
	points := []RestorePoint{
		{ID: 1, JobRunID: 99, Metadata: `{"item_sizes":{"a":1},"item_types":{"a":"folder"}}`},
		{ID: 2, JobRunID: 98, Metadata: `{}`},
	}
	// A closed database proves the run log is not read when every member
	// already has a recorded type.
	_ = d.Close()
	got, err := d.ResolveItemTypesContext(context.Background(), points)
	if err != nil {
		t.Fatalf("ResolveItemTypesContext: %v", err)
	}
	want := map[int64]map[string]string{1: {"a": "folder"}, 2: {}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resolved = %v, want %v", got, want)
	}
}

// Many untyped points are read in batches below SQLite's parameter limit.
func TestResolveItemTypes_BatchesRunQueries(t *testing.T) {
	d := openRunLogTestDB(t)
	jobID, err := d.CreateJob(Job{Name: "many"})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	var points []RestorePoint
	for i := range runLogEvidenceBatch + 2 {
		runID, err := d.CreateJobRun(JobRun{JobID: jobID, Status: "success", BackupType: "full"})
		if err != nil {
			t.Fatalf("CreateJobRun: %v", err)
		}
		points = append(points, RestorePoint{ID: int64(i + 1), JobRunID: runID, Metadata: `{"item_sizes":{"Plex":1}}`})
	}
	last := points[len(points)-1]
	logItem(t, d, last.JobRunID, "Plex", "container")

	got, err := d.ResolveItemTypesContext(context.Background(), points)
	if err != nil {
		t.Fatalf("ResolveItemTypesContext: %v", err)
	}
	if got[last.ID]["Plex"] != "container" {
		t.Fatalf("last point = %v, want Plex as a container", got[last.ID])
	}
	if kind, ok := got[points[0].ID]["Plex"]; ok {
		t.Fatalf("first point resolved Plex as %q without evidence", kind)
	}
}

func TestResolvePointItemTypes(t *testing.T) {
	d := openRunLogTestDB(t)
	jobID, err := d.CreateJob(Job{Name: "dockers"})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	runID, err := d.CreateJobRun(JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatalf("CreateJobRun: %v", err)
	}
	stored, err := d.CreateRestorePoint(RestorePoint{JobRunID: runID, JobID: jobID, BackupType: "full", StoragePath: "a", Metadata: untypedPointMetadata})
	if err != nil {
		t.Fatalf("CreateRestorePoint: %v", err)
	}
	if _, err := d.CreateRestorePoint(RestorePoint{JobRunID: runID, JobID: jobID, BackupType: "full", StoragePath: "b",
		Metadata: `{"item_sizes":{"Jellyfin":2},"item_types":{"Jellyfin":"container"}}`}); err != nil {
		t.Fatalf("CreateRestorePoint: %v", err)
	}
	logItem(t, d, runID, "Plex", "container")

	point, err := d.GetRestorePoint(stored)
	if err != nil {
		t.Fatalf("GetRestorePoint: %v", err)
	}
	got, err := d.ResolvePointItemTypesContext(context.Background(), point)
	if err != nil {
		t.Fatalf("ResolvePointItemTypesContext: %v", err)
	}
	want := map[string]string{"Plex": "container", "Jellyfin": "container"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stored point = %v, want %v", got, want)
	}

	// A point the job's list doesn't return is still resolved, with the
	// job's retained points as evidence.
	unlisted := RestorePoint{ID: 9999, JobID: jobID, Metadata: `{"item_sizes":{"Jellyfin":5}}`}
	got, err = d.ResolvePointItemTypesContext(context.Background(), unlisted)
	if err != nil {
		t.Fatalf("ResolvePointItemTypesContext: %v", err)
	}
	if !reflect.DeepEqual(got, map[string]string{"Jellyfin": "container"}) {
		t.Fatalf("unlisted point = %v", got)
	}
}

func TestResolveItemTypes_ReportsDatabaseErrors(t *testing.T) {
	d := openRunLogTestDB(t)
	_ = d.Close()
	points := []RestorePoint{{ID: 1, JobID: 1, JobRunID: 1, Metadata: untypedPointMetadata}}
	if _, err := d.ResolveItemTypesContext(context.Background(), points); err == nil {
		t.Fatal("ResolveItemTypesContext on a closed database: want an error")
	}
	if _, err := d.ResolvePointItemTypesContext(context.Background(), points[0]); err == nil {
		t.Fatal("ResolvePointItemTypesContext on a closed database: want an error")
	}
}
