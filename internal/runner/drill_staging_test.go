package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

// fakeDockerTwoVolumes serves one running container with two bind mounts
// (/config and /media) and an image of imageSize bytes so tests can prove
// Restore Drills never download image.tar or unselected volumes (#858).
type fakeDockerTwoVolumes struct {
	t         *testing.T
	imageSize int
}

func (f *fakeDockerTwoVolumes) serve(name, configSrc, mediaSrc string) http.Handler {
	inspect := map[string]any{
		"Id":     name + "-id",
		"Name":   "/" + name,
		"Image":  "sha256:" + strings.Repeat("b", 64),
		"Config": map[string]any{"Image": "fake/app:latest", "Labels": map[string]string{}},
		"HostConfig": map[string]any{
			"Binds": []string{configSrc + ":/config", mediaSrc + ":/media"},
		},
		"Mounts": []map[string]any{
			{"Type": "bind", "Source": configSrc, "Destination": "/config", "RW": true},
			{"Type": "bind", "Source": mediaSrc, "Destination": "/media", "RW": true},
		},
		"State": map[string]any{"Running": true, "Status": "running"},
	}
	imgBytes := make([]byte, max(f.imageSize, 1024))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.47")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			_, _ = w.Write([]byte("OK"))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": name + "-id", "Names": []string{"/" + name}, "State": "running", "Image": "fake/app:latest"}})
		case strings.HasSuffix(r.URL.Path, "/containers/"+name+"/json"), strings.HasSuffix(r.URL.Path, "/containers/"+name+"-id/json"):
			_ = json.NewEncoder(w).Encode(inspect)
		case strings.HasSuffix(r.URL.Path, "/images/get"):
			w.Header().Set("Content-Type", "application/x-tar")
			_, _ = w.Write(imgBytes)
		case strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:" + strings.Repeat("b", 64), "RepoTags": []string{"fake/app:latest"}})
		default:
			http.NotFound(w, r)
		}
	})
}

func runTwoVolumeContainerBackup(t *testing.T, configSrc, mediaSrc, chain string, imageSize int, between func()) (db.JobRun, *db.DB, string) {
	t.Helper()
	fake := &fakeDockerTwoVolumes{t: t, imageSize: imageSize}
	srv := httptest.NewServer(fake.serve("plex", configSrc, mediaSrc))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_API_VERSION", "")

	r, d := newTestRunner(t)
	r.serverKey = make([]byte, 32)
	storageRoot := t.TempDir()
	cfg, _ := json.Marshal(map[string]string{"path": storageRoot})
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "ct858-" + nextUniqueRunner(t), Type: "local", Config: string(cfg)})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{
		Name: "ct858-" + nextUniqueRunner(t), StorageDestID: destID, BackupTypeChain: chain,
		Enabled: true, Compression: "none", Encryption: "none", ContainerMode: "one_by_one", VerifyBackup: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false, engine.SettingSQLiteOnlineBackup: true})
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: "plex", ItemID: "plex", Settings: string(settings)}); err != nil {
		t.Fatal(err)
	}
	r.RunJob(jobID)
	if between != nil {
		between()
		r.RunJob(jobID)
	}
	runs, err := d.GetJobRuns(jobID, 1)
	if err != nil || len(runs) != 1 || runs[0].Status != "completed" {
		t.Fatalf("backup runs = %+v, %v", runs, err)
	}
	return runs[0], d, storageRoot
}

// tamperChecksum corrupts the stored SHA-256 checksum for a named file inside
// rp's metadata so any attempt to download that file fails checksum verification.
func tamperChecksum(t *testing.T, d *db.DB, rpID int64, itemName, fileName string) {
	t.Helper()
	rp, err := d.GetRestorePoint(rpID)
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(rp.Metadata), &meta); err != nil {
		t.Fatal(err)
	}
	cs, _ := meta["checksums"].(map[string]any)
	if cs == nil {
		cs = map[string]any{}
		meta["checksums"] = cs
	}
	itemCS, _ := cs[itemName].(map[string]any)
	if itemCS == nil {
		itemCS = map[string]any{}
		cs[itemName] = itemCS
	}
	if _, ok := itemCS[fileName]; !ok {
		t.Fatalf("checksum for %s/%s not found in metadata: %v", itemName, fileName, itemCS)
	}
	itemCS[fileName] = strings.Repeat("0", 64)
	updated, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE restore_points SET metadata = ? WHERE id = ?`, string(updated), rpID); err != nil {
		t.Fatal(err)
	}
}

func volumeArchiveForDest(t *testing.T, stepItemDir, mountDest string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(stepItemDir, "volumes.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vols []struct {
		Destination string `json:"destination"`
		Archive     string `json:"archive"`
	}
	if err := json.Unmarshal(data, &vols); err != nil {
		t.Fatal(err)
	}
	for _, v := range vols {
		if v.Destination == mountDest {
			return v.Archive
		}
	}
	t.Fatalf("mount %s not found in volumes.json: %s", mountDest, string(data))
	return ""
}

// TestClassicContainerDrillSkipsImageAndUnselectedVolumes verifies #858 for
// both a single classic full Restore Point and a classic incremental chain:
// image.tar and unselected volume archives are never downloaded, and a normal
// restore still downloads and verifies image.tar.
func TestClassicContainerDrillSkipsImageAndUnselectedVolumes(t *testing.T) {
	for _, chain := range []string{"full", "incremental"} {
		t.Run(chain, func(t *testing.T) {
			configSrc := t.TempDir()
			mediaSrc := t.TempDir()
			writeSQLiteDB791(t, filepath.Join(configSrc, "app.db"))
			if err := os.WriteFile(filepath.Join(mediaSrc, "movie.bin"), make([]byte, 2<<20), 0o600); err != nil {
				t.Fatal(err)
			}
			var between func()
			if chain == "incremental" {
				between = func() {
					writeSQLiteDB791(t, filepath.Join(configSrc, "extra.db"))
					if err := os.WriteFile(filepath.Join(mediaSrc, "movie2.bin"), make([]byte, 1<<20), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}

			backup, d, storageRoot := runTwoVolumeContainerBackup(t, configSrc, mediaSrc, chain, 4<<20, between)
			rps, err := d.ListRestorePoints(backup.JobID)
			if err != nil || len(rps) == 0 {
				t.Fatalf("ListRestorePoints = %+v, %v", rps, err)
			}
			// Tamper image.tar and /media volume archive checksums in EVERY chain
			// step: if the drill downloads either one, checksum verification fails.
			for _, rp := range rps {
				itemDir := filepath.Join(storageRoot, rp.StoragePath, "plex")
				tamperChecksum(t, d, rp.ID, "plex", "image.tar")
				mediaArchive := volumeArchiveForDest(t, itemDir, "/media")
				if _, err := os.Stat(filepath.Join(itemDir, mediaArchive)); err == nil {
					tamperChecksum(t, d, rp.ID, "plex", mediaArchive)
				}
			}

			latest, err := d.GetLastRestorePoint(backup.JobID)
			if err != nil {
				t.Fatal(err)
			}
			r := New(d, nil, make([]byte, 32))

			// Verify ExtractForDrill downloads neither image.tar nor /media volume.
			stats := &storage.DiagStats{}
			ctx := storage.WithDiagStats(context.Background(), stats)
			stageDir := t.TempDir()
			scratchDir := t.TempDir()
			paths := []string{"/config/app.db"}
			if chain == "incremental" {
				paths = append(paths, "/config/extra.db")
			}
			if err := r.ExtractForDrill(ctx, latest, "plex", "container", paths, stageDir, scratchDir); err != nil {
				t.Fatalf("ExtractForDrill downloaded skipped archive or failed: %v", err)
			}
			if read := stats.Snapshot().BytesRead; read >= 1<<20 {
				t.Fatalf("ExtractForDrill read %d bytes (expected well under 1 MiB without image.tar or /media)", read)
			}

			// Verify full drill service passes under a tight budget that would
			// have skipped if image.tar (4 MiB) or /media (2+ MiB) were counted.
			stageRoot := t.TempDir()
			if err := d.SetSetting("staging_dir_override", stageRoot); err != nil {
				t.Fatal(err)
			}
			svc := drill.NewService(d, r, drill.Limits{
				MaxItemBytes: 1 << 20, // 1 MiB cap: smaller than 4 MiB image.tar and 2 MiB /media
				ReserveBytes: 2 << 30,
			}, drill.DefaultKinds()...)
			svc.SetRAMCheck(func(string) bool { return false })
			run, err := svc.Run(context.Background(), drill.Request{JobID: backup.JobID, RestorePoint: latest})
			if err != nil {
				t.Fatalf("svc.Run: %v", err)
			}
			if run.Status != db.DrillStatusPassed {
				t.Fatalf("drill run = %+v, want passed under tight budget", run)
			}

			// Normal (non-drill) staging of the exact same Restore Point MUST still
			// download and verify image.tar (and fail on its tampered checksum).
			if err := r.stageRestorePointItem(context.Background(), latest, "plex", t.TempDir(), "", 0, 100, restoreProgressReporter{}); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
				t.Fatalf("normal restore staging err = %v, want checksum mismatch on image.tar or /media", err)
			}

			// Verify ListForDrill DownloadBytes and DownloadBytesFor exclude image.tar
			// and unselected volumes accurately.
			listing, err := r.ListForDrill(context.Background(), latest, "plex", "container")
			if err != nil {
				t.Fatalf("ListForDrill: %v", err)
			}
			var imageBytes, mediaBytes, configBytes int64
			for _, rp := range rps {
				itemDir := filepath.Join(storageRoot, rp.StoragePath, "plex")
				if info, err := os.Stat(filepath.Join(itemDir, "image.tar")); err == nil {
					imageBytes += info.Size()
				}
				if info, err := os.Stat(filepath.Join(itemDir, volumeArchiveForDest(t, itemDir, "/media"))); err == nil {
					mediaBytes += info.Size()
				}
				if info, err := os.Stat(filepath.Join(itemDir, volumeArchiveForDest(t, itemDir, "/config"))); err == nil {
					configBytes += info.Size()
				}
			}
			if listing.DownloadBytes >= imageBytes {
				t.Fatalf("DownloadBytes = %d, should exclude image.tar (%d bytes)", listing.DownloadBytes, imageBytes)
			}
			forConfig := listing.DownloadBytesFor(paths)
			if forConfig < configBytes || forConfig >= mediaBytes {
				t.Fatalf("DownloadBytesFor(%v) = %d, want >= configBytes (%d) and < mediaBytes (%d)", paths, forConfig, configBytes, mediaBytes)
			}

			// Tampering a FETCHED volume archive's checksum must still fail the drill.
			latestItemDir := filepath.Join(storageRoot, latest.StoragePath, "plex")
			configArchive := volumeArchiveForDest(t, latestItemDir, "/config")
			tamperChecksum(t, d, latest.ID, "plex", configArchive)
			latestReloaded, err := d.GetRestorePoint(latest.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.ExtractForDrill(context.Background(), latestReloaded, "plex", "container", paths, t.TempDir(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
				t.Fatalf("ExtractForDrill with tampered selected volume = %v, want checksum mismatch", err)
			}
		})
	}
}

func TestClassifyContainerDrillFileAndStepDownload(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wantKind drillFileKind
		wantBase string
	}{
		{"image.tar", drillFileSkip, ""},
		{"image.tar.gz", drillFileSkip, ""},
		{"image.tar.zst.age", drillFileSkip, ""},
		{"volume_0.tar.listing.json", drillFileSkip, ""},
		{"volume_0.tar.zst.listing.json.age", drillFileSkip, ""},
		{"volume_0.tar.index.json", drillFileSkip, ""},
		{"volume_0.tar.gz.index.json.age", drillFileSkip, ""},
		{"volume_0.tar", drillFileVolume, "volume_0.tar"},
		{"volume_abc123.tar.zst.age", drillFileVolume, "volume_abc123.tar"},
		{"config.json", drillFileBase, ""},
		{"config.json.age", drillFileBase, ""},
		{"volumes.json", drillFileBase, ""},
		{"template.xml", drillFileBase, ""},
		{"database.meta.json", drillFileBase, ""},
		{"database.sql.zst", drillFileBase, ""},
	} {
		gotKind, gotBase := classifyContainerDrillFile(tc.name)
		if gotKind != tc.wantKind || gotBase != tc.wantBase {
			t.Errorf("classifyContainerDrillFile(%q) = (%v, %q), want (%v, %q)", tc.name, gotKind, gotBase, tc.wantKind, tc.wantBase)
		}
	}

	// Unmapped volumes and clashing names fall back conservatively while still skipping image.tar.
	entries := []storage.FileInfo{
		{Path: "p/app/subdir", IsDir: true},
		{Path: "p/app/image.tar", Size: 10000},
		{Path: "p/app/config.json", Size: 100},
		{Path: "p/app/empty.txt", Size: 0},
		{Path: "p/app/volume_0.tar", Size: 500},
		{Path: "p/app/volume_0.tar.gz", Size: 400}, // clashes with volume_0.tar -> triggers fallback branch
		{Path: "p/app/volume_unmapped.tar", Size: 300},
	}
	vols := []classicVolumeEntry{
		{Destination: "", Archive: "ignored.tar"},
		{Destination: "/config", Archive: "volume_0.tar.zst"},
	}
	sd := buildContainerStepDownload(entries, nil, vols)
	if sd.BaseBytes != 400 { // config.json (100) + volume_unmapped.tar (300)
		t.Fatalf("sd.BaseBytes = %d, want 400", sd.BaseBytes)
	}
	if len(sd.Volumes) != 2 || sd.TotalBytes() != 1300 {
		t.Fatalf("sd = %+v, want 2 mapped volume entries totalling 1300", sd)
	}
}

func TestStageRestorePointItemDirectIsolatedDrillEdges(t *testing.T) {
	f := newListingFixture(t)
	// Step with volumes.json + unselected volume + image.tar: only volumes.json is downloaded
	// (tests looksLikeContainerRestoreFiles + preDownloaded>0 with len(restoreFiles)==0).
	f.volumes("s1", "plex",
		map[string]any{"destination": "/config", "backed_up": true, "archive": "volume_0.tar"},
		map[string]any{"destination": "/media", "backed_up": true, "archive": "volume_1.tar"},
	)
	f.raw("s1", "plex", "image.tar", make([]byte, 2048))
	f.raw("s1", "plex", "volume_1.tar", make([]byte, 1024))
	rp := f.point("s1", "full", 0, "")

	ctx := engine.WithRestoreSelection(engine.WithIsolatedDrill(context.Background()), []string{"/config/app.db"})
	tmp := t.TempDir()
	if err := f.r.stageRestorePointItem(ctx, rp, "plex", tmp, "", 0, 100, restoreProgressReporter{}); err != nil {
		t.Fatalf("stageRestorePointItem: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmp, "volumes.json")); err != nil {
		t.Fatalf("expected volumes.json staged: %v", err)
	}
	for _, skipped := range []string{"image.tar", "volume_1.tar"} {
		if _, err := os.Stat(filepath.Join(tmp, skipped)); !os.IsNotExist(err) {
			t.Fatalf("%s should not have been downloaded during isolated drill", skipped)
		}
	}

	// Step without volumes.json: image.tar still skipped, unmapped volume_0.tar kept conservatively.
	f.raw("s2", "plex", "config.json", []byte(`{}`))
	f.raw("s2", "plex", "image.tar", make([]byte, 2048))
	f.raw("s2", "plex", "volume_0.tar", []byte("vol"))
	rp2 := f.point("s2", "full", 0, "")
	tmp2 := t.TempDir()
	if err := f.r.stageRestorePointItem(ctx, rp2, "plex", tmp2, "", 0, 100, restoreProgressReporter{}); err != nil {
		t.Fatalf("stageRestorePointItem without volumes.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmp2, "image.tar")); !os.IsNotExist(err) {
		t.Fatalf("image.tar should not be downloaded without volumes.json")
	}
	if _, err := os.Stat(filepath.Join(tmp2, "volume_0.tar")); err != nil {
		t.Fatalf("unmapped volume_0.tar should be downloaded conservatively: %v", err)
	}

	// Tampered checksum on volumes.json fails fast inside stageContainerDrillFilter.
	rpBadVol := f.point("s1", "full", 0, `{"checksums":{"plex":{"volumes.json":"`+strings.Repeat("0", 64)+`"}}}`)
	if err := f.r.stageRestorePointItem(ctx, rpBadVol, "plex", t.TempDir(), "", 0, 100, restoreProgressReporter{}); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("tampered volumes.json err = %v, want checksum mismatch", err)
	}

	// Malformed volumes.json fails cleanly inside stageContainerDrillFilter.
	f.raw("s3", "plex", "volumes.json", []byte("{not json"))
	rpMalformedVol := f.point("s3", "full", 0, "")
	if err := f.r.stageRestorePointItem(ctx, rpMalformedVol, "plex", t.TempDir(), "", 0, 100, restoreProgressReporter{}); err == nil || !strings.Contains(err.Error(), "reading volumes.json") {
		t.Fatalf("malformed volumes.json err = %v, want reading volumes.json", err)
	}

	// Folder item without config.json/volumes.json is not filtered as a container.
	f.raw("f1", "folder", "data.tar", []byte("data"))
	rpFolder := f.point("f1", "full", 0, "")
	tmpFolder := t.TempDir()
	if err := f.r.stageRestorePointItem(ctx, rpFolder, "folder", tmpFolder, "", 0, 100, restoreProgressReporter{}); err != nil {
		t.Fatalf("folder isolated drill staging: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmpFolder, "data.tar")); err != nil {
		t.Fatalf("folder data.tar not staged: %v", err)
	}
}

func TestListForDrillContainerEffectiveListingMissingEarlierStep(t *testing.T) {
	f := newListingFixture(t)
	// Full step does not have an item directory (e.g. container added later);
	// incremental step has the effective listing + config.json + volume_0.tar + image.tar.
	full := f.point("empty_full", "full", 0, "")
	f.volumes("inc_eff", "plex",
		map[string]any{"destination": "/config", "backed_up": true, "archive": "volume_0.tar"},
	)
	f.raw("inc_eff", "plex", "config.json", make([]byte, 30))
	f.raw("inc_eff", "plex", "image.tar", make([]byte, 4096))
	f.raw("inc_eff", "plex", "volume_0.tar", make([]byte, 120))
	f.sidecar("inc_eff", "plex", "volume_0.tar"+engine.ListingSuffix, engine.TarIndexEntry{Path: "app.db", Size: 10, SQLiteSnapshot: true})
	inc := f.point("inc_eff", "incremental", full.ID, "")

	l, err := f.r.ListForDrill(context.Background(), inc, "plex", "container")
	if err != nil {
		t.Fatalf("ListForDrill: %v", err)
	}
	volInfo, _ := os.Stat(filepath.Join(f.root, "inc_eff", "plex", "volumes.json"))
	want := volInfo.Size() + 30 + 120
	if l.DownloadBytes != want || l.DownloadBytesFor([]string{"/config/app.db"}) != want {
		t.Fatalf("DownloadBytes=%d DownloadBytesFor=%d, want %d", l.DownloadBytes, l.DownloadBytesFor([]string{"/config/app.db"}), want)
	}

	// Cancelled context during populateContainerDownloadSteps returns context.Canceled.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	var out drill.Listing
	if err := f.r.populateContainerDownloadSteps(cancelled, storage.NewLocalAdapter(f.root), []db.RestorePoint{inc}, "plex", "", nil, &out); err != context.Canceled {
		t.Fatalf("cancelled populateContainerDownloadSteps = %v, want context.Canceled", err)
	}
}

func TestReadStagedVolumesJSON_OversizedReturnsBoundedError(t *testing.T) {
	dir := t.TempDir()
	volPath := filepath.Join(dir, "volumes.json")
	payload := `[{"destination":"/config","backed_up":true,"archive":"volume_0.tar"}]`
	if err := os.WriteFile(volPath, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := readStagedVolumesJSON(volPath, 16); !errors.Is(err, bounded.ErrTooLarge) {
		t.Fatalf("oversized volumes.json err = %v, want bounded.ErrTooLarge", err)
	}
	vols, err := readStagedVolumesJSON(volPath, int64(len(payload)))
	if err != nil || len(vols) != 1 || vols[0].Destination != "/config" {
		t.Fatalf("at-limit volumes.json = (%+v, %v), want 1 entry", vols, err)
	}
	if _, err := readStagedVolumesJSON(filepath.Join(dir, "missing.json"), bounded.ManifestBytes); err == nil || !strings.Contains(err.Error(), "reading volumes.json") {
		t.Fatalf("missing volumes.json err = %v, want reading volumes.json", err)
	}
}

func TestBuildContainerStepDownloadExcludesDatabaseDumpsFromMergeBytes(t *testing.T) {
	const giB = 1024 * 1024 * 1024
	vols := []classicVolumeEntry{
		{Destination: "/config", BackedUp: true, Archive: "volume_0.tar"},
	}
	entries := []storage.FileInfo{
		{Path: "job/run/app/config.json", Size: 200},
		{Path: "job/run/app/volumes.json.age", Size: 150},
		{Path: "job/run/app/template.xml", Size: 100},
		{Path: "job/run/app/database.sql", Size: 16 * giB},
		{Path: "job/run/app/database.meta.json", Size: 80},
		{Path: "job/run/app/image.tar.zst", Size: 2 * giB},
		{Path: "job/run/app/volume_0.tar.zst", Size: 5000},
		{Path: "job/run/app/volume_unmapped.tar.zst", Size: 700},
	}
	sd := buildContainerStepDownload(entries, nil, vols)
	wantBase := int64(200 + 150 + 100 + 16*giB + 80 + 700)
	if sd.BaseBytes != wantBase {
		t.Fatalf("BaseBytes = %d, want %d", sd.BaseBytes, wantBase)
	}
	// Selective chain merge copies only config.json/volumes.json/template.xml
	// and unmapped volumes — never database.sql or database.meta.json.
	wantMerge := int64(200 + 150 + 100 + 700)
	if sd.MergeBytes != wantMerge {
		t.Fatalf("MergeBytes = %d, want %d (must exclude 16 GiB database.sql)", sd.MergeBytes, wantMerge)
	}
	if len(sd.Volumes) != 1 || sd.Volumes[0].Destination != "/config" || sd.Volumes[0].Size != 5000 {
		t.Fatalf("Volumes = %+v, want 1 /config entry of 5000", sd.Volumes)
	}
}
