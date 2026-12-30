package runner

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
	"github.com/tinkerologie/vault/internal/pbsdest"
	"github.com/tinkerologie/vault/internal/storage"
)

// addDest attaches a local Destination to the Job, as Primary or next to the
// PBS Destination (#1127).
func (f *pbsFixture) addDest(name string, dedup, primary bool) db.StorageDestination {
	f.t.Helper()
	cfg, _ := json.Marshal(map[string]string{"path": f.t.TempDir()})
	id := f.id(f.d.CreateStorageDestination(db.StorageDestination{Name: name, Type: "local", Config: string(cfg), DedupEnabled: dedup}))
	if dedup {
		f.r.serverKey = make([]byte, 32)
	}
	job := f.job()
	others := job.SecondaryDestinations
	added := id
	if primary {
		added, job.StorageDestID = job.StorageDestID, id
		if err := f.d.UpdateJob(job); err != nil {
			f.t.Fatal(err)
		}
	}
	others = append(others, db.JobDestination{StorageDestID: added, InheritRetention: true})
	if err := f.d.SetJobDestinations(f.t.Context(), f.jobID, others); err != nil {
		f.t.Fatal(err)
	}
	dest, err := f.d.GetStorageDestination(id)
	if err != nil {
		f.t.Fatal(err)
	}
	return dest
}

func (f *pbsFixture) job() db.Job {
	f.t.Helper()
	job, err := f.d.GetJob(f.jobID)
	if err != nil {
		f.t.Fatal(err)
	}
	return job
}

// completed makes a Backup Run that must succeed.
func (f *pbsFixture) completed() db.JobRun {
	f.t.Helper()
	run := f.run()
	if run.Status != "completed" {
		f.t.Fatalf("run = %+v\n%s", run, f.runLog(run.ID))
	}
	return run
}

// last returns the newest Restore Point on dest.
func (f *pbsFixture) last(dest db.StorageDestination) db.RestorePoint {
	f.t.Helper()
	rp, err := f.d.GetLastRestorePointForDest(f.jobID, dest.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return rp
}

// mixedPassphrase is the Backup Passphrase of the encrypted Jobs in these tests.
const mixedPassphrase = "only for this test"

// passphraseFor returns what a restore of rp has to be given: nothing on PBS,
// where the keyfile of the Destination opens it.
func passphraseFor(rp db.RestorePoint) string {
	if strings.Contains(rp.Metadata, `"encryption":"age"`) {
		return mixedPassphrase
	}
	return ""
}

// restores checks that a Restore Point gives back what the source folder holds.
func (f *pbsFixture) restores(rp db.RestorePoint, item string) {
	f.t.Helper()
	dest := filepath.Join(f.t.TempDir(), "restored")
	if err := f.r.RestoreItem(rp, item, "folder", dest, passphraseFor(rp)); err != nil {
		f.t.Fatalf("restoring %s from Restore Point %d (%s): %v", item, rp.ID, rp.BackupType, err)
	}
	if got, want := tree(f.t, dest), tree(f.t, f.source(item)); got != want {
		f.t.Errorf("Restore Point %d (%s) restored %s as\n%swant\n%s", rp.ID, rp.BackupType, item, got, want)
	}
}

// stored lists the files, without folders, that one step holds of an item.
func (f *pbsFixture) stored(rp db.RestorePoint, dest db.StorageDestination, item string) []string {
	f.t.Helper()
	adapter, err := deststore.Open(dest, destsupport.Browse)
	if err != nil {
		f.t.Fatal(err)
	}
	defer storage.CloseAdapter(adapter)
	idx, ok := f.r.readItemSidecar(adapter, rp, item, ".index.json", passphraseFor(rp))
	if !ok {
		f.t.Fatalf("Restore Point %d has no index of %s", rp.ID, item)
	}
	var names []string
	for _, e := range idx.Files {
		if !e.IsDir {
			names = append(names, e.Path)
		}
	}
	slices.Sort(names)
	return names
}

func age(t *testing.T, path string, by time.Duration) {
	t.Helper()
	old := time.Now().Add(-by)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

// Classic keeps its Backup Chain when PBS makes the run capture in full.
func TestPBSNextToClassicKeepsTheBackupChain(t *testing.T) {
	for _, chain := range []string{"incremental", "differential"} {
		for _, classicIsPrimary := range []bool{true, false} {
			for _, encrypted := range []bool{false, true} {
				if encrypted && classicIsPrimary != (chain == "incremental") {
					continue // the Backup Passphrase makes each case slow: one for each chain
				}
				name := chain + map[bool]string{true: "/PBS Secondary", false: "/PBS Primary"}[classicIsPrimary] + map[bool]string{true: "/encrypted", false: "/plain"}[encrypted]
				t.Run(name, func(t *testing.T) { pbsNextToClassicKeepsTheBackupChain(t, chain, classicIsPrimary, encrypted) })
			}
		}
	}
}

func pbsNextToClassicKeepsTheBackupChain(t *testing.T, chain string, classicIsPrimary, encrypted bool) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	classic := f.addDest("Local", false, classicIsPrimary)
	job := f.job()
	job.BackupTypeChain = chain
	if err := f.d.UpdateJob(job); err != nil {
		t.Fatal(err)
	}
	keyFingerprint := ""
	if encrypted {
		var file string
		file, keyFingerprint = pbstest.Keyfile(t, "scrypt", "pass")
		f.setKeyfile(file, "pass")
		f.encryptJob()
		if err := f.d.SetSetting("encryption_passphrase", mixedPassphrase); err != nil {
			t.Fatal(err)
		}
	}
	f.write("docs/sub/changed.txt", "one")
	f.write("docs/sub/deleted.txt", "gone later")
	f.write("docs/mode.txt", "same content")
	for _, name := range []string{"first.txt", "sub/changed.txt", "sub/deleted.txt", "mode.txt"} {
		age(t, f.source("docs/"+name), time.Hour)
	}
	f.completed()
	full := f.last(classic)
	if full.BackupType != "full" {
		t.Fatalf("first Restore Point = %+v", full)
	}

	f.write("docs/sub/changed.txt", "two")
	f.write("docs/copied.txt", "new, with an old time")
	age(t, f.source("docs/copied.txt"), 48*time.Hour)
	if err := os.Remove(f.source("docs/sub/deleted.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f.source("docs/mode.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := f.completed()
	second := f.last(classic)
	if second.BackupType != chain || second.ParentRestorePointID != full.ID {
		t.Errorf("second Restore Point = %s with parent %d, want %s with %d\n%s", second.BackupType, second.ParentRestorePointID, chain, full.ID, f.runLog(run.ID))
	}
	if got, want := f.stored(second, classic, "docs"), []string{"copied.txt", "mode.txt", "sub/changed.txt"}; !slices.Equal(got, want) {
		t.Errorf("the second step holds %v, want %v", got, want)
	}
	if second.SizeBytes >= full.SizeBytes+1000 || second.SizeBytes == 0 {
		t.Errorf("sizes: full %d, second %d", full.SizeBytes, second.SizeBytes)
	}
	f.restores(second, "docs")
	f.restores(f.last(f.dest), "docs")
	// Each Destination has its own protection.
	wantEncryption := map[string]string{"Local": "none", "Backup Server": "none"}
	if encrypted {
		wantEncryption = map[string]string{"Local": "age", "Backup Server": db.EncryptionKeyfile}
	}
	for _, dest := range []db.StorageDestination{classic, f.dest} {
		if rp := f.last(dest); !strings.Contains(rp.Metadata, `"encryption":"`+wantEncryption[dest.Name]+`"`) {
			t.Errorf("metadata on %s = %s", dest.Name, rp.Metadata)
		}
	}
	if record, _, err := f.last(f.dest).PBSSnapshot(); err != nil || record.KeyFingerprint != keyFingerprint {
		t.Errorf("record = %+v, %v; want the key %q", record, err, keyFingerprint)
	}
	if rp := f.last(f.dest); rp.BackupType != "full" || rp.ParentRestorePointID != 0 {
		t.Errorf("PBS Restore Point = %+v", rp)
	}

	// The third step builds on the second, whose listing is the newest.
	f.write("docs/third.txt", "3")
	f.completed()
	third := f.last(classic)
	wantParent := map[string]int64{"incremental": second.ID, "differential": full.ID}[chain]
	if third.BackupType != chain || third.ParentRestorePointID != wantParent {
		t.Errorf("third Restore Point = %s with parent %d, want %d", third.BackupType, third.ParentRestorePointID, wantParent)
	}
	f.restores(third, "docs")
	if list, _ := f.group(); len(list) != 3 {
		t.Errorf("%d snapshots, want 3", len(list))
	}
	noStagingLeft(t, f)
}

// noStagingLeft fails when a run left something in its staging folder.
func noStagingLeft(t *testing.T, f *pbsFixture) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(f.stage, ".vault-stage", "*"))
	if err != nil || len(left) > 0 {
		t.Errorf("staging left behind: %v, %v", left, err)
	}
}

// link is the network between Vault and PBS. A test cuts or freezes it, against
// the fake as well as against a real server that other tests use too.
type link struct {
	t      *testing.T
	target string
	ln     net.Listener

	mu     sync.Mutex
	conns  map[net.Conn]bool
	sent   int64
	at     int64  // calls do when this many bytes were sent to PBS
	do     func() // once
	frozen bool
	down   bool
	answer func() (lose bool) // sees each part of an answer first, and can lose it
}

// through puts a link in front of the PBS Destination of f.
func through(f *pbsFixture) *link {
	f.t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		f.t.Fatal(err)
	}
	l := &link{t: f.t, target: net.JoinHostPort(f.srv.Host, strconv.Itoa(f.srv.Port)), ln: ln, conns: map[net.Conn]bool{}}
	f.t.Cleanup(func() { _ = ln.Close(); l.cut() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go l.serve(c)
		}
	}()
	cfg, _ := json.Marshal(pbsdest.PBSConfig{
		Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, Datastore: f.srv.Datastore,
		TokenID: f.srv.TokenID, TokenSecret: f.srv.TokenSecret, Fingerprint: f.srv.Fingerprint,
	})
	f.dest.Config = string(cfg)
	if err := f.d.UpdateStorageDestination(f.dest); err != nil {
		f.t.Fatal(err)
	}
	return l
}

func (l *link) serve(c net.Conn) {
	defer c.Close()
	up, err := net.Dial("tcp", l.target)
	if err != nil {
		return
	}
	defer up.Close()
	l.mu.Lock()
	if l.down {
		l.mu.Unlock()
		return
	}
	l.conns[c], l.conns[up] = true, true
	l.mu.Unlock()
	done := make(chan struct{}, 2)
	pass := func(to, from net.Conn, counts bool) {
		defer func() { done <- struct{}{} }()
		buf := make([]byte, 16<<10)
		for {
			n, err := from.Read(buf)
			l.mu.Lock()
			var do func()
			if counts {
				l.sent += int64(n)
				if l.do != nil && l.sent >= l.at {
					do, l.do = l.do, nil
				}
			}
			frozen, answer := l.frozen, l.answer
			l.mu.Unlock()
			if !counts && err == nil && answer != nil && answer() {
				return // it closes the connection
			}
			if do != nil {
				do()
			}
			if err != nil {
				return
			}
			if frozen {
				continue // it swallows everything
			}
			if _, err := to.Write(buf[:n]); err != nil {
				return
			}
		}
	}
	go pass(up, c, true)
	go pass(c, up, false)
	<-done
	l.mu.Lock()
	delete(l.conns, c)
	delete(l.conns, up)
	l.mu.Unlock()
}

// after calls do when n more bytes were sent to PBS.
func (l *link) after(n int64, do func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.at, l.do = l.sent+n, do
}

// cut ends all connections and refuses new ones, as a server that stops.
func (l *link) cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down = true
	for c := range l.conns {
		_ = c.Close()
	}
}

func (l *link) freeze() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.frozen = true
}

func (l *link) heal() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down, l.frozen = false, false
}

// big gives an item 6 MB that PBS does not have.
func (f *pbsFixture) big(item string) {
	f.t.Helper()
	random := make([]byte, 6<<20)
	_, _ = rand.Read(random)
	f.write(item+"/large.bin", string(random))
}

// snapshots returns the item names of the newest snapshot, and how many there are.
func (f *pbsFixture) snapshots() (newest []string, count int) {
	f.t.Helper()
	list, _ := f.group()
	if len(list) == 0 {
		return nil, 0
	}
	last := slices.MaxFunc(list, func(a, b pbs.SnapshotInfo) int { return cmp.Compare(a.Ref.Time, b.Ref.Time) })
	opened, err := f.client.OpenSnapshot(f.t.Context(), last.Ref)
	if err != nil {
		f.t.Fatal(err)
	}
	defer opened.Close()
	newest = opened.Archives()
	slices.Sort(newest)
	return newest, len(list)
}

// nothingLeft checks that a run gave back its goroutines, sessions and staging.
func nothingLeft(t *testing.T, f *pbsFixture, before int) {
	t.Helper()
	noStagingLeft(t, f)
	if n := f.srv.Sessions(); n != 0 {
		t.Errorf("%d sessions are still open", n)
	}
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before {
		stacks := make([]byte, 1<<20)
		t.Errorf("%d goroutines, %d before the run\n%s", n, before, stacks[:runtime.Stack(stacks, true)])
	}
}

func outcome(run db.JobRun, dest db.StorageDestination) db.JobRunDestination {
	for _, d := range run.Destinations {
		if d.StorageDestID == dest.ID {
			return d
		}
	}
	return db.JobRunDestination{}
}

// A PBS server that stops or hangs in the middle of a run fails alone.
func TestPBSLostDuringARun(t *testing.T) {
	limit, look := pbs.IdleTimeout, pbsLookTimeout
	pbs.IdleTimeout, pbsLookTimeout = 2*time.Second, 3*time.Second
	t.Cleanup(func() { pbs.IdleTimeout, pbsLookTimeout = limit, look })
	for name, lose := range map[string]func(*link){"stops": (*link).cut, "hangs": (*link).freeze} {
		t.Run(name, func(t *testing.T) {
			f := newPBSFixture(t, pbsServer(t), "a", "b", "c")
			classic := f.addDest("Local", false, true)
			dedup := f.addDest("Deduplicated", true, false)
			l := through(f)
			f.completed()
			_, before := f.snapshots()
			classicBefore := f.last(classic)
			f.big("b")
			f.write("c/new.txt", "new")
			f.r.breaker.RecordSuccess(f.d, f.dest)

			goroutines := runtime.NumGoroutine()
			l.after(3<<20, func() { lose(l) })
			run := f.run()
			text := f.runLog(run.ID)
			if run.Status != "partial" || run.ItemsDone != 3 {
				t.Errorf("run = %+v\n%s", run, text)
			}
			if got := outcome(run, f.dest); got.Status != "failed" || got.RestorePointID != 0 || got.SizeBytes != 0 || got.Error == "" {
				t.Errorf("PBS outcome = %+v", got)
			}
			for _, dest := range []db.StorageDestination{classic, dedup} {
				if got := outcome(run, dest); got.Status != "completed" || got.RestorePointID == 0 {
					t.Errorf("outcome of %s = %+v", dest.Name, got)
				}
				for _, item := range []string{"a", "b", "c"} {
					f.restores(f.last(dest), item)
				}
			}
			if rp := f.last(classic); rp.BackupType != "incremental" || rp.ParentRestorePointID != classicBefore.ID {
				t.Errorf("Classic Restore Point = %+v", rp)
			}
			l.heal()
			nothingLeft(t, f, goroutines)
			if _, n := f.snapshots(); n != before {
				t.Errorf("%d snapshots, want %d", n, before)
			}

			// The next run goes on where the last good one ended.
			f.completed()
			if archives, n := f.snapshots(); n != before+1 || len(archives) != 3 {
				t.Errorf("after the repair: %d snapshots, the newest with %v", n, archives)
			}
		})
	}
}

func TestPBSCancelledRunKeepsFinishedItems(t *testing.T) {
	limit := stagingFreeBytes
	t.Cleanup(func() { stagingFreeBytes = limit })
	cancel := func(f *pbsFixture) {
		if err := f.r.CancelJob(f.jobID); err != nil {
			f.t.Error(err)
		}
	}
	beforeUnit := func(n int) func(*pbsFixture, *link) {
		return func(f *pbsFixture, _ *link) {
			stagingFreeBytes = func(db.StorageDestination, string) uint64 {
				if n--; n == 0 {
					cancel(f)
				}
				return 0
			}
		}
	}
	for name, tc := range map[string]struct {
		when     func(*pbsFixture, *link)
		want     []string
		fakeOnly bool
	}{
		"before the first item": {when: beforeUnit(1)},
		"in the first item":     {when: func(f *pbsFixture, l *link) { f.big("a"); l.after(3<<20, func() { cancel(f) }) }},
		"between two items":     {when: beforeUnit(2), want: []string{"folder-a"}},
		"in the second item":    {when: func(f *pbsFixture, l *link) { f.big("b"); l.after(3<<20, func() { cancel(f) }) }, want: []string{"folder-a"}},
		"during the commit": {when: func(f *pbsFixture, _ *link) {
			var once sync.Once
			f.srv.SetHook(func(_ http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/finish" {
					once.Do(func() { cancel(f) })
				}
				return false
			})
		}, want: []string{"folder-a", "folder-b", "folder-c"}, fakeOnly: true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := pbsServer(t)
			if tc.fakeOnly && os.Getenv("VAULT_PBS_TEST_ADDR") != "" {
				t.Skip("needs the fake server")
			}
			f := newPBSFixture(t, srv, "a", "b", "c")
			classic := f.addDest("Local", false, false)
			l := through(f)
			f.completed()
			_, before := f.snapshots()
			points := len(f.points())
			stagingFreeBytes = limit
			tc.when(f, l)

			goroutines := runtime.NumGoroutine()
			run := f.run()
			text := f.runLog(run.ID)
			if run.Status != "cancelled" {
				t.Fatalf("run = %+v\n%s", run, text)
			}
			f.srv.SetHook(nil)
			nothingLeft(t, f, goroutines)
			archives, n := f.snapshots()
			got := outcome(run, f.dest)
			if len(tc.want) == 0 {
				if n != before || got.RestorePointID != 0 || strings.Contains(text, "was not completed") {
					t.Errorf("%d new snapshots, outcome %+v\n%s", n-before, got, text)
				}
				if name == "before the first item" && (len(f.points()) != points || strings.Contains(text, "snapshot started")) {
					t.Errorf("something was started:\n%s", text)
				}
				return
			}
			if n != before+1 || !slices.Equal(archives, tc.want) || got.RestorePointID == 0 {
				t.Fatalf("%d new snapshots, the newest with %v, want %v; outcome %+v\n%s", n-before, archives, tc.want, got, text)
			}
			rp, err := f.d.GetRestorePoint(got.RestorePointID)
			if err != nil {
				t.Fatal(err)
			}
			for _, archive := range tc.want {
				f.restores(rp, strings.TrimPrefix(archive, "folder-"))
			}
			if len(tc.want) < 3 {
				if err := f.r.RestoreItem(rp, "c", "folder", filepath.Join(t.TempDir(), "x"), ""); err == nil {
					t.Error("an item that was not delivered can be restored")
				}
			}
			f.restores(f.last(classic), "a")
			f.completed() // the group takes the next run
		})
	}
}

// Deduplicated and PBS Destinations each get the whole folder.
func TestPBSNextToDeduplicated(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	dedup := f.addDest("Deduplicated", true, true)
	classic := f.addDest("Local", false, false)
	f.completed()
	f.write("docs/second.txt", "2")
	if err := os.Remove(f.source("docs/first.txt")); err != nil {
		t.Fatal(err)
	}
	f.completed()
	for _, dest := range []db.StorageDestination{dedup, classic, f.dest} {
		f.restores(f.last(dest), "docs")
	}
	if rp := f.last(dedup); rp.BackupType != "full" || rp.ParentRestorePointID != 0 {
		t.Errorf("Deduplicated Restore Point = %+v", rp)
	}
	if rp := f.last(classic); rp.BackupType != "incremental" {
		t.Errorf("Classic Restore Point = %+v", rp)
	}
	noStagingLeft(t, f)
}

// Without PBS the capture itself is incremental again.
func TestPBSUnavailableAtTheStartOfARun(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	f.r.sleep = func(context.Context, time.Duration) error { return nil }
	classic := f.addDest("Local", false, false)
	l := through(f)
	f.completed()
	first := f.last(classic)
	f.write("docs/second.txt", "2")
	l.cut()
	run := f.run()
	text := f.runLog(run.ID)
	if run.Status != "partial" || outcome(run, f.dest).Status != "failed" || outcome(run, classic).Status != "completed" {
		t.Fatalf("run = %+v\n%s", run, text)
	}
	rp := f.last(classic)
	if rp.BackupType != "incremental" || rp.ParentRestorePointID != first.ID {
		t.Errorf("Classic Restore Point = %+v", rp)
	}
	if strings.Contains(text, "Storing what changed") {
		t.Errorf("the item was captured in full:\n%s", text)
	}
	f.restores(rp, "docs")
	l.heal()
	f.write("docs/third.txt", "3")
	f.completed()
	f.restores(f.last(classic), "docs")
	f.restores(f.last(f.dest), "docs")
}

// Scheduled Verification covers the other Destinations and says that it skips PBS.
func TestScheduledVerificationSkipsPBS(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	classic := f.addDest("Local", false, false)
	f.completed()
	f.r.RunScheduledVerify(f.jobID, "quick")
	f.r.WaitForBackgroundWork()
	runs, err := f.d.ListVerifyRunsForJob(f.jobID, 10)
	if err != nil {
		t.Fatal(err)
	}
	var points []int64
	for _, run := range runs {
		points = append(points, run.RestorePointID)
	}
	if want := []int64{f.last(classic).ID}; !slices.Equal(points, want) {
		t.Errorf("verified Restore Points = %v, want %v", points, want)
	}
	logs, err := f.d.ListActivityLogs(20, "verify", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(logs, func(e db.ActivityLogEntry) bool { return strings.Contains(e.Message, "skips \""+f.dest.Name+"\"") }) {
		t.Errorf("activity = %+v", logs)
	}
}

// Each container is stopped once, whatever the Destinations store of it (#1127).
func TestPBSNextToClassicStopsEachContainerOnce(t *testing.T) {
	fake := newFakeMultiContainerDocker()
	docker := fake.handler()
	var mu sync.Mutex
	calls := map[string]int{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action := filepath.Base(r.URL.Path)
		if r.Method == http.MethodPost && (action == "stop" || action == "start") {
			mu.Lock()
			calls[action+" "+filepath.Base(filepath.Dir(r.URL.Path))]++
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		docker.ServeHTTP(w, r)
	}))
	t.Cleanup(api.Close)
	bindFakeDocker(t, api)

	f := newPBSFixture(t, pbsServer(t), "docs")
	classic := f.addDest("Local", false, true)
	dedup := f.addDest("Deduplicated", true, false)
	for _, name := range []string{"web", "db"} {
		f.write(name+"/first.txt", "first of "+name)
		fake.addContainer(name, f.source(name), name+":1", "sha256:"+name, []string{name + "@" + runnerTestDigestA})
		f.id(f.d.AddJobItem(db.JobItem{JobID: f.jobID, ItemType: "container", ItemName: name, ItemID: name, Settings: "{}"}))
	}
	for n := 1; n <= 2; n++ {
		run := f.completed()
		mu.Lock()
		want := map[string]int{"stop web-id": n, "start web-id": n, "stop db-id": n, "start db-id": n}
		if !maps.Equal(calls, want) {
			t.Errorf("after run %d: %v, want %v\n%s", n, calls, want, f.runLog(run.ID))
		}
		mu.Unlock()
		f.write("web/second.txt", "second")
	}
	if rp := f.last(classic); rp.BackupType != "incremental" || rp.ParentRestorePointID == 0 {
		t.Errorf("Classic Restore Point = %+v", rp)
	}
	for _, dest := range []db.StorageDestination{dedup, f.dest} {
		if rp := f.last(dest); rp.BackupType != "full" {
			t.Errorf("Restore Point of %s = %+v", dest.Name, rp)
		}
	}
	noStagingLeft(t, f)
}

// Classic gets the whole item when its changes cannot be told apart.
func TestPBSNextToClassicWithoutAComparison(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	classic := f.addDest("Local", false, false)
	f.completed()
	first := f.last(classic)
	var cfg struct{ Path string }
	if err := json.Unmarshal([]byte(classic.Config), &cfg); err != nil {
		t.Fatal(err)
	}
	removed := 0
	err := filepath.WalkDir(cfg.Path, func(p string, e os.DirEntry, err error) error {
		if err == nil && (strings.HasSuffix(p, ".listing.json") || strings.HasSuffix(p, ".index.json")) {
			removed++
			return os.Remove(p)
		}
		return err
	})
	if err != nil || removed == 0 {
		t.Fatalf("removed %d lists, %v", removed, err)
	}
	f.write("docs/second.txt", "2")
	run := f.completed()
	rp := f.last(classic)
	if text := f.runLog(run.ID); !strings.Contains(text, `Storing docs in full on "Local"`) {
		t.Errorf("run log:\n%s", text)
	}
	if got, want := f.stored(rp, classic, "docs"), []string{"first.txt", "second.txt"}; !slices.Equal(got, want) || rp.ID == first.ID {
		t.Errorf("Restore Point %d holds %v, want %v", rp.ID, got, want)
	}
	f.restores(rp, "docs")
	noStagingLeft(t, f)
}

// An encrypted Job cannot reach PBS without a keyfile: a run that gets there
// anyway fails that Destination alone, before it sends anything.
func TestEncryptedRunFailsPBSAlone(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	classic := f.addDest("Local", false, false)
	if err := f.d.SetSetting("encryption_passphrase", mixedPassphrase); err != nil {
		t.Fatal(err)
	}
	job := f.job()
	job.Encryption = "age"
	if err := f.d.UpdateJob(job); err != nil {
		t.Fatal(err)
	}
	run := f.run()
	if run.Status != "partial" || outcome(run, classic).Status != "completed" || outcome(run, f.dest).Status != "failed" {
		t.Errorf("run = %+v\n%s", run, f.runLog(run.ID))
	}
	if _, n := f.snapshots(); n != 0 {
		t.Errorf("%d snapshots", n)
	}
	noStagingLeft(t, f)
}

// A comparison that fails costs space, not the backup.
func TestReduceToChangesFallsBackToTheFullCapture(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t), "docs")
	classic := f.addDest("Local", false, false)
	run := f.completed()
	parent := f.last(classic)
	target := &fanoutTarget{dest: classic, chainStage: &classic, bt: backupTypeResult{BackupType: "incremental", ParentRP: &parent}}
	entry := capturedItemEntry{
		engineItem:  engine.BackupItem{Name: "docs", Type: "folder", Settings: map[string]any{"path": f.source("docs")}},
		dbItem:      db.JobItem{ItemType: "folder", ItemName: "docs"},
		tmpDir:      t.TempDir(), // the capture is gone
		result:      &engine.BackupResult{},
		fullCapture: true,
	}
	got, release := f.r.reduceToChanges(t.Context(), run.ID, entry, target, "")
	release()
	if !got.fullCapture || got.tmpDir != entry.tmpDir {
		t.Errorf("entry = %+v", got)
	}
	if text := f.runLog(run.ID); !strings.Contains(text, "the changes could not be separated") {
		t.Errorf("run log:\n%s", text)
	}
	if _, changed := entry.engineItem.Settings["changed_since"]; changed {
		t.Error("the settings of the shared capture were changed")
	}
	noStagingLeft(t, f)
}

// A container is compared volume by volume, and by its image digest.
func TestParentBaselineOfAContainer(t *testing.T) {
	f := newPBSFixture(t, pbstest.New(t), "docs")
	classic := f.addDest("Local", false, false)
	run := f.completed()
	digest := runnerTestDigestA
	parent := db.RestorePoint{JobID: f.jobID, JobRunID: run.ID, CreatedAt: time.Now(), StoragePath: "nowhere", Metadata: `{"item_image_digests":{"web":"` + digest + `"}}`}
	item := engine.BackupItem{Name: "web", Type: "container", Settings: map[string]any{}}
	f.r.setParentBaseline(item, &fanoutTarget{dest: classic, bt: backupTypeResult{ParentRP: &parent}}, "")
	if got := item.Settings[engine.SettingPrevImageDigest]; got != digest {
		t.Errorf("digest = %v", got)
	}
	if since, _ := item.Settings["changed_since"].(string); since != "" {
		t.Errorf("changed_since = %q without a list of files", since)
	}
}
