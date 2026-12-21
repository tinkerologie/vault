package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// TestStopAllRestartLineSaysWhenItHappens: the stop_all restart line says
// "before delivery" only when the Stop Unit is staged and delivered after the
// restart. A single Deduplicated Destination streamed the items in during
// capture, and a cancelled run delivers nothing.
func TestStopAllRestartLineSaysWhenItHappens(t *testing.T) {
	for _, tc := range []struct {
		name    string
		dedup   bool
		outcome charOutcome
		path    string
		want    string
	}{
		{"staged", false, charSuccess, charPathSingle, "Restarting 2 container(s) before delivery"},
		{"staged fan-out dedup", true, charSuccess, charPathFanout, "Restarting 2 container(s) before delivery"},
		{"streamed", true, charSuccess, charPathSingle, "Restarting 2 container(s) after capture"},
		{"cancelled staged", false, charCancelled, charPathFanout, "Restarting 2 container(s) after cancel"},
		{"cancelled streamed", true, charCancelled, charPathSingle, "Restarting 2 container(s) after cancel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obs := runCharScenario(t, charScenario{mode: charStopAll, dedup: tc.dedup, outcome: tc.outcome}, tc.path)
			if !strings.Contains(obs.RunLog, tc.want+"\n") {
				t.Errorf("run log missing %q:\n%s", tc.want, obs.RunLog)
			}
		})
	}
}

// TestCancelledRunCountsNoUndeliveredItemAsFailed: as on the old
// single-Destination path, a cancel counts neither the item it interrupted
// nor the captured items it never delivered as failed, so a user-cancelled
// run is not a failed run to the anomaly detectors (ItemsFailed > 0).
func TestCancelledRunCountsNoUndeliveredItemAsFailed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mode     charMode
		dedup    bool
		path     string
		wantDone int
	}{
		{"stop_all staged fan-out", charStopAll, false, charPathFanout, 0},
		{"stop_all staged single", charStopAll, false, charPathSingle, 0},
		{"group staged single", charGroup, false, charPathSingle, 0},
		{"stop_all streamed", charStopAll, true, charPathSingle, 1},
		{"per-item fan-out", charPerItem, false, charPathFanout, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obs := runCharScenario(t, charScenario{mode: tc.mode, dedup: tc.dedup, outcome: charCancelled}, tc.path)
			if obs.Status != "cancelled" || obs.ItemsDone != tc.wantDone || obs.ItemsFailed != 0 {
				t.Errorf("run = %s, %d done, %d failed; want cancelled, %d done, 0 failed",
					obs.Status, obs.ItemsDone, obs.ItemsFailed, tc.wantDone)
			}
			if obs.FailedItemDoneEvents != 0 {
				t.Errorf("%d item rows were sent as failed; a cancel fails no undelivered item", obs.FailedItemDoneEvents)
			}
		})
	}
}

// TestStopAllStopLineCountsOnlyContainersItStopped: a container that was not
// running is not counted as stopped, in the run log or in the Web UI's
// phase events.
func TestStopAllStopLineCountsOnlyContainersItStopped(t *testing.T) {
	r, d, events := newTestRunnerWithHub(t)
	cfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	destID, _ := d.CreateStorageDestination(db.StorageDestination{Name: "s-" + nextUniqueRunner(t), Type: "local", Config: string(cfg)})
	jobID, err := d.CreateJob(db.Job{Name: "stopline-" + nextUniqueRunner(t), StorageDestID: destID, BackupTypeChain: "full",
		Enabled: true, Compression: "none", Encryption: "none", ContainerMode: "stop_all"})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeContainers{running: map[string]bool{"id-a": true, "id-b": false, "id-c": true}}
	r.containerControl = func() (containerController, error) { return f, nil }
	plan := containerOrderPlan{Start: []db.JobItem{ctr("a", 0, ""), ctr("b", 1, ""), ctr("c", 2, "")}}

	stopped, failures := r.stopAllContainers(context.Background(), runID, db.Job{ID: jobID}, plan, nil)
	if len(stopped) != 2 || len(failures) != 0 {
		t.Fatalf("stopped=%v failures=%v; want a and c stopped", stopped, failures)
	}
	entries, _ := d.ListRunLogEntries(context.Background(), runID, 0, 100)
	var log strings.Builder
	for _, e := range entries {
		log.WriteString(e.Message + "\n")
	}
	if strings.Contains(log.String(), "Stopping 3 container(s)") {
		t.Errorf("run log counts the container that was not running as stopping:\n%s", log.String())
	}
	if want := "Stopped 2 of 3 container(s) in this Stop Unit (stop_all mode); 1 was not running\n"; !strings.Contains(log.String(), want) {
		t.Errorf("run log missing %q:\n%s", want, log.String())
	}

	r.broadcast(map[string]any{"type": charSentinelEventType})
	var got []string
	for {
		select {
		case raw := <-events:
			var ev map[string]any
			_ = json.Unmarshal(raw, &ev)
			switch ev["type"] {
			case charSentinelEventType:
				if want := "containers_stopping_all <nil>,containers_stopped_all 2"; strings.Join(got, ",") != want {
					t.Errorf("events = %v, want %s", got, want)
				}
				return
			case "containers_stopping_all", "containers_stopped_all":
				got = append(got, fmt.Sprint(ev["type"], " ", ev["count"]))
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("sentinel never arrived; events so far %v", got)
		}
	}
}

func TestStopAllStoppedMessage(t *testing.T) {
	targets := []engine.ContainerStopTarget{{Name: "a"}, {Name: "b"}, {Name: "c"}}
	for _, tc := range []struct {
		name      string
		res       engine.BatchStopResult
		cancelled bool
		want      string
	}{
		{"all running", engine.BatchStopResult{Stopped: targets}, false,
			"Stopped 3 of 3 container(s) in this Stop Unit (stop_all mode)"},
		{"none running", engine.BatchStopResult{}, false,
			"Stopped 0 of 3 container(s) in this Stop Unit (stop_all mode); 3 were not running"},
		{"a stop failed", engine.BatchStopResult{Stopped: targets[:1], Failed: map[string]error{"b": errors.New("refused")}}, false,
			"Stopped 1 of 3 container(s) in this Stop Unit (stop_all mode); 1 was not running"},
		{"cancelled part way", engine.BatchStopResult{Stopped: targets[:1]}, true,
			"Stopped 1 of 3 container(s) in this Stop Unit (stop_all mode)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := stopAllStoppedMessage(targets, tc.res, tc.cancelled); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
