package runner

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
	"github.com/tinkerologie/vault/internal/pbsdest"
)

// pbsFixture is a Job with folder items on a PBS Destination (#1119).
type pbsFixture struct {
	t      *testing.T
	r      *Runner
	d      *db.DB
	srv    *pbstest.Server
	client *pbs.Client
	dest   db.StorageDestination
	jobID  int64
	base   string // holds the source folders
	stage  string // holds the staging folders
}

func newPBSFixture(t *testing.T, srv *pbstest.Server, items ...string) *pbsFixture {
	t.Helper()
	r, d, _ := setupTestRunner(t)
	f := &pbsFixture{t: t, r: r, d: d, srv: srv, base: t.TempDir(), stage: t.TempDir()}
	// A Docker on the test machine does not have the containers of the test.
	r.containerLister = func() ([]engine.BackupItem, error) { return nil, errors.New("no Docker in this test") }
	if err := d.SetSetting("staging_dir_override", f.stage); err != nil {
		t.Fatal(err)
	}
	record := pbsRecord(srv)
	id := f.id(d.CreateStorageDestination(record))
	f.jobID = f.id(d.CreateJob(db.Job{Name: "My documents", Enabled: true, StorageDestID: id, BackupTypeChain: "incremental", VerifyBackup: true, Compression: "zstd"}))
	for _, name := range items {
		f.addItem(name)
	}
	var err error
	if f.dest, err = d.GetStorageDestination(id); err != nil {
		t.Fatal(err)
	}
	server, err := pbsdest.Open(record.Config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	f.client = server.Client
	t.Cleanup(func() { // a real server keeps them
		id, _ := d.GetSetting(db.PBSServerIDSetting, "")
		list, _ := f.client.ListSnapshots(context.Background(), pbs.Group{})
		for _, s := range list {
			if id != "" && strings.HasPrefix(s.Ref.ID, id+"-job-") {
				_ = f.client.Forget(context.Background(), s.Ref)
			}
		}
	})
	return f
}

func pbsRecord(srv *pbstest.Server) db.StorageDestination {
	cfg, _ := json.Marshal(pbsdest.PBSConfig{
		Host: srv.Host, Port: srv.Port, Datastore: srv.Datastore,
		TokenID: srv.TokenID, TokenSecret: srv.TokenSecret, Fingerprint: srv.Fingerprint,
	})
	return db.StorageDestination{Name: "Backup Server", Type: "pbs", Config: string(cfg)}
}

func (f *pbsFixture) id(id int64, err error) int64 {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *pbsFixture) source(name string) string { return filepath.Join(f.base, name) }

func (f *pbsFixture) addItem(name string) {
	f.t.Helper()
	settings, _ := json.Marshal(map[string]string{"path": f.source(name)})
	f.id(f.d.AddJobItem(db.JobItem{JobID: f.jobID, ItemType: "folder", ItemName: name, Settings: string(settings)}))
	f.write(name+"/first.txt", "the first file of "+name)
}

func (f *pbsFixture) write(name, content string) {
	f.t.Helper()
	p := filepath.Join(f.base, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// run makes a scheduled Backup Run and returns it.
func (f *pbsFixture) run() db.JobRun {
	f.t.Helper()
	f.r.RunJob(f.jobID)
	runs, err := f.d.GetJobRuns(f.jobID, 1)
	if err != nil || len(runs) != 1 {
		f.t.Fatalf("runs = %v, %v", runs, err)
	}
	return runs[0]
}

func (f *pbsFixture) points() []db.RestorePoint {
	f.t.Helper()
	points, err := f.d.ListRestorePoints(f.jobID)
	if err != nil {
		f.t.Fatal(err)
	}
	return points
}

// group returns the snapshots of the Job, and its group.
func (f *pbsFixture) group() ([]pbs.SnapshotInfo, pbs.Group) {
	f.t.Helper()
	id, err := f.d.GetSetting(db.PBSServerIDSetting, "")
	if err != nil {
		f.t.Fatal(err)
	}
	group := pbs.Group{Type: "host", ID: fmt.Sprintf("%s-job-%d", id, f.jobID)}
	if id == "" {
		return nil, group
	}
	list, err := f.client.ListSnapshots(f.t.Context(), group)
	if err != nil {
		f.t.Fatal(err)
	}
	return list, group
}

func (f *pbsFixture) runLog(runID int64) string {
	f.t.Helper()
	lines, err := f.d.ListRunLogEntries(f.t.Context(), runID, 0, 1000)
	if err != nil {
		f.t.Fatal(err)
	}
	var out strings.Builder
	for _, l := range lines {
		fmt.Fprintln(&out, l.Level, l.Message)
	}
	return out.String()
}

// tree describes a folder: type, mode, time in seconds and content of each entry.
func tree(t *testing.T, dir string) string {
	t.Helper()
	var out strings.Builder
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		fmt.Fprintf(&out, "%s %v", rel, info.Mode())
		switch {
		case info.Mode().IsRegular():
			raw, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			fmt.Fprintf(&out, " %d %q", info.ModTime().Round(time.Second).Unix(), raw)
		case info.Mode().Type() == fs.ModeSymlink:
			target, _ := os.Readlink(p)
			fmt.Fprintf(&out, " -> %s", target)
		}
		fmt.Fprintln(&out)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func pbsServer(t *testing.T) *pbstest.Server {
	addr := os.Getenv("VAULT_PBS_TEST_ADDR")
	if addr == "" {
		return pbstest.New(t)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	number, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	env := func(name string) string { return os.Getenv("VAULT_PBS_TEST_" + name) }
	return &pbstest.Server{
		Host: host, Port: number, Datastore: env("DATASTORE"), Fingerprint: env("FINGERPRINT"),
		TokenID: env("TOKEN"), TokenSecret: env("SECRET"),
	}
}

// TestPBSFolderBackupAndRestore runs against the fake, or against a real server
// when docs/agents/pbs-testing.md's variables are set.
func TestPBSFolderBackupAndRestore(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs", "Fotos & Vidéos")
	f.write("docs/a/b/deep.txt", "deep")
	f.write("docs/empty", "")
	f.write("docs/über.txt", "name")
	if err := os.Mkdir(f.source("docs/hollow"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/not/there", f.source("docs/link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f.source("docs/first.txt"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f.source("docs"), 0o711); err != nil {
		t.Fatal(err)
	}
	old := time.Unix(1500000000, 0)
	if err := os.Chtimes(f.source("docs/a/b/deep.txt"), old, old); err != nil {
		t.Fatal(err)
	}

	run := f.run()
	if run.Status != "completed" || run.BackupType != "full" || run.ItemsDone != 2 {
		t.Fatalf("run = %+v\n%s", run, f.runLog(run.ID))
	}
	list, group := f.group()
	if len(list) != 1 || list[0].Notes != "My documents" {
		t.Fatalf("snapshots = %+v, want one with the Job name", list)
	}
	points := f.points()
	if len(points) != 1 {
		t.Fatalf("%d Restore Points, want 1", len(points))
	}
	rp := points[0]
	snap, found, err := rp.PBSSnapshot()
	if err != nil || !found || snap.BackupID != group.ID || snap.BackupTime != list[0].Ref.Time || len(snap.Items) != 2 {
		t.Errorf("recorded snapshot = %+v, %t, %v; want %+v", snap, found, err, list[0].Ref)
	}
	if rp.StoragePath != "" || rp.BackupType != "full" || rp.ParentRestorePointID != 0 || rp.SizeBytes == 0 || rp.SizeBytes != run.SizeBytes {
		t.Errorf("Restore Point = %+v", rp)
	}
	if out := run.Log; strings.Contains(out, `"verified"`) {
		t.Errorf("the run claims a Verification: %s", out)
	}

	// The files are in the archive under their own names.
	opened, err := f.client.OpenSnapshot(t.Context(), list[0].Ref)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if err := walkFor(t, opened, "folder-docs", "data/a/b/deep.txt"); err != nil {
		t.Error(err)
	}
	raw, err := opened.ReadBlob(t.Context(), "vault-manifest.json", 1<<20)
	var manifest struct {
		Version int            `json:"version"`
		JobName string         `json:"job_name"`
		PBS     db.PBSSnapshot `json:"pbs"`
	}
	if err != nil || json.Unmarshal(raw, &manifest) != nil || manifest.JobName != "My documents" || fmt.Sprint(manifest.PBS) != fmt.Sprint(snap) {
		t.Errorf("vault-manifest.json = %s, %v", raw, err)
	}

	for _, name := range []string{"docs", "Fotos & Vidéos"} {
		dest := filepath.Join(t.TempDir(), "restored")
		if err := f.r.RestoreItem(rp, name, "folder", dest, ""); err != nil {
			t.Fatalf("restoring %s: %v", name, err)
		}
		if got, want := tree(t, dest), tree(t, f.source(name)); got != want {
			t.Errorf("%s restored as\n%swant\n%s", name, got, want)
		}
	}
}

func walkFor(t *testing.T, s *pbs.Snapshot, archive, want string) error {
	t.Helper()
	a, err := s.OpenArchive(t.Context(), archive)
	if err != nil {
		return err
	}
	dir := t.TempDir()
	if _, err := a.Extract(t.Context(), dir); err != nil {
		return err
	}
	_, err = os.Stat(filepath.Join(dir, want))
	return err
}

func setHostname(t *testing.T, name string) {
	t.Helper()
	previous := hostname
	hostname = func() (string, error) { return name, nil }
	t.Cleanup(func() { hostname = previous })
}

func TestPBSGroupStaysAndUnchangedDataIsNotSentAgain(t *testing.T) {
	setHostname(t, "Tower")
	srv := pbsServer(t)
	f := newPBSFixture(t, srv, "docs")
	random := make([]byte, 6<<20)
	_, _ = rand.Read(random)
	f.write("docs/large.bin", string(random))
	if run := f.run(); run.Status != "completed" {
		t.Fatalf("run = %+v\n%s", run, f.runLog(run.ID))
	}
	_, first := f.group()
	if !regexp.MustCompile(`^tower-[0-9a-f]{8}-job-1$`).MatchString(first.ID) {
		t.Errorf("group = %q", first.ID)
	}

	setHostname(t, "renamed")
	job, err := f.d.GetJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	job.Name = "Another name"
	if err := f.d.UpdateJob(job); err != nil {
		t.Fatal(err)
	}
	run := f.run() // often in the same second as the first
	if run.Status != "completed" {
		t.Fatalf("run = %+v\n%s", run, f.runLog(run.ID))
	}
	list, second := f.group()
	if second.ID != first.ID || len(list) != 2 {
		t.Errorf("group %q has %d snapshots, want 2 in %q", second.ID, len(list), first.ID)
	}
	var sent int64
	entries, err := f.d.ListRunLogEntries(t.Context(), run.ID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		var data struct {
			Sent *int64 `json:"bytes_uploaded"`
			Size int64  `json:"size_bytes"`
		}
		if json.Unmarshal([]byte(e.Data), &data) == nil && data.Sent != nil {
			if sent = *data.Sent; data.Size < 6<<20 {
				t.Errorf("logged size = %d, want all of it", data.Size)
			}
		}
	}
	if sent == 0 || sent > 64<<10 {
		t.Errorf("the second run sent %d bytes, want only the list of files", sent)
	}

	// Another server with the same hostname and Job ID.
	setHostname(t, "Tower")
	other := newPBSFixture(t, srv, "docs")
	if run := other.run(); run.Status != "completed" {
		t.Fatalf("run = %+v\n%s", run, other.runLog(run.ID))
	}
	if _, group := other.group(); group.ID == first.ID || other.jobID != f.jobID {
		t.Errorf("both servers use the group %q", group.ID)
	}
}

func TestPBSServerIDIsMadeOnce(t *testing.T) {
	r, d, _ := setupTestRunner(t)
	setHostname(t, "-Büro Server. mit einem sehr langen Namen, den niemand braucht")
	ids := make(chan string, 16)
	var wg sync.WaitGroup
	for range cap(ids) {
		wg.Go(func() {
			id, _, err := r.pbsServerID()
			if err != nil {
				t.Error(err)
			}
			ids <- id
		})
	}
	wg.Wait()
	first := <-ids
	for range cap(ids) - 1 {
		if id := <-ids; id != first {
			t.Errorf("IDs %q and %q", first, id)
		}
	}
	if !regexp.MustCompile(`^b_ro_server\._mit_einem_sehr_lan-[0-9a-f]{8}$`).MatchString(first) {
		t.Errorf("ID = %q", first)
	}
	if stored, _ := d.GetSetting(db.PBSServerIDSetting, ""); stored != first {
		t.Errorf("stored %q, want %q", stored, first)
	}

	r, _, _ = setupTestRunner(t)
	hostname = func() (string, error) { return "", errors.New("unknown") }
	if id, name, err := r.pbsServerID(); err != nil || name != "" || !strings.HasPrefix(id, "vault-") {
		t.Errorf("without a hostname: %q, %q, %v", id, name, err)
	}
}

func TestPBSArchiveNames(t *testing.T) {
	long := strings.Repeat("a", 80)
	names := map[string]bool{}
	for _, tc := range []struct{ itemType, item, want string }{
		{"folder", "docs", "folder-docs"},
		{"container", "docs", "container-docs"},
		{"folder", "my docs", "folder-my_docs-"},
		{"folder", "my/docs", "folder-my_docs-"},
		{"folder", "my_docs", "folder-my_docs"},
		{"folder", "..", "folder-.."},
		{"folder", long, "folder-" + long[:64] + "-"},
		{"folder", long + "b", "folder-" + long[:64] + "-"},
	} {
		got := pbsArchiveName(tc.itemType, tc.item)
		if !strings.HasPrefix(got, tc.want) || names[got] || got != pbsArchiveName(tc.itemType, tc.item) {
			t.Errorf("%s %q: archive %q, want a unique %q", tc.itemType, tc.item, got, tc.want)
		}
		names[got] = true
	}
}

func TestPBSBackupTimeIsAlwaysLater(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	clock := time.Now().Truncate(time.Second)
	previous := pbsNow
	pbsNow = func() time.Time { return clock }
	t.Cleanup(func() { pbsNow = previous })
	first := clock.Unix()
	for i, step := range []struct {
		back time.Duration
		want int64
		log  string
	}{
		{0, first, ""}, {0, first + 1, ""}, {time.Hour, first + 2, "is from the future"},
	} {
		clock = clock.Add(-step.back)
		run := f.run()
		list, _ := f.group()
		newest := slices.MaxFunc(list, func(a, b pbs.SnapshotInfo) int { return cmp.Compare(a.Ref.Time, b.Ref.Time) })
		if run.Status != "completed" || len(list) != i+1 || newest.Ref.Time != step.want {
			t.Errorf("run %d: %s, %d snapshots, the newest at %d, want %d", i+1, run.Status, len(list), newest.Ref.Time, step.want)
		}
		if text := f.runLog(run.ID); strings.Contains(text, "is from the future") != (step.log != "") || strings.Contains(text, "newer snapshot of this Job than Vault knows") {
			t.Errorf("run %d logged:\n%s", i+1, text)
		}
	}

	// The database is older than the snapshots: restored, or a copy.
	points := f.points()
	if err := f.d.DeleteRestorePoint(points[0].ID); err != nil {
		t.Fatal(err)
	}
	if points[0].ID < points[1].ID {
		t.Fatal("the points are not listed newest first")
	}
	if text := f.runLog(f.run().ID); !strings.Contains(text, "newer snapshot of this Job than Vault knows") {
		t.Errorf("no warning about the unknown snapshot:\n%s", text)
	}
}

// failOn makes the server refuse some calls of a backup session.
func failOn(srv *pbstest.Server, call, name string) {
	srv.SetHook(func(w http.ResponseWriter, r *http.Request) bool {
		q := r.URL.Query()
		if r.URL.Path != call || r.Method != http.MethodPost || !strings.HasPrefix(q.Get("archive-name")+q.Get("file-name"), name) {
			return false
		}
		http.Error(w, "disk is broken", http.StatusBadRequest)
		return true
	})
}

func TestPBSKeepsWhatWasDelivered(t *testing.T) {
	srv := pbstest.New(t)
	f := newPBSFixture(t, srv, "good", "refused")
	failOn(srv, "/dynamic_index", "folder-refused.")
	run := f.run()
	if run.Status != "partial" || run.ItemsDone != 1 || run.ItemsFailed != 1 || !strings.Contains(run.Log, "disk is broken") {
		t.Errorf("run = %+v\n%s", run, f.runLog(run.ID))
	}
	list, _ := f.group()
	points := f.points()
	if len(list) != 1 || len(points) != 1 {
		t.Fatalf("%d snapshots and %d Restore Points, want one of each", len(list), len(points))
	}
	snap, _, err := points[0].PBSSnapshot()
	if err != nil || len(snap.Items) != 1 || snap.Items[0].Name != "good" {
		t.Errorf("recorded items = %+v, %v", snap.Items, err)
	}
	if err := f.r.RestoreItem(points[0], "good", "folder", filepath.Join(t.TempDir(), "x"), ""); err != nil {
		t.Error(err)
	}
	if err := f.r.RestoreItem(points[0], "refused", "folder", filepath.Join(t.TempDir(), "x"), ""); err == nil || !strings.Contains(err.Error(), `does not hold "refused"`) {
		t.Errorf("restoring an item that was not delivered: %v", err)
	}
}

// Each way to log in and to check the certificate backs up and restores, also
// when a ticket ends during the run (#1130).
func TestPBSLoginAndCertificateOptions(t *testing.T) {
	srv := pbsServer(t)
	user, password := os.Getenv("VAULT_PBS_TEST_USER"), os.Getenv("VAULT_PBS_TEST_PASSWORD")
	if os.Getenv("VAULT_PBS_TEST_ADDR") == "" {
		user, password = "vault@pbs", "pass word"
		srv.AddUser(user, password, pbstest.PowerUser, false)
	} else if user == "" {
		t.Skip("VAULT_PBS_TEST_USER is not set")
	}
	conn, err := tls.Dial("tcp", net.JoinHostPort(srv.Host, strconv.Itoa(srv.Port)), &tls.Config{InsecureSkipVerify: true}) // #nosec G402 -- a test server
	if err != nil {
		t.Fatal(err)
	}
	certs := conn.ConnectionState().PeerCertificates
	_ = conn.Close()
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certs[len(certs)-1].Raw}))
	life := pbs.TicketLifetime
	t.Cleanup(func() { pbs.TicketLifetime = life })

	for name, tc := range map[string]struct {
		change func(*pbsdest.PBSConfig)
		life   time.Duration
	}{
		"password":            {func(c *pbsdest.PBSConfig) { c.Fingerprint = srv.Fingerprint }, life},
		"tickets end at once": {func(c *pbsdest.PBSConfig) { c.Fingerprint = srv.Fingerprint }, time.Millisecond},
		"CA":                  {func(c *pbsdest.PBSConfig) { c.CACert = ca }, life},
		"no check":            {func(c *pbsdest.PBSConfig) { c.InsecureSkipVerify = true }, life},
		"limit":               {func(c *pbsdest.PBSConfig) { c.Fingerprint, c.BandwidthLimitMbps = srv.Fingerprint, 1 }, life},
	} {
		t.Run(name, func(t *testing.T) {
			pbs.TicketLifetime = tc.life
			f := newPBSFixture(t, srv, "docs")
			cfg := pbsdest.PBSConfig{Host: srv.Host, Port: srv.Port, Datastore: srv.Datastore, Username: user, Password: password}
			tc.change(&cfg)
			raw, _ := json.Marshal(cfg)
			f.dest.Config = string(raw)
			if err := f.d.UpdateStorageDestination(f.dest); err != nil {
				t.Fatal(err)
			}
			server, err := pbsdest.Open(string(raw))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = server.Close() })
			f.client = server.Client // the token cannot delete what its user made
			run := f.run()
			log := f.runLog(run.ID)
			if run.Status != "completed" {
				t.Fatalf("run = %+v\n%s", run, log)
			}
			if warned := strings.Contains(log, "does not check the certificate"); warned != cfg.InsecureSkipVerify {
				t.Errorf("warned about the check: %v\n%s", warned, log)
			}
			if strings.Contains(log+run.Log, password) {
				t.Error("the password is in the log")
			}
			target := filepath.Join(t.TempDir(), "x")
			if err := f.r.RestoreItem(f.points()[0], "docs", "folder", target, ""); err != nil {
				t.Fatal(err)
			}
			if got, want := tree(t, target), tree(t, f.source("docs")); got != want {
				t.Errorf("restored\n%s\nwant\n%s", got, want)
			}
		})
	}
}

func TestPBSRunWithoutAStoredSnapshot(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(*pbsFixture)
		want    string
	}{
		"nothing captured":  {func(f *pbsFixture) { _ = os.RemoveAll(f.source("docs")) }, "docs"},
		"nothing delivered": {func(f *pbsFixture) { failOn(f.srv, "/dynamic_index", "") }, "disk is broken"},
		"not committed":     {func(f *pbsFixture) { failOn(f.srv, "/finish", "") }, "was not completed"},
		"no description":    {func(f *pbsFixture) { failOn(f.srv, "/blob", pbsManifestBlob) }, "was not completed"},
		"another owner": {func(f *pbsFixture) {
			f.run()
			f.srv.AddToken("vault@pbs!new", "s", pbstest.PowerUser)
			cfg, _ := json.Marshal(pbsdest.PBSConfig{Host: f.srv.Host, Port: f.srv.Port, Datastore: f.srv.Datastore, TokenID: "vault@pbs!new", TokenSecret: "s", Fingerprint: f.srv.Fingerprint})
			f.dest.Config = string(cfg)
			if err := f.d.UpdateStorageDestination(f.dest); err != nil {
				f.t.Fatal(err)
			}
		}, "belongs to another login"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPBSFixture(t, pbstest.New(t), "docs")
			tc.prepare(f)
			before, _ := f.group()
			points := len(f.points())
			run := f.run()
			if run.Status != "failed" || run.ItemsDone != 0 || run.ItemsFailed != 1 || run.SizeBytes != 0 || !strings.Contains(run.Log+f.runLog(run.ID), tc.want) {
				t.Errorf("run = %+v\n%s", run, f.runLog(run.ID))
			}
			if len(run.Destinations) != 1 || run.Destinations[0].Status != "failed" || run.Destinations[0].RestorePointID != 0 {
				t.Errorf("outcome = %+v", run.Destinations)
			}
			f.srv.SetHook(nil)
			if after, _ := f.group(); len(after) != len(before) || len(f.points()) != points {
				t.Errorf("%d new snapshots and %d new Restore Points", len(after)-len(before), len(f.points())-points)
			}
			if n := f.srv.Sessions(); n != 0 {
				t.Errorf("%d sessions are still open", n)
			}
		})
	}
}

func TestPBSRestoreOfAMissingSnapshot(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	if run := f.run(); run.Status != "completed" {
		t.Fatalf("run = %+v\n%s", run, f.runLog(run.ID))
	}
	rp := f.points()[0]
	job, err := f.d.GetJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	preflight := func(item string) map[string]PreflightCheck {
		checks := map[string]PreflightCheck{}
		for _, c := range f.r.PreflightRestore(t.Context(), job, rp, PreflightRestoreOptions{Items: []string{item}, ItemTypes: map[string]string{item: "folder"}, Destination: t.TempDir()}).Checks {
			checks[c.ID] = c
		}
		return checks
	}
	if got := preflight("docs"); got["reachable"].Status != "ok" || got["present"].Status != "ok" || got["decryptable"].Status != "skip" || got["space"].Status != "ok" {
		t.Errorf("checks = %+v", got)
	}
	if got := preflight("other"); got["present"].Status != "fail" {
		t.Errorf("checks for an item that is not there = %+v", got)
	}

	list, _ := f.group()
	if err := f.client.Forget(t.Context(), list[0].Ref); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "restored")
	err = f.r.RestoreItem(rp, "docs", "folder", dest, "")
	if err == nil || !strings.Contains(err.Error(), "no longer exists on Proxmox Backup Server") {
		t.Errorf("error = %v", err)
	}
	if _, err := os.Stat(dest); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the restore touched the target: %v", err)
	}
	if got := preflight("docs"); got["reachable"].Status != "ok" || got["present"].Status != "fail" || !strings.Contains(got["present"].Detail, "no longer exists") {
		t.Errorf("checks = %+v", got)
	}

	rp.Metadata = `{"pbs":{"version":9}}`
	if err := f.r.RestoreItem(rp, "docs", "folder", dest, ""); err == nil || !strings.Contains(err.Error(), "update Vault") {
		t.Errorf("error for a newer record = %v", err)
	}
	rp.Metadata = `{}`
	if got := preflight("docs"); got["present"].Status != "fail" || !strings.Contains(got["present"].Detail, "does not name a snapshot") {
		t.Errorf("checks without a record = %+v", got)
	}
}

// A snapshot can come from anywhere, so staging refuses what Vault never writes.
func TestPBSStagingRefusesOddArchives(t *testing.T) {
	folder := func(name string) pbs.Entry { return pbs.Entry{Path: name, Mode: fs.ModeDir | 0o755} }
	file := func(name string) pbs.Entry { return pbs.Entry{Path: name, Mode: 0o644, Linked: true} }
	link := func(name, target string) pbs.Entry { return pbs.Entry{Path: name, HardLink: true, LinkTarget: target} }
	for name, tc := range map[string]struct {
		entries []pbs.Entry
		want    string
	}{
		"same staged file twice": {[]pbs.Entry{folder("data"), file("data/a"), file("data.tar")}, "two entries"},
		"link at the top":        {[]pbs.Entry{file("a"), link("b", "a")}, "unexpected"},
		"symlink at the top":     {[]pbs.Entry{{Path: "a", Mode: fs.ModeSymlink | 0o777, LinkTarget: "/etc/passwd"}}, "unexpected"},
		"more than was recorded": {[]pbs.Entry{{Path: "a", Mode: 0o644, Size: 700_000}, {Path: "b", Mode: 0o644, Size: 700_000}}, "more data than"},
		"more in a folder":       {[]pbs.Entry{folder("data"), {Path: "data/a", Mode: 0o644, Size: 1 << 21}}, "more data than"},
		"link in a folder":       {[]pbs.Entry{folder("data"), file("data/a"), link("data/b", "data/a")}, "unexpected hard link"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPBSFixture(t, pbstest.New(t))
			ref := pbs.Ref{Group: pbs.Group{Type: "host", ID: "odd"}, Time: 1_700_000_000}
			b, err := f.client.StartBackup(t.Context(), ref)
			if err != nil {
				t.Fatal(err)
			}
			_, err = b.AddArchive(t.Context(), "folder-odd", func(_ context.Context, w *pbs.TreeWriter) error {
				for _, e := range append([]pbs.Entry{folder(".")}, tc.entries...) {
					if err := w.Add(e, bytes.NewReader(make([]byte, e.Size))); err != nil {
						return err
					}
				}
				return nil
			})
			if err == nil {
				err = b.Commit(t.Context())
			}
			if err != nil {
				t.Fatal(err)
			}
			snap, err := f.client.OpenSnapshot(t.Context(), ref)
			if err != nil {
				t.Fatal(err)
			}
			defer snap.Close()
			archive, err := snap.OpenArchive(t.Context(), "folder-odd")
			if err != nil {
				t.Fatal(err)
			}
			if err := stageArchive(t.Context(), archive, t.TempDir(), nil, 1<<20, func(int64) {}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

// Vault does not delete on PBS, also not after the Job moved to another
// Destination (#1119).
func TestPBSRestorePointsStayWhenTheJobMovesAway(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t), "docs")
	f.run()
	f.moveToLocal()
	f.keep(1)
	f.run()
	run := f.run()
	if text := f.runLog(run.ID); run.Status != "completed" || !strings.Contains(text, `info Vault does not delete backups on "Backup Server"`) || strings.Contains(text, "warn ") {
		t.Errorf("run = %+v\n%s", run, text)
	}
	if list, _ := f.group(); len(list) != 1 || len(f.points()) != 2 {
		t.Errorf("%d snapshots and %d Restore Points, want 1 and 2", len(list), len(f.points()))
	}
}

// The connection drops while PBS commits (#1093). The snapshot may exist, so
// Vault looks for it.
func TestPBSUnclearCommit(t *testing.T) {
	wait := pbsUnclearWait
	pbsUnclearWait = 2 * time.Second
	t.Cleanup(func() { pbsUnclearWait = wait })
	hook := func(f *pbsFixture, path string, do func(http.ResponseWriter)) {
		f.srv.SetHook(func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == path {
				do(w)
				return true
			}
			return false
		})
	}
	t.Run("stored", func(t *testing.T) {
		f := newPBSFixture(t, pbstest.New(t), "docs")
		f.managedByVault()
		f.keep(1)
		f.srv.LoseFinish()
		run := f.run()
		if run.Status != "completed" || len(f.points()) != 1 {
			t.Fatalf("run = %+v\n%s", run, f.runLog(run.ID))
		}
		mustContain(t, f.runLog(run.ID), "The connection was lost before", "it is complete")
		if list, _ := f.group(); len(list) != 1 || list[0].Notes != "My documents" {
			t.Errorf("snapshots = %+v", list)
		}
		f.run()
		if list, _ := f.group(); len(list) != 1 || len(f.points()) != 1 {
			t.Errorf("%d snapshots and %d Restore Points after retention", len(list), len(f.points()))
		}
	})
	t.Run("not stored", func(t *testing.T) {
		f := newPBSFixture(t, pbstest.New(t), "docs")
		hook(f, "/finish", func(http.ResponseWriter) { f.srv.DropSessions() })
		run := f.run()
		if run.Status != "failed" || len(f.points()) != 0 {
			t.Errorf("run = %+v", run)
		}
		mustContain(t, f.runLog(run.ID), "nothing of this run is stored")
	})
	t.Run("unknown", func(t *testing.T) {
		f := newPBSFixture(t, pbstest.New(t), "docs")
		f.srv.LoseFinish()
		hook(f, "/api2/json/reader", func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) })
		run := f.run()
		if run.Status != "failed" || len(f.points()) != 0 {
			t.Errorf("run = %+v", run)
		}
		text := f.runLog(run.ID)
		mustContain(t, text, "not known whether the snapshot exists", "import it on the Storage page")
		if strings.Contains(text, "nothing of this run is stored") {
			t.Errorf("a claim that Vault cannot make:\n%s", text)
		}
	})
}

// The Restore Point is there before Vault writes the notes, which can take long.
func TestPBSRestorePointComesBeforeTheNotes(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t), "docs")
	points := -1
	f.srv.SetHook(func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/notes") {
			points = len(f.points())
		}
		return false
	})
	f.run()
	if points != 1 {
		t.Errorf("%d Restore Points when the notes were written", points)
	}
}

// Two Destinations that were changed to be the same place after the Job was
// saved: the second one fails with the reason, and the first one works.
func TestPBSTwiceInOneGroup(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t), "docs")
	second := f.dest
	second.Name = "The same again"
	second.ID = f.id(f.d.CreateStorageDestination(second))
	if err := f.d.SetJobDestinations(t.Context(), f.jobID, []db.JobDestination{{StorageDestID: second.ID, InheritRetention: true}}); err != nil {
		t.Fatal(err)
	}
	run := f.run()
	if run.Status != "partial" || outcome(run, f.dest).Status != "completed" {
		t.Errorf("run = %+v\n%s", run, f.runLog(run.ID))
	}
	mustContain(t, outcome(run, second).Error, "same datastore and namespace")
}

// Somebody who can write to the datastore put a larger archive in the place of
// an unencrypted one: nothing of it reaches the disk (#1093).
func TestPBSStagingComparesTheSize(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t), "docs")
	f.run()
	rp := f.points()[0]
	snap, _, err := rp.PBSSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	rp.Metadata = strings.ReplaceAll(rp.Metadata, fmt.Sprintf(`"size":%d`, snap.Items[0].Size), fmt.Sprintf(`"size":%d`, snap.Items[0].Size-1))
	dir := t.TempDir()
	err = f.r.stagePBSItem(t.Context(), f.dest, rp, "docs", dir, 0, 100, restoreProgressReporter{ItemType: "folder"}, nil)
	if err == nil || !strings.Contains(err.Error(), "not the one that Vault recorded") {
		t.Errorf("error = %v", err)
	}
	if list, _ := os.ReadDir(dir); len(list) != 0 {
		t.Errorf("staged %v", list)
	}
}
