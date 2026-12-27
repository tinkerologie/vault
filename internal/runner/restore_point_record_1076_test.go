package runner

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/flash"
)

const (
	hexA1076 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	hexB1076 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func decoded1076(t *testing.T, text string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	return m
}

// importStored1076 imports what a fresh Vault finds in dir and returns the only
// Restore Point it makes for each storage path.
func importStored1076(t *testing.T, dir string) (*Runner, *db.DB, map[string]db.RestorePoint) {
	t.Helper()
	r, d, _ := setupTestRunner(t)
	dest := createLocalDest(t, d, dir)
	manifests, err := r.ScanStorageManifests(dest)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := importCount(r, dest.ID, manifests); err != nil || n != len(manifests) || n == 0 {
		t.Fatalf("imported %d of %d: %v", n, len(manifests), err)
	}
	jobs, err := d.ListJobs()
	if err != nil {
		t.Fatal(err)
	}
	points := map[string]db.RestorePoint{}
	for _, job := range jobs {
		rps, err := d.ListRestorePoints(job.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, rp := range rps {
			points[rp.StoragePath] = rp
		}
	}
	return r, d, points
}

// An imported Restore Point knows about each item what the original recorded.
func TestImportKeepsItemFacts(t *testing.T) {
	r, d, dir := setupTestRunner(t)
	dest := createLocalDest(t, d, dir)
	jobID, err := d.CreateJob(db.Job{Name: "facts", BackupTypeChain: "incremental", Compression: "none", Encryption: "none", VerifyBackup: true, StorageDestID: dest.ID})
	if err != nil {
		t.Fatal(err)
	}
	job, _ := d.GetJob(jobID)
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	digest := "ghcr.io/example/web@sha256:" + hexA1076
	var items []db.JobItem
	entry := func(name, kind string, meta map[string]any, full bool) capturedItemEntry {
		stage := t.TempDir()
		b458WriteFile(t, filepath.Join(stage, "data.bin"), "bytes of "+name)
		item := db.JobItem{JobID: jobID, ItemName: name, ItemType: kind}
		items = append(items, item)
		return capturedItemEntry{
			engineItem: engine.BackupItem{Name: name, Type: kind, Settings: map[string]any{}}, dbItem: item, tmpDir: stage, fullCapture: full,
			result: &engine.BackupResult{ItemName: name, Success: true, Meta: meta, Files: []engine.BackupFile{{Name: "data.bin", Size: int64(9 + len(name))}}},
		}
	}
	deliver := func(path, backupType string, parent *db.RestorePoint) db.RestorePoint {
		t.Helper()
		items = nil
		full := backupType == "full"
		target := &fanoutTarget{dest: dest, role: db.JobRunDestRolePrimary, basePath: path, startedAt: time.Now(), bt: backupTypeResult{BackupType: backupType, ParentRP: parent}}
		captured := []capturedItemEntry{
			entry("web", "container", map[string]any{engine.MetaContainerImageFormat: db.ImageFormatDigest, engine.MetaContainerImageDigest: digest}, full),
			entry("win11", "vm", map[string]any{"vm_checkpoint": "vault-run-7"}, full),
			entry("tank/data", "zfs", map[string]any{"zfs_snapshot": "tank/data@vault_backup_1"}, full),
			entry("USB", "folder", nil, full),
		}
		// The Job also has an item that was not backed up.
		r.deliverCapturedItemsToDest(t.Context(), job, append(items, db.JobItem{JobID: jobID, ItemName: "failed", ItemType: "folder"}), runID, "2026-12-10_010000", "",
			map[string]flash.Options{"USB": {Scope: flash.ScopeConfig}}, captured, 1, 0, 0, target, 1)
		rp, err := d.GetRestorePoint(target.restorePointID)
		if err != nil {
			t.Fatalf("status %q, error %q: %v", target.status, target.errMsg, err)
		}
		return rp
	}
	full := deliver("facts/2026-12-10_010000", "full", nil)
	inc := deliver("facts/2026-12-11_010000", "incremental", &full)

	_, _, points := importStored1076(t, dir)
	for _, original := range []db.RestorePoint{full, inc} {
		imported := points[original.StoragePath]
		want, got := decoded1076(t, original.Metadata), decoded1076(t, imported.Metadata)
		for _, key := range []string{"item_sizes", "item_types", "item_image_formats", "item_image_digests", "checksums", "vm_checkpoints", "zfs_snapshots", "flash_items", "encryption", "verified", "backup_type"} {
			if want[key] == nil {
				t.Errorf("the original has no %s", key)
			}
			if !reflect.DeepEqual(got[key], want[key]) {
				t.Errorf("%s: %s = %v, want %v", original.StoragePath, key, got[key], want[key])
			}
		}
		if Membership(imported, ItemSelection{ItemName: "web", ItemType: "container"}) != Confirmed || Membership(imported, ItemSelection{ItemName: "failed", ItemType: "folder"}) != Missing {
			t.Errorf("%s: the items are not told apart: %s", original.StoragePath, imported.Metadata)
		}
	}
	if points[inc.StoragePath].ParentRestorePointID != points[full.StoragePath].ID {
		t.Error("the Backup Chain is lost")
	}
}

// oldManifests are the shapes of manifest.json that releases wrote, each with
// the metadata that an import made of it before #1076.
var oldManifests = map[string]struct {
	manifest, metadata string
	rowID              bool
	// unknown are the items that the manifest names without saying whether they
	// were backed up.
	unknown []string
}{
	// v2026.03.00 to v2026.04.00: version 1, no items.
	"v1": {
		manifest: `{"version":1,"job_name":"J","job_id":1,"run_id":4,"backup_type":"full","encryption":"none","compression":"zstd","items_done":2,"items_failed":1,"size_bytes":30,"verified":true,"timestamp":"2026-03-01_020000","created_at":"2026-03-01T02:00:00Z","checksums":{"a":{"data.tar.zst":"c1"}}}`,
		metadata: `{"items":2,"items_failed":1,"job_name":"J","backup_type":"full","imported":true,"import_created_job":true,"encryption":"none","verified":true,"checksums":{"a":{"data.tar.zst":"c1"}}}`,
		unknown:  []string{"a", "b"},
	},
	// v2026.05.00 to v2026.05.02: items and Job settings.
	"v2 classic": {
		manifest: `{"version":2,"job_name":"J","job_id":1,"run_id":4,"backup_type":"full","backup_type_chain":"full","encryption":"","compression":"none","retention_count":7,"retention_days":30,"container_mode":"one_by_one","vm_mode":"","notify_on":"failure","verify_backup":false,"items":[{"name":"a","type":"container","id":"x"},{"name":"b","type":"vm","id":"y","settings":{"k":1}}],"items_done":1,"items_failed":1,"size_bytes":30,"verified":false,"timestamp":"2026-05-01_020000","created_at":"2026-05-01T02:00:00Z"}`,
		metadata: `{"items":2,"items_failed":1,"job_name":"J","backup_type":"full","imported":true,"import_created_job":true,"verified":false,"manifest_items":[{"name":"a","type":"container","id":"x"},{"name":"b","type":"vm","id":"y","settings":{"k":1}}]}`,
		unknown:  []string{"a", "b"},
	},
	// v2026.05.03 to v2026.12.00, Deduplicated Destination with a classic VM.
	"v2 mixed": {
		manifest: `{"version":2,"job_name":"J","job_id":1,"run_id":4,"backup_type":"full","backup_type_chain":"full","encryption":"none","compression":"none","retention_count":7,"retention_days":30,"container_mode":"one_by_one","vm_mode":"live","notify_on":"failure","verify_backup":true,"items":[{"name":"a","type":"folder","id":"a"},{"name":"b","type":"vm","id":"y"}],"items_done":2,"items_failed":0,"size_bytes":30,"verified":true,"timestamp":"2026-06-01_020000","created_at":"2026-06-01T02:00:00Z","item_manifests":{"a":"` + hexA1076 + `","b":""}}`,
		metadata: `{"items":2,"job_name":"J","backup_type":"full","imported":true,"import_created_job":true,"encryption":"none","verified":true,"item_manifests":{"a":"` + hexA1076 + `"},"manifest_items":[{"name":"a","type":"folder","id":"a"},{"name":"b","type":"vm","id":"y"}]}`,
		rowID:    true,
		unknown:  []string{"b"},
	},
	// Pre-release builds of 2027.1: version 3 for a Digest-Only Container Backup.
	"v3 digest": {
		manifest: `{"version":3,"job_name":"J","job_id":1,"run_id":4,"backup_type":"incremental","container_image_digest_only":true,"encryption":"none","items":[{"name":"a","type":"container","id":"a"}],"items_done":1,"items_failed":0,"size_bytes":30,"verified":true,"created_at":"2026-12-01T02:00:00Z","item_image_formats":{"a":"digest"},"item_image_digests":{"a":"r@sha256:1","b":""},"parent_storage_path":"J/0"}`,
		metadata: `{"items":1,"job_name":"J","backup_type":"incremental","imported":true,"import_created_job":true,"parent_storage_path":"J/0","encryption":"none","verified":true,"item_image_formats":{"a":"digest"},"item_image_digests":{"a":"r@sha256:1"},"manifest_items":[{"name":"a","type":"container","id":"a"}]}`,
		unknown:  []string{"a"},
	},
	// Hand-made or very old: only sizes name the items.
	"sizes only": {
		manifest: `{"job_name":"J","run_id":4,"backup_type":"full","items_done":1,"created_at":"2026-03-01T02:00:00Z","item_sizes":{"a":10},"checksums":{}}`,
		metadata: `{"items":1,"job_name":"J","backup_type":"full","imported":true,"import_created_job":true,"item_sizes":{"a":10}}`,
	},
}

func TestImportOfOlderManifests(t *testing.T) {
	for name, tc := range oldManifests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			b458WriteFile(t, filepath.Join(dir, "J", "1", "manifest.json"), tc.manifest)
			_, _, points := importStored1076(t, dir)
			rp := points["J/1"]
			if got, want := decoded1076(t, rp.Metadata), decoded1076(t, tc.metadata); !reflect.DeepEqual(got, want) {
				t.Errorf("metadata = %s\nwant %s", rp.Metadata, tc.metadata)
			}
			if (len(rp.ManifestID) == 32) != tc.rowID {
				t.Errorf("row ID = %x", rp.ManifestID)
			}
			for _, item := range tc.unknown {
				for _, kind := range []string{"container", "vm", "folder"} {
					if got := Membership(rp, ItemSelection{ItemName: item, ItemType: kind}); got != Unknown {
						t.Errorf("membership of %s as %s = %s, want unknown", item, kind, got)
					}
				}
			}
		})
	}
}

// A run whose manifest ID Garbage Collection refuses on storage must not become
// one that it accepts by being imported.
func TestImportKeepsInvalidManifestIDs(t *testing.T) {
	for name, entries := range map[string]string{
		"not text":      `{"a":"` + hexA1076 + `","b":5}`,
		"null":          `{"b":null}`,
		"not an object": `["` + hexB1076 + `"]`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			b458WriteFile(t, filepath.Join(dir, "J", "1", "manifest.json"),
				`{"version":2,"job_name":"J","run_id":4,"backup_type":"full","items_done":2,"items":[{"name":"a","type":"folder"},{"name":"b","type":"folder"}],"item_manifests":`+entries+`}`)
			_, _, points := importStored1076(t, dir)
			rp := points["J/1"]
			if _, err := rp.ManifestIDs(); err == nil {
				t.Errorf("the invalid ID is gone: %s", rp.Metadata)
			}
			if _, _, err := rp.ItemManifest("b"); err == nil {
				t.Error("b is restored as a classic item")
			}
		})
	}
}

// The checkpoint names in an imported or replicated Restore Point are those of
// another server, so the next backup of the VM is a full one.
func TestForeignCheckpointsStartNoIncremental(t *testing.T) {
	const metadata = `"item_sizes":{"win11":1,"tank/a":1},"vm_checkpoints":{"win11":"vault-run-7"},"zfs_snapshots":{"tank/a":"tank/a@s"}}`
	for name, tc := range map[string]struct {
		parent db.RestorePoint
		want   string
	}{
		"made here": {db.RestorePoint{ID: 1, Metadata: `{` + metadata}, "incremental"},
		"imported":  {db.RestorePoint{ID: 1, Metadata: `{"imported":true,` + metadata}, "full"},
		"replica":   {db.RestorePoint{ID: 1, SourceID: 2, Metadata: `{` + metadata}, "full"},
	} {
		for _, item := range []db.JobItem{{ItemName: "win11", ItemType: "vm"}, {ItemName: "tank/a", ItemType: "zfs"}} {
			target := &fanoutTarget{dest: db.StorageDestination{ID: 1}, bt: backupTypeResult{BackupType: "incremental", ParentRP: &tc.parent}}
			got := engine.BackupItem{Name: item.ItemName, Type: item.ItemType, Settings: map[string]any{}}
			(&fanoutRun{job: db.Job{ID: 1}, runID: 1, healthy: []*fanoutTarget{target}}).configureBackupItem(&got, item, item.ItemName, map[string]any{})
			if got.Settings["backup_type"] != tc.want {
				t.Errorf("%s: %s backup is %v, want %s", name, item.ItemType, got.Settings["backup_type"], tc.want)
			}
		}
	}
}
