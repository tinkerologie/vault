package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/storage"
)

func TestDrillStaging_ImageRefSidecarBudget(t *testing.T) {
	if !isChainMergeSidecar(engine.ContainerImageRefFile) {
		t.Fatal("isChainMergeSidecar(image_ref.json) = false, want true")
	}
	if !isChainMergeSidecar(engine.ContainerImageRefFile + ".age") {
		t.Fatal("isChainMergeSidecar(image_ref.json.age) = false, want true")
	}
	entries := []storage.FileInfo{
		{Path: "rp/app/config.json", Size: 200},
		{Path: "rp/app/" + engine.ContainerImageRefFile, Size: 180},
		{Path: "rp/app/volume_0.tar", Size: 1000},
	}
	vols := []classicVolumeEntry{{Destination: "/config", BackedUp: true, Archive: "volume_0.tar"}}
	sd := buildContainerStepDownload(entries, nil, vols)
	if sd.BaseBytes != 380 || sd.MergeBytes != 380 {
		t.Fatalf("StepDownload = %+v, want BaseBytes=380 MergeBytes=380", sd)
	}

	// chainItemIsDigestOnly inspects the newest step containing the item.
	chain := []db.RestorePoint{
		{Metadata: `{"item_sizes":{"app":1},"item_image_formats":{"app":"digest"}}`},
		{Metadata: `{"item_sizes":{"other":1},"item_image_formats":{"other":"archive"}}`},
		{Metadata: `{"item_sizes":{"app":1}}`},
	}
	if !chainItemIsDigestOnly(chain, "app") {
		t.Fatal("chainItemIsDigestOnly(app) = false, want true")
	}
	if chainItemIsDigestOnly(chain, "other") {
		t.Fatal("chainItemIsDigestOnly(other) = true, want false")
	}
	if chainItemIsDigestOnly(nil, "app") {
		t.Fatal("chainItemIsDigestOnly(nil, app) = true, want false")
	}
}

func TestDrillDumpClassic_FallsBackToImageRef(t *testing.T) {
	const pgDigest = "docker.io/library/postgres@sha256:4444444444444444444444444444444444444444444444444444444444444444"
	f := newListingFixture(t)
	ctx := context.Background()
	dump := []byte("CREATE TABLE t (id int);\n")
	meta, _ := json.Marshal(engine.DatabaseDumpMeta{Kind: engine.DatabasePostgres, UncompressedBytes: int64(len(dump)), Validated: true})
	ref := testImageRefJSON(t, "postgres:16", pgDigest)

	// 1. Plaintext digest-only classic dump (no image_meta.json, only image_ref.json).
	f.raw("d1", "pg", "database.sql.gz", gz(t, dump))
	f.raw("d1", "pg", engine.DatabaseDumpMetaFile, meta)
	f.raw("d1", "pg", "config.json", drillInspect)
	f.raw("d1", "pg", engine.ContainerImageRefFile, ref)
	rp := f.point("d1", "full", 0, "")
	l, err := f.r.ListForDrill(ctx, rp, "pg", "container")
	if err != nil || l.Dump == nil {
		t.Fatalf("digest-only listing = %+v, %v", l, err)
	}
	if l.Dump.Image.Ref != "postgres:16" || len(l.Dump.Image.RepoDigests) != 1 || l.Dump.Image.RepoDigests[0] != pgDigest {
		t.Fatalf("digest-only dump image = %+v, want RepoDigests=[%s]", l.Dump.Image, pgDigest)
	}
	outPath, err := f.r.ExtractDumpForDrill(ctx, rp, "pg", t.TempDir())
	if err != nil {
		t.Fatalf("ExtractDumpForDrill: %v", err)
	}
	if got, _ := os.ReadFile(outPath); string(got) != string(dump) {
		t.Fatalf("extracted dump = %q, want %q", got, dump)
	}

	// 2. Encrypted digest-only classic dump (image_ref.json.age).
	pass := "drill-dump-secret"
	if err := f.d.SetSetting("encryption_passphrase", pass); err != nil {
		t.Fatal(err)
	}
	f.raw("d2", "pg", "database.sql.gz.age", seal(t, pass, gz(t, dump)))
	f.raw("d2", "pg", engine.DatabaseDumpMetaFile+".age", seal(t, pass, meta))
	f.raw("d2", "pg", "config.json.age", seal(t, pass, drillInspect))
	f.raw("d2", "pg", engine.ContainerImageRefFile+".age", seal(t, pass, ref))
	lEnc, err := f.r.ListForDrill(ctx, f.point("d2", "full", 0, ""), "pg", "container")
	if err != nil || lEnc.Dump == nil {
		t.Fatalf("encrypted digest-only listing = %+v, %v", lEnc, err)
	}
	if len(lEnc.Dump.Image.RepoDigests) != 1 || lEnc.Dump.Image.RepoDigests[0] != pgDigest {
		t.Fatalf("encrypted digest-only dump image = %+v", lEnc.Dump.Image)
	}

	// 3. Corrupt image_ref.json fails drill dump listing cleanly.
	f.raw("d3", "pg", "database.sql.gz", gz(t, dump))
	f.raw("d3", "pg", engine.DatabaseDumpMetaFile, meta)
	f.raw("d3", "pg", "config.json", drillInspect)
	f.raw("d3", "pg", engine.ContainerImageRefFile, []byte(`{corrupt`))
	if _, err := f.r.ListForDrill(ctx, f.point("d3", "full", 0, ""), "pg", "container"); err == nil {
		t.Fatal("corrupt image_ref.json should fail drill dump listing")
	}

	// 4. Present-but-empty 0-byte image_ref.json fails drill dump listing cleanly (#665).
	f.raw("d4", "pg", "database.sql.gz", gz(t, dump))
	f.raw("d4", "pg", engine.DatabaseDumpMetaFile, meta)
	f.raw("d4", "pg", "config.json", drillInspect)
	f.raw("d4", "pg", engine.ContainerImageRefFile, []byte{})
	if _, err := f.r.ListForDrill(ctx, f.point("d4", "full", 0, ""), "pg", "container"); err == nil {
		t.Fatal("0-byte image_ref.json should fail drill dump listing")
	}
}

type fakeDockerDigestDrill struct {
	t        *testing.T
	drilling atomic.Bool
	mu       sync.Mutex
	digest   string
	drillReq []string
}

func (f *fakeDockerDigestDrill) setDigest(d string) {
	f.mu.Lock()
	f.digest = d
	f.mu.Unlock()
}

func (f *fakeDockerDigestDrill) serve(name, source string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		curDigest := f.digest
		if f.drilling.Load() {
			f.drillReq = append(f.drillReq, r.Method+" "+r.URL.Path)
			f.t.Errorf("isolated digest-only drill contacted Docker: %s %s", r.Method, r.URL.Path)
		}
		f.mu.Unlock()
		w.Header().Set("Api-Version", "1.47")
		w.Header().Set("Content-Type", "application/json")
		if f.drilling.Load() {
			http.Error(w, "refused during drill", http.StatusForbidden)
			return
		}
		imgID := "sha256:" + strings.Repeat("a", 64)
		inspect := map[string]any{
			"Id":     name + "-id",
			"Name":   "/" + name,
			"Image":  imgID,
			"Config": map[string]any{"Image": "fake/app:latest", "Labels": map[string]string{}},
			"HostConfig": map[string]any{
				"Binds": []string{source + ":/config"},
			},
			"Mounts": []map[string]any{{"Type": "bind", "Source": source, "Destination": "/config", "RW": true}},
			"State":  map[string]any{"Running": true, "Status": "running"},
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			_, _ = w.Write([]byte("OK"))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": name + "-id", "Names": []string{"/" + name}, "State": "running", "Image": "fake/app:latest"}})
		case strings.HasSuffix(r.URL.Path, "/containers/"+name+"/json"), strings.HasSuffix(r.URL.Path, "/containers/"+name+"-id/json"):
			_ = json.NewEncoder(w).Encode(inspect)
		case strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":          imgID,
				"RepoTags":    []string{"fake/app:latest"},
				"RepoDigests": []string{curDigest},
			})
		case strings.HasSuffix(r.URL.Path, "/images/get"):
			f.t.Errorf("digest-only backup should not call ImageSave (/images/get)")
			w.Header().Set("Content-Type", "application/x-tar")
			_, _ = w.Write(make([]byte, 1024))
		default:
			http.NotFound(w, r)
		}
	})
}

func runDigestOnlySQLiteContainerJob(t *testing.T, fake *fakeDockerDigestDrill, source, chain, encryption string, between func()) (db.JobRun, *db.DB, string) {
	t.Helper()
	srv := httptest.NewServer(fake.serve("plex", source))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_API_VERSION", "")

	r, d := newTestRunner(t)
	r.serverKey = make([]byte, 32)
	if encryption == "age" {
		if err := d.SetSetting("encryption_passphrase", "drill-age-pass"); err != nil {
			t.Fatal(err)
		}
	}
	storageRoot := t.TempDir()
	cfg, _ := json.Marshal(map[string]string{"path": storageRoot})
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "ct-dig-" + nextUniqueRunner(t), Type: "local", Config: string(cfg)})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{
		Name:                     "ct-dig-" + nextUniqueRunner(t),
		StorageDestID:            destID,
		BackupTypeChain:          chain,
		Enabled:                  true,
		Compression:              "none",
		Encryption:               encryption,
		ContainerMode:            "one_by_one",
		ContainerImageDigestOnly: true,
		VerifyBackup:             true,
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

func TestSQLiteRestoreDrillOfClassicDigestOnlyContainer(t *testing.T) {
	const (
		d1 = "docker.io/fake/app@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		d2 = "docker.io/fake/app@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)

	t.Run("single_point_offline", func(t *testing.T) {
		src := t.TempDir()
		writeSQLiteDB791(t, filepath.Join(src, "library.db"))
		fake := &fakeDockerDigestDrill{t: t, digest: d1}
		backup, d, storageRoot := runDigestOnlySQLiteContainerJob(t, fake, src, "full", "none", nil)
		before := snapshotTree(t, src)

		rp, err := d.GetLastRestorePoint(backup.JobID)
		if err != nil {
			t.Fatal(err)
		}
		// Prove no image.tar exists and image_ref.json does exist.
		itemDir := filepath.Join(storageRoot, rp.StoragePath, "plex")
		if _, err := os.Stat(filepath.Join(itemDir, "image.tar")); !os.IsNotExist(err) {
			t.Fatalf("unexpected image.tar in digest-only backup")
		}
		if _, err := os.Stat(filepath.Join(itemDir, engine.ContainerImageRefFile)); err != nil {
			t.Fatalf("missing image_ref.json: %v", err)
		}

		fake.drilling.Store(true)
		run, staged := drillRunStaged(t, d, backup)
		if run.Status != db.DrillStatusPassed || len(run.Items) != 1 {
			t.Fatalf("single digest-only drill = %+v", run)
		}
		if len(staged) != 1 || !strings.HasSuffix(staged[0], "library.db") {
			t.Fatalf("staged = %v", staged)
		}
		if after := snapshotTree(t, src); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Fatal("container appdata mutated during drill")
		}
	})

	t.Run("chained_incremental_and_encrypted_offline", func(t *testing.T) {
		for _, enc := range []string{"none", "age"} {
			t.Run("enc="+enc, func(t *testing.T) {
				src := t.TempDir()
				writeSQLiteDB791(t, filepath.Join(src, "library.db"))
				fake := &fakeDockerDigestDrill{t: t, digest: d1}
				backup, d, _ := runDigestOnlySQLiteContainerJob(t, fake, src, "incremental", enc, func() {
					fake.setDigest(d2)
					writeSQLiteDB791(t, filepath.Join(src, "plugins.db"))
				})
				rp, err := d.GetLastRestorePoint(backup.JobID)
				if err != nil || rp.BackupType == "full" {
					t.Fatalf("latest point = %+v, %v; want incremental", rp, err)
				}
				fake.drilling.Store(true)
				run, staged := drillRunStaged(t, d, backup)
				if run.Status != db.DrillStatusPassed || len(run.Items) != 1 || !strings.Contains(run.Items[0].ProbeDetail, "2 of 2 SQLite databases passed") {
					t.Fatalf("chained digest-only drill (%s) = %+v", enc, run)
				}
				if len(staged) != 2 {
					t.Fatalf("staged = %v, want 2 databases", staged)
				}
			})
		}
	})

	t.Run("missing_and_corrupt_image_ref_fail_drill", func(t *testing.T) {
		// Missing image_ref.json fails drill.
		src := t.TempDir()
		writeSQLiteDB791(t, filepath.Join(src, "library.db"))
		fake := &fakeDockerDigestDrill{t: t, digest: d1}
		backup, d, storageRoot := runDigestOnlySQLiteContainerJob(t, fake, src, "full", "none", nil)
		rp, err := d.GetLastRestorePoint(backup.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(storageRoot, rp.StoragePath, "plex", engine.ContainerImageRefFile)); err != nil {
			t.Fatal(err)
		}
		fake.drilling.Store(true)
		run, _ := drillRunStaged(t, d, backup)
		if run.Status != db.DrillStatusFailed {
			t.Fatalf("drill with missing image_ref.json = %+v, want failed", run)
		}

		// Corrupt image_ref.json (with matching checksum so corruption reaches engine validation) fails drill.
		src2 := t.TempDir()
		writeSQLiteDB791(t, filepath.Join(src2, "library.db"))
		fake2 := &fakeDockerDigestDrill{t: t, digest: d1}
		backup2, d2db, storageRoot2 := runDigestOnlySQLiteContainerJob(t, fake2, src2, "full", "none", nil)
		rp2, err := d2db.GetLastRestorePoint(backup2.JobID)
		if err != nil {
			t.Fatal(err)
		}
		corrupt := []byte(`{"version":1,"disposition":"digest","image":"fake/app:latest","digest":"not-a-digest"}`)
		if err := os.WriteFile(filepath.Join(storageRoot2, rp2.StoragePath, "plex", engine.ContainerImageRefFile), corrupt, 0o600); err != nil {
			t.Fatal(err)
		}
		var meta map[string]any
		if err := json.Unmarshal([]byte(rp2.Metadata), &meta); err != nil {
			t.Fatal(err)
		}
		meta["checksums"].(map[string]any)["plex"].(map[string]any)[engine.ContainerImageRefFile] = testSHA256Hex(corrupt)
		updated, _ := json.Marshal(meta)
		if _, err := d2db.Exec(`UPDATE restore_points SET metadata = ? WHERE id = ?`, string(updated), rp2.ID); err != nil {
			t.Fatal(err)
		}
		fake2.drilling.Store(true)
		run2, _ := drillRunStaged(t, d2db, backup2)
		if run2.Status != db.DrillStatusFailed {
			t.Fatalf("drill with corrupt image_ref.json = %+v, want failed", run2)
		}
	})

	t.Run("missing_image_ref_without_verify_backup_fails_drill", func(t *testing.T) {
		src := t.TempDir()
		writeSQLiteDB791(t, filepath.Join(src, "library.db"))
		fake := &fakeDockerDigestDrill{t: t, digest: d1}
		srv := httptest.NewServer(fake.serve("plex", src))
		t.Cleanup(srv.Close)
		t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
		t.Setenv("DOCKER_TLS_VERIFY", "")
		t.Setenv("DOCKER_CERT_PATH", "")
		t.Setenv("DOCKER_API_VERSION", "")

		r, d := newTestRunner(t)
		r.serverKey = make([]byte, 32)
		storageRoot := t.TempDir()
		cfg, _ := json.Marshal(map[string]string{"path": storageRoot})
		destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "ct-dig-noverify-" + nextUniqueRunner(t), Type: "local", Config: string(cfg)})
		if err != nil {
			t.Fatal(err)
		}
		jobID, err := d.CreateJob(db.Job{
			Name:                     "ct-dig-noverify-" + nextUniqueRunner(t),
			StorageDestID:            destID,
			BackupTypeChain:          "full",
			Enabled:                  true,
			Compression:              "none",
			Encryption:               "none",
			ContainerMode:            "one_by_one",
			ContainerImageDigestOnly: true,
			VerifyBackup:             false,
		})
		if err != nil {
			t.Fatal(err)
		}
		settings, _ := json.Marshal(map[string]any{"no_stop": true, "appdata_only": false, engine.SettingSQLiteOnlineBackup: true})
		if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: "plex", ItemID: "plex", Settings: string(settings)}); err != nil {
			t.Fatal(err)
		}
		r.RunJob(jobID)
		rp, err := d.GetLastRestorePoint(jobID)
		if err != nil {
			t.Fatal(err)
		}
		if len(parseItemChecksums(rp.Metadata, "plex")) != 0 {
			t.Fatalf("expected no checksums when verify_backup=false, got metadata=%s", rp.Metadata)
		}
		if err := os.Remove(filepath.Join(storageRoot, rp.StoragePath, "plex", engine.ContainerImageRefFile)); err != nil {
			t.Fatal(err)
		}
		fake.drilling.Store(true)
		err = r.ExtractForDrill(t.Context(), rp, "plex", "container", []string{"/config/library.db"}, t.TempDir(), t.TempDir())
		if err == nil || !strings.Contains(err.Error(), engine.ContainerImageRefFile) {
			t.Fatalf("ExtractForDrill(verify_backup=false, missing image_ref.json) err = %v, want missing image_ref.json error", err)
		}
	})
}
