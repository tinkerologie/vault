package runner

import (
	"crypto/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/notify"
)

// Cancelling a restore records it as cancelled, not failed, and raises no
// alert (#1043).
func TestCancelledRestoreIsNotAFailure(t *testing.T) {
	for _, kind := range []string{"classic", "dedup"} {
		t.Run(kind, func(t *testing.T) {
			src := t.TempDir()
			noise := make([]byte, 4<<20)
			_, _ = rand.Read(noise)
			names, paths := []string{"one", "two"}, []string{filepath.Join(src, "one"), filepath.Join(src, "two")}
			for _, path := range paths {
				mustWrite(t, filepath.Join(path, "big"), string(noise))
			}
			j := folderJob1037(t, kind, names, paths)
			rp := j.newestPoint(t)
			// Slow enough that the restore is still reading when it is cancelled.
			if _, err := j.d.Exec("UPDATE storage_destinations SET config = json_set(config, '$.bandwidth_limit_mbps', 1)"); err != nil {
				t.Fatal(err)
			}
			n := &recordingNotifier{}
			j.r.SetNotifier(n)
			done := make(chan struct{})
			go func() {
				defer close(done)
				j.r.RunRestore(rp, []RestoreTarget{{Name: "one", Type: "folder"}, {Name: "two", Type: "folder"}}, t.TempDir(), "")
			}()
			deadline := time.Now().Add(20 * time.Second)
			for j.r.Status().CurrentItem != "one" {
				if time.Now().After(deadline) {
					t.Fatal("the restore did not start")
				}
				time.Sleep(time.Millisecond)
			}
			if err := j.r.CancelJob(j.jobID); err != nil {
				t.Fatal(err)
			}
			<-done

			run := j.lastRun(t)
			if run.Status != "cancelled" || run.ItemsFailed != 0 || !strings.Contains(run.Log, "not_attempted") {
				t.Errorf("run = %s, %d failed, %s", run.Status, run.ItemsFailed, run.Log)
			}
			for _, sent := range n.sent {
				if sent.msg.Event == notify.EventRestoreFailure {
					t.Errorf("a cancelled restore sent %+v", sent.msg)
				}
			}
			logs, err := j.d.ListActivityLogs(20, "restore", 0)
			if err != nil {
				t.Fatal(err)
			}
			cancelled := false
			for _, entry := range logs {
				if entry.Level == "error" || strings.Contains(entry.Message, "failed") {
					t.Errorf("activity = %s %q", entry.Level, entry.Message)
				}
				cancelled = cancelled || entry.Message == "Restore cancelled: one"
			}
			if !cancelled {
				t.Error("the activity log does not name the cancelled item")
			}
		})
	}
}
