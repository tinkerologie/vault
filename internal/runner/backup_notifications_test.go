package runner

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/notify"
)

type dispatched struct {
	msg   notify.Message
	route notify.Route
}

type recordingNotifier struct {
	mu   sync.Mutex
	sent []dispatched
}

func (n *recordingNotifier) Dispatch(msg notify.Message, route notify.Route) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sent = append(n.sent, dispatched{msg, route})
}

func TestBackupOutcomeIsDispatchedWithJobRoute(t *testing.T) {
	for _, tc := range []struct {
		status string
		want   notify.Event
	}{
		{"completed", notify.EventBackupSuccess},
		{"partial", notify.EventBackupPartial},
		{"failed", notify.EventBackupFailure},
		{"stalled", notify.EventBackupFailure},
		{"cancelled", ""},
	} {
		r, _, _ := setupTestRunner(t)
		n := &recordingNotifier{}
		r.SetNotifier(n)
		r.sendNotification(db.Job{ID: 9, Name: "fixture", NotifyOn: "failure,anomaly:any"}, tc.status, 1, 0, 1024, time.Second, nil)
		if tc.want == "" {
			if len(n.sent) != 0 {
				t.Errorf("%s dispatched %+v", tc.status, n.sent)
			}
			continue
		}
		if len(n.sent) != 1 || n.sent[0].msg.Event != tc.want || n.sent[0].msg.Source != "fixture" ||
			n.sent[0].route != (notify.Route{JobID: 9, NotifyOn: "failure,anomaly:any"}) {
			t.Errorf("%s dispatched %+v", tc.status, n.sent)
		}
	}
	// No dispatcher installed: nothing happens.
	r, _, _ := setupTestRunner(t)
	r.sendNotification(db.Job{Name: "x"}, "failed", 0, 1, 0, time.Second, nil)
}

func TestRestoreOutcomeIsDispatchedAndLogged(t *testing.T) {
	r, database, _ := setupTestRunner(t)
	n := &recordingNotifier{}
	r.SetNotifier(n)
	r.sendRestoreNotification(4, "plex", "container", nil)
	r.sendRestoreNotification(4, "plex", "container", errors.New("boom"))
	if len(n.sent) != 2 || n.sent[0].msg.Event != notify.EventRestoreSuccess || n.sent[1].msg.Event != notify.EventRestoreFailure ||
		n.sent[0].route.JobID != 4 {
		t.Fatalf("dispatched %+v", n.sent)
	}
	logs, err := database.ListActivityLogs(10, "restore", 0)
	if err != nil || len(logs) != 2 {
		t.Fatalf("restore activity entries = %d, %v", len(logs), err)
	}
}

// TestBackupRunNotifiesThroughChannels runs real Backup Runs through the real
// dispatcher and the seeded Unraid channel, then restricts the Job to another
// channel.
func TestBackupRunNotifiesThroughChannels(t *testing.T) {
	r, database, storageDir := setupTestRunner(t)
	var mu sync.Mutex
	var subjects []string
	dispatcher := notify.NewDispatcher(database, notify.Env{Unraid: func(_, subject, _ string, _ notify.Importance) error {
		mu.Lock()
		defer mu.Unlock()
		subjects = append(subjects, subject)
		return nil
	}})
	r.SetNotifier(dispatcher)
	jobID := d458Seed(t, database, storageDir, d458Job{
		job:   db.Job{Name: "notification fixture", NotifyOn: "always", Compression: "none", Encryption: "none"},
		items: []db.JobItem{d458FolderItem(t, "notification-source")},
	})
	for _, run := range []func(int64){r.RunJob, r.RunJobManual} {
		run(jobID)
		if got := d458LatestRun(t, database, jobID); got.Status != "completed" {
			t.Fatalf("run status %q", got.Status)
		}
	}
	dispatcher.Wait()
	want := []string{"Backup job 'notification fixture' completed", "Backup job 'notification fixture' completed"}
	if !slices.Equal(subjects, want) {
		t.Fatalf("Unraid subjects = %v, want %v", subjects, want)
	}

	other, err := database.CreateNotificationChannel(db.NotificationChannel{Name: "Muted", Type: "discord", Enabled: false, Events: []string{"backup.success"}, Config: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	job, err := database.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	only := []int64{other.ID}
	job.NotificationChannelIDs = &only
	if _, _, err := database.UpdateJobWithItems(t.Context(), jobID, job, nil, nil); err != nil {
		t.Fatal(err)
	}
	r.RunJobManual(jobID)
	dispatcher.Wait()
	if len(subjects) != 2 {
		t.Fatalf("a Job restricted to another channel still reached Unraid: %v", subjects)
	}
}

// Items that no longer exist are reported through Notification Channels, so
// the Unraid channel's toggle and events control them like any other alert.
func TestMissingItemsAreDispatched(t *testing.T) {
	r, d := newTestRunner(t)
	n := &recordingNotifier{}
	r.SetNotifier(n)
	gone, _ := json.Marshal(map[string]string{"path": filepath.Join(t.TempDir(), "deleted")})
	jobID := d458Seed(t, d, "", d458Job{items: []db.JobItem{
		d458FolderItem(t, "still-here"),
		{ItemType: "folder", ItemName: "gone", Settings: string(gone)},
	}})
	r.RunJob(jobID)
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, s := range n.sent {
		if s.msg.Event == notify.EventItemsMissing {
			if s.route.JobID != jobID || s.msg.Severity != notify.SeverityWarning || !strings.Contains(s.msg.Subject, "1 missing item") {
				t.Fatalf("missing-items alert = %+v %+v", s.msg, s.route)
			}
			return
		}
	}
	t.Fatalf("no missing-items alert among %+v", n.sent)
}
