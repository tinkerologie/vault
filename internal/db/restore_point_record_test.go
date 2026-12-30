package db

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func jsonObject(t *testing.T, text string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	return m
}

// fullRecord is a record with every fact set.
func fullRecord() RestorePointRecord {
	return RestorePointRecord{
		BackupType: "incremental", Encrypted: true, Verified: true, SizeBytes: 60, ItemsDone: 4, ItemsFailed: 1,
		ParentID: 9, ParentStoragePath: "J/0",
		ItemSizes:        map[string]int64{"web": 10, "vm": 0, "tank": 9007199254740991, "USB": 1},
		ItemTypes:        map[string]string{"web": "container", "vm": "vm", "tank": "zfs", "USB": "folder", "twice": ""},
		FlashItems:       map[string]FlashItem{"USB": {Scope: "config", IncludeLogs: true}},
		Checksums:        map[string]map[string]string{"web": {"data.tar.age": "c1"}},
		ItemManifests:    map[string]string{"USB": strings.Repeat("ab", 32)},
		ItemImageFormats: map[string]string{"web": ImageFormatDigest},
		ItemImageDigests: map[string]string{"web": "r@sha256:1"},
		ItemReadFrom:     map[string]string{"web": "2026-12-30T10:00:00.5Z"},
		VolumesReadFrom:  map[string]map[string]string{"web": {"/a": "2026-12-30T09:00:00Z"}},
		VMCheckpoints:    map[string]string{"vm": "vault-run-7"},
		ZFSSnapshots:     map[string]string{"tank": "tank@s1"},
	}
}

// The stored metadata is what earlier releases wrote and the Web UI reads.
func TestRestorePointRecordMetadata(t *testing.T) {
	t.Parallel()
	rp := fullRecord().RestorePoint("J")
	want := `{"backup_type":"incremental","checksums":{"web":{"data.tar.age":"c1"}},"encryption":"age","flash_items":{"USB":{"flash_scope":"config","include_logs":true}},` +
		`"item_image_digests":{"web":"r@sha256:1"},"item_image_formats":{"web":"digest"},"item_manifests":{"USB":"` + strings.Repeat("ab", 32) + `"},"item_read_from":{"web":"2026-12-30T10:00:00.5Z"},` +
		`"item_sizes":{"USB":1,"tank":9007199254740991,"vm":0,"web":10},"item_types":{"USB":"folder","tank":"zfs","twice":"","vm":"vm","web":"container"},` +
		`"items":4,"items_failed":1,"job_name":"J","parent_restore_point_id":9,"verified":true,"vm_checkpoints":{"vm":"vault-run-7"},"volumes_read_from":{"web":{"/a":"2026-12-30T09:00:00Z"}},"zfs_snapshots":{"tank":"tank@s1"}}`
	if rp.Metadata != want {
		t.Errorf("metadata = %s\nwant       %s", rp.Metadata, want)
	}
	if rp.BackupType != "incremental" || rp.SizeBytes != 60 || rp.ParentRestorePointID != 9 || len(rp.ManifestID) != 32 {
		t.Errorf("row = %+v", rp)
	}
	// On PBS the keyfile protects the backup, or nothing does. Never the Backup Passphrase.
	for fingerprint, want := range map[string]string{"": "none", "ab:cd": EncryptionKeyfile} {
		rp := RestorePointRecord{BackupType: "full", Encrypted: true, PBS: &PBSSnapshot{KeyFingerprint: fingerprint}}.RestorePoint("J")
		if !strings.Contains(rp.Metadata, `"encryption":"`+want+`"`) {
			t.Errorf("metadata with the keyfile %q = %s", fingerprint, rp.Metadata)
		}
	}
	// Without verification the row has no checksums, but manifest.json has.
	unverified := RestorePointRecord{BackupType: "full", Checksums: map[string]map[string]string{"web": {"data.tar": "c1"}}}
	if rp := unverified.RestorePoint("J"); strings.Contains(rp.Metadata, "checksums") {
		t.Errorf("row of an unverified backup = %s", rp.Metadata)
	}
	if raw, err := unverified.Manifest(Job{}, nil, 1, ""); err != nil || !strings.Contains(string(raw), `"data.tar": "c1"`) {
		t.Errorf("manifest of an unverified backup = %s, %v", raw, err)
	}
	empty := RestorePointRecord{BackupType: "full"}.RestorePoint("J")
	if want := `{"backup_type":"full","encryption":"none","items":0,"items_failed":0,"job_name":"J"}`; empty.Metadata != want || empty.ManifestID != nil {
		t.Errorf("empty record = %s, %x", empty.Metadata, empty.ManifestID)
	}
}

func TestManifestRoundTrip(t *testing.T) {
	t.Parallel()
	record := fullRecord()
	items := []JobItem{{ItemName: "web", ItemType: "container", ItemID: "w", Settings: `{"k":1}`}, {ItemName: "vm", ItemType: "vm"}}
	raw, err := record.Manifest(Job{ID: 3, Name: "J", Encryption: "age", VerifyBackup: true}, items, 7, "2026-12-01_020000")
	if err != nil {
		t.Fatal(err)
	}
	manifest := jsonObject(t, string(raw))
	if manifest["parent_storage_path"] != "J/0" || manifest["run_id"] != 7.0 || manifest["items_done"] != 4.0 {
		t.Errorf("manifest = %s", raw)
	}
	original := record.RestorePoint("J")
	imported := ImportedRestorePoint(manifest, ImportedRun{
		JobName: "J", BackupType: "incremental", SizeBytes: 60, ItemsTotal: 2, ItemsFailed: 1, ParentID: 21, ParentStoragePath: "J/0", CreatedJob: true,
	})
	want, got := jsonObject(t, original.Metadata), jsonObject(t, imported.Metadata)
	for key := range want {
		if !slices.Contains([]string{"items", "parent_restore_point_id"}, key) && !reflect.DeepEqual(got[key], want[key]) {
			t.Errorf("%s = %v, want %v", key, got[key], want[key])
		}
	}
	if got["parent_restore_point_id"] != 21.0 || got["imported"] != true || !reflect.DeepEqual(got["manifest_items"], manifest["items"]) {
		t.Errorf("imported = %s", imported.Metadata)
	}
	if !reflect.DeepEqual(imported.ManifestID, original.ManifestID) || imported.ParentRestorePointID != 21 || imported.SizeBytes != 60 {
		t.Errorf("row = %+v", imported)
	}
	if note := imported.ImportNote(); !note.Imported || !note.CreatedJob || note.ParentPath != "J/0" || len(note.ManifestItems) != 2 || len(note.ItemSizes) != 4 {
		t.Errorf("note = %+v", note)
	}
	if note := original.ImportNote(); !reflect.DeepEqual(note, ImportNote{}) {
		t.Errorf("a point that was not imported has the note %+v", note)
	}
	if _, err := record.Manifest(Job{}, []JobItem{{Settings: "{broken"}}, 1, ""); err == nil {
		t.Error("broken Job Item settings were accepted")
	}
}

// ADR 0018: only a digest-only container raises the version, and only classic
// items build on a parent.
func TestManifestVersionAndParent(t *testing.T) {
	t.Parallel()
	id := strings.Repeat("ab", 32)
	folder, vm := JobItem{ItemName: "docs", ItemType: "folder"}, JobItem{ItemName: "vm", ItemType: "vm"}
	for name, tc := range map[string]struct {
		record  RestorePointRecord
		items   []JobItem
		version float64
		parent  bool
	}{
		"classic incremental": {RestorePointRecord{BackupType: "incremental", ItemSizes: map[string]int64{"docs": 1}}, []JobItem{folder}, 2, true},
		"full":                {RestorePointRecord{BackupType: "full"}, []JobItem{folder}, 2, false},
		"archive container":   {RestorePointRecord{BackupType: "full", ItemImageFormats: map[string]string{"a": ImageFormatArchive}}, nil, 2, false},
		"digest container":    {RestorePointRecord{BackupType: "full", ItemImageFormats: map[string]string{"a": ImageFormatArchive, "b": ImageFormatDigest}}, nil, 3, false},
		"deduplicated":        {RestorePointRecord{BackupType: "incremental", ItemManifests: map[string]string{"docs": id}}, []JobItem{folder}, 2, false},
		"mixed":               {RestorePointRecord{BackupType: "differential", ItemManifests: map[string]string{"docs": id}}, []JobItem{folder, vm}, 2, true},
	} {
		tc.record.ParentStoragePath = "J/0"
		raw, err := tc.record.Manifest(Job{Name: "J"}, tc.items, 1, "")
		if err != nil {
			t.Fatal(err)
		}
		m := jsonObject(t, string(raw))
		if _, parent := m["parent_storage_path"]; m["version"] != tc.version || parent != tc.parent {
			t.Errorf("%s: version = %v, parent = %t", name, m["version"], parent)
		}
		if _, tooNew := ManifestVersionTooNew(m); tooNew {
			t.Errorf("%s: this Vault cannot read its own manifest", name)
		}
	}
	for text, tooNew := range map[string]bool{`{}`: false, `{"version":"9"}`: false, `{"version":1}`: false, `{"version":3}`: false, `{"version":4}`: true} {
		if _, got := ManifestVersionTooNew(jsonObject(t, text)); got != tooNew {
			t.Errorf("%s: too new = %t", text, got)
		}
	}
}

func TestManifestHasClassicItems(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{
		`{}`:                           true,
		`{"item_manifests":{"a":""}}`:  true,
		`{"item_manifests":{"a":"x"}}`: false,
		`{"item_manifests":{"a":5}}`:   false,
		`{"item_manifests":{"a":"x"},"items":[{"name":"a"},{"name":""},3]}`: false,
		`{"item_manifests":{"a":"x"},"items":[{"name":"b"}]}`:               true,
		`{"item_manifests":{"a":"x"},"item_sizes":{"a":1,"b":1}}`:           true,
		`{"item_manifests":{"a":"x","b":""},"items":[{"name":"b"}]}`:        true,
	} {
		if got := ManifestHasClassicItems(jsonObject(t, text)); got != want {
			t.Errorf("%s: classic = %t, want %t", text, got, want)
		}
	}
}

// A manifest on storage is not trusted to have the right types.
func TestImportedRestorePointDropsUnusableFacts(t *testing.T) {
	t.Parallel()
	manifest := jsonObject(t, `{"items":"x","item_sizes":[1],"checksums":3,"verified":"yes","encryption":5,
		"item_types":{"a":"","b":4,"":"vm"},"vm_checkpoints":{"v":1,"w":""},"zfs_snapshots":"s","flash_items":{"USB":"config"},"item_image_formats":{"a":null}}`)
	rp := ImportedRestorePoint(manifest, ImportedRun{JobName: "J", BackupType: "full"})
	if want := `{"backup_type":"full","imported":true,"item_types":{"a":""},"items":0,"job_name":"J"}`; rp.Metadata != want {
		t.Errorf("metadata = %s\nwant       %s", rp.Metadata, want)
	}
}

func TestManifestImageFormatError(t *testing.T) {
	t.Parallel()
	for text, item := range map[string]string{
		`{}`: "ok", `{"item_image_formats":null}`: "ok", `{"item_image_formats":{"a":"digest","b":null}}`: "ok",
		`{"item_image_formats":{"a":"oci","b":3}}`: "a", `{"item_image_formats":{"b":3}}`: "b", `{"item_image_formats":["a"]}`: "",
	} {
		bad, _, err := ManifestImageFormatError(jsonObject(t, text))
		if (err == nil) != (item == "ok") || (err != nil && bad != item) {
			t.Errorf("%s: item %q, %v", text, bad, err)
		}
	}
}

func TestReplicaMetadata(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		original, source, want string
		unreadable             bool
	}{
		"empty":           {original: " ", want: `{"replicated_from":"peer"}`},
		"empty object":    {original: "{ }", want: `{"replicated_from":"peer"}`},
		"unknown keys":    {original: `{"items":2,"from_2031":{"big":9007199254740993,"list":[1.50,null]}}`, want: `{"from_2031":{"big":9007199254740993,"list":[1.50,null]},"items":2,"replicated_from":"peer"}`},
		"replica of one":  {original: `{"replicated_from":"first"}`, want: `{"replicated_from":"peer"}`},
		"quotes in name":  {original: `{}`, source: `My "Main" Vault\`, want: `{"replicated_from":"My \"Main\" Vault\\"}`},
		"null":            {original: " null\n", want: `{"replicated_from":"peer"}`, unreadable: true},
		"not an object":   {original: `"raw"`, want: `{"replicated_from":"peer"}`, unreadable: true},
		"malformed":       {original: `{broken`, want: `{"replicated_from":"peer"}`, unreadable: true},
		"number too big":  {original: `{"items":1e999}`, want: `{"replicated_from":"peer"}`, unreadable: true},
		"trailing object": {original: `{"a":1}{"b":2}`, want: `{"replicated_from":"peer"}`, unreadable: true},
	} {
		if tc.source == "" {
			tc.source = "peer"
		}
		got, err := ReplicaMetadata(tc.original, tc.source)
		if got != tc.want || (err != nil) != tc.unreadable {
			t.Errorf("%s: %s, %v; want %s", name, got, err, tc.want)
		}
	}
}

func TestIsReplicaMetadata(t *testing.T) {
	t.Parallel()
	const original = `{"set_name":"ab_1","artifacts":[{"name":"n","artifact_id":9007199254740993}],"ratio":1.50}`
	for stored, want := range map[string]bool{
		// Up to 2026.12.00: nested keys sorted, numbers through float64.
		`{"artifacts":[{"artifact_id":9007199254740992,"name":"n"}],"ratio":1.5,"replicated_from":"peer","set_name":"ab_1"}`:  true,
		`{"artifacts":[{"artifact_id":9007199254740993,"name":"n"}],"ratio":1.50,"replicated_from":"peer","set_name":"ab_1"}`: true,
		`{"artifacts":[],"ratio":1.5,"replicated_from":"peer","set_name":"ab_1"}`:                                             false,
		`{"artifacts":[{"artifact_id":9007199254740992,"name":"n"}],"ratio":1.5,"replicated_from":"other","set_name":"ab_1"}`: false,
		original: false,
		``:       false,
	} {
		if got := IsReplicaMetadata(stored, original, "peer"); got != want {
			t.Errorf("%s: %t, want %t", stored, got, want)
		}
	}
	for _, silent := range []string{"", "{}", "null", "{broken"} {
		if IsReplicaMetadata(`{"replicated_from":"peer"}`, silent, "peer") {
			t.Errorf("%q says nothing, but matches", silent)
		}
	}
}

// Checkpoint and snapshot names mean something only on the server that made
// them: "vault-run-7" of a peer may be another checkpoint here.
func TestLocalCheckpointsAndSnapshots(t *testing.T) {
	t.Parallel()
	const names = `"vm_checkpoints":{"win11":"vault-run-7","odd":5,"none":""},"zfs_snapshots":{"tank/a":"tank/a@s"}`
	for name, tc := range map[string]struct {
		rp    RestorePoint
		local bool
	}{
		"made here":               {RestorePoint{Metadata: `{` + names + `}`}, true},
		"imported":                {RestorePoint{Metadata: `{"imported":true,` + names + `}`}, false},
		"replica":                 {RestorePoint{SourceID: 4, Metadata: `{` + names + `}`}, false},
		"replica, source deleted": {RestorePoint{Metadata: `{"replicated_from":"peer",` + names + `}`}, false},
		"none recorded":           {RestorePoint{Metadata: `{"items":1}`}, false},
		"other shape":             {RestorePoint{Metadata: `{"vm_checkpoints":[],"zfs_snapshots":1}`}, false},
		"unreadable":              {RestorePoint{Metadata: `{`}, false},
		"empty":                   {RestorePoint{}, false},
	} {
		checkpoints, snapshots := tc.rp.LocalVMCheckpoints(), tc.rp.LocalZFSSnapshots()
		if tc.local {
			if len(checkpoints) != 1 || checkpoints["win11"] != "vault-run-7" || len(snapshots) != 1 || snapshots["tank/a"] != "tank/a@s" {
				t.Errorf("%s: %v, %v", name, checkpoints, snapshots)
			}
		} else if len(checkpoints)+len(snapshots) != 0 {
			t.Errorf("%s: %v, %v; want none", name, checkpoints, snapshots)
		}
	}
}

func TestRestorePointChecksums(t *testing.T) {
	t.Parallel()
	for metadata, tc := range map[string]struct {
		item   map[string]string
		total  int
		failed bool
	}{
		`{"items":2,"item_sizes":{"plex":1},"checksums":{"plex":{"a":"1","b":"2"},"other":{"c":"3"}}}`: {item: map[string]string{"a": "1", "b": "2"}, total: 2},
		`{"checksums":{"plex":{"a":"1","b":42}}}`:                                                      {item: map[string]string{"a": "1"}, failed: true},
		`{"checksums":{"plex":"x"}}`:                                                                   {failed: true},
		`{"checksums":"x"}`:                                                                            {failed: true},
		`{"items":1}`:                                                                                  {},
		``:                                                                                             {},
		`not json`:                                                                                     {failed: true},
	} {
		rp := RestorePoint{Metadata: metadata}
		if got := rp.ItemChecksums("plex"); !reflect.DeepEqual(got, tc.item) {
			t.Errorf("%s: item = %v, want %v", metadata, got, tc.item)
		}
		all, err := rp.Checksums()
		if (err != nil) != tc.failed || (err == nil && len(all) != tc.total) {
			t.Errorf("%s: all = %v, %v", metadata, all, err)
		}
	}
}

func TestRecordsItemType(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		metadata, kind string
		matches, known bool
	}{
		{`{"item_types":{"a":"vm"},"manifest_items":[{"name":"a","type":"folder"}]}`, "vm", true, true},
		{`{"item_types":{"a":"vm"},"manifest_items":[{"name":"a","type":"folder"}]}`, "folder", false, true},
		{`{"item_types":{"a":""},"vm_checkpoints":{"a":"c"}}`, "vm", true, true},
		{`{"vm_checkpoints":{"a":"c"}}`, "folder", false, true},
		{`{"manifest_items":[{"name":"a","type":"vm"},{"name":"a","type":"folder"}]}`, "vm", true, true},
		{`{"manifest_items":[{"name":"a","type":"vm"}]}`, "folder", false, true},
		{`{"manifest_items":[{"name":"a"}]}`, "vm", false, false},
		{`{"item_sizes":{"a":1}}`, "vm", false, false},
		{`{`, "vm", false, false},
	} {
		if matches, known := (RestorePoint{Metadata: tc.metadata}).RecordsItemType("a", tc.kind); matches != tc.matches || known != tc.known {
			t.Errorf("%s as %s: %t, %t", tc.metadata, tc.kind, matches, known)
		}
	}
}

func TestRestorePointSingleFacts(t *testing.T) {
	t.Parallel()
	yes, no := true, false
	for metadata, want := range map[string]struct {
		imported, known, appdata, flash, flashErr bool
		verified                                  *bool
		done, failed                              int
	}{
		``:            {},
		`{`:           {flashErr: true},
		`{"items":3}`: {known: true, done: 3},
		`{"items":[1],"items_failed":2,"verified":true}`:   {known: true, failed: 2, verified: &yes},
		`{"items":-1,"items_failed":-1,"verified":false}`:  {known: true, verified: &no},
		`{"imported":true,"source":" AppData.Backup "}`:    {known: true, imported: true, appdata: true},
		`{"imported":"yes","verified":"yes","source":1}`:   {},
		`{"flash_items":{"USB":{"flash_scope":"config"}}}`: {known: true, flash: true},
		`{"flash_items":[]}`:                               {known: true, flashErr: true},
	} {
		rp := RestorePoint{Metadata: metadata}
		if imported, known := rp.Imported(); imported != want.imported || known != want.known {
			t.Errorf("%s: imported = %t, %t", metadata, imported, known)
		}
		if got := rp.VerifiedDuringBackup(); !reflect.DeepEqual(got, want.verified) {
			t.Errorf("%s: verified = %v", metadata, got)
		}
		if done, failed := rp.ItemCounts(); done != want.done || failed != want.failed {
			t.Errorf("%s: counts = %d, %d", metadata, done, failed)
		}
		if got := rp.FromAppdataBackup(); got != want.appdata {
			t.Errorf("%s: from AppData Backup = %t", metadata, got)
		}
		item, found, err := rp.FlashItem("USB")
		if found != want.flash || (err != nil) != want.flashErr || (found && item.Scope != "config") {
			t.Errorf("%s: flash = %+v, %t, %v", metadata, item, found, err)
		}
	}
}

func TestLegacySetRecordMetadata(t *testing.T) {
	t.Parallel()
	metadata, err := LegacySetRecord[string]{Source: LegacySourceAppdataBackup, Imported: true, Artifacts: []LegacyArtifactRecord[string]{{Name: "a"}}}.Metadata()
	if err != nil || !(RestorePoint{Metadata: metadata}).FromAppdataBackup() {
		t.Errorf("metadata = %s, %v", metadata, err)
	}
	if _, err := (LegacySetRecord[func()]{Warnings: []func(){nil}}).Metadata(); err == nil {
		t.Error("warnings that cannot be encoded were accepted")
	}
}
