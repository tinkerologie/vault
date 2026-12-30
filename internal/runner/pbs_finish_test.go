package runner

import (
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// The connection breaks after PBS completed the snapshot, but before the answer
// reaches Vault. The proxy knows the moment from the listing, so this works with
// a real server too.
func TestPBSRunWithALostAnswerToFinish(t *testing.T) {
	f := newPBSFixture(t, pbsServer(t), "docs")
	l := through(f)
	f.managedByVault()
	f.keep(1)
	var lost atomic.Bool
	arm := func(before int) {
		lost.Store(false)
		l.mu.Lock()
		defer l.mu.Unlock()
		l.answer = func() bool {
			if lost.Load() {
				return false
			}
			list, _ := f.group()
			n := 0
			for _, s := range list {
				if s.Finished() {
					n++
				}
			}
			return n > before && lost.CompareAndSwap(false, true)
		}
	}
	arm(0)
	run := f.run()
	if run.Status != "completed" || !lost.Load() || len(f.points()) != 1 {
		t.Fatalf("lost %v, run = %+v\n%s", lost.Load(), run, f.runLog(run.ID))
	}
	mustContain(t, f.runLog(run.ID), "The connection was lost before", "it is complete")
	f.restores(f.points()[0], "docs")

	l.mu.Lock()
	l.answer = nil
	l.mu.Unlock()
	f.completed()
	if list, _ := f.group(); len(list) != 1 || len(f.points()) != 1 {
		t.Errorf("%d snapshots and %d Restore Points after the next run", len(list), len(f.points()))
	}
}

// A server that needs longer than 30 seconds to complete a snapshot is slow, not
// lost. Only with a real server, because of the time.
func TestLivePBSRunWithASlowFinish(t *testing.T) {
	if os.Getenv("VAULT_PBS_TEST_ADDR") == "" {
		t.Skip("needs a real PBS")
	}
	f := newPBSFixture(t, pbsServer(t), "docs")
	l := through(f)
	var slow atomic.Bool
	l.answer = func() bool {
		if list, _ := f.group(); len(list) == 1 && list[0].Finished() && slow.CompareAndSwap(false, true) {
			time.Sleep(40 * time.Second)
		}
		return false
	}
	started := time.Now()
	run := f.completed()
	if !slow.Load() || time.Since(started) < 40*time.Second || len(f.points()) != 1 {
		t.Errorf("slow %v after %s, run = %+v", slow.Load(), time.Since(started), run)
	}
}
