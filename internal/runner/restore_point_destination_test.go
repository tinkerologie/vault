package runner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/maintlock"
)

// After a Job moves its Primary from A to B (#857), a Restore Point written
// to A is still listed, held, preflighted and counted on A, not on B.
func TestRestorePointKeepsItsDestinationAfterPrimaryChange(t *testing.T) {
	f := newListingFixture(t)
	ctx := context.Background()
	job, err := f.d.GetJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	destA := job.StorageDestID
	f.sidecar("p1", "data", "data.tar"+engine.IndexSuffix, engine.TarIndexEntry{Path: "app.db", Size: 10})
	rp := f.point("p1", "full", 0, "")

	destB, err := f.d.CreateStorageDestination(db.StorageDestination{Name: "b-" + nextUniqueRunner(t), Type: "local", Config: `{"path":"` + t.TempDir() + `"}`})
	if err != nil {
		t.Fatal(err)
	}
	job.StorageDestID = destB
	if err := f.d.UpdateJob(job); err != nil {
		t.Fatal(err)
	}
	if job, err = f.d.GetJob(f.jobID); err != nil || job.StorageDestID != destB {
		t.Fatalf("job after the move = %+v, %v", job, err)
	}
	if rp, err = f.d.GetRestorePoint(rp.ID); err != nil || rp.StorageDestID != destA {
		t.Fatalf("point after the move = %+v, %v; want it on %d", rp, err, destA)
	}

	// Drill listing reads the point from A.
	if l, err := f.r.ListForDrill(ctx, rp, "data", "folder"); err != nil || paths(l) != "app.db" {
		t.Fatalf("listing after the move = %+v, %v", l, err)
	}

	// The drill hold takes A's maintenance lock and leaves B free.
	_, release, err := f.r.HoldDestinationForDrill(ctx, rp)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := maintlock.TryExclusiveDestination(f.d, destA); ok {
		t.Fatal("A could be claimed during the drill's hold")
	}
	claimB, ok := maintlock.TryExclusiveDestination(f.d, destB)
	if !ok {
		t.Fatal("the drill held B instead of A")
	}
	claimB()
	release()

	// Restore preflight reaches A and finds the backup there.
	stubFreeSpace(t, 1<<40)
	res := f.r.PreflightRestore(t.Context(), job, rp, PreflightRestoreOptions{})
	destAName := ""
	if dest, err := f.d.GetStorageDestination(destA); err == nil {
		destAName = dest.Name
	}
	if c := checkByID(res, "reachable"); c.Status != "ok" || c.Detail != destAName {
		t.Fatalf("reachable = %+v, want ok on %q", c, destAName)
	}
	if c := checkByID(res, "present"); c.Status != "ok" {
		t.Fatalf("present = %+v, want ok", c)
	}

	// Restore staging downloads the point's files from A.
	f.raw("p1", "data", "notes.txt", []byte("kept on A"))
	tmp := t.TempDir()
	if err := f.r.stageRestorePointItem(ctx, rp, "data", tmp, "", 0, 100, restoreProgressReporter{}); err != nil {
		t.Fatalf("staging after the move: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(tmp, "notes.txt")); err != nil || string(got) != "kept on A" {
		t.Fatalf("staged notes.txt = %q, %v", got, err)
	}

	// The offsite count keeps the point on A.
	counts, err := f.d.CountRetainedRestorePointsByDestination(ctx)
	if err != nil || len(counts) != 1 || counts[destA] != 1 {
		t.Fatalf("offsite counts = %v, %v; want {%d:1}", counts, err, destA)
	}
}
