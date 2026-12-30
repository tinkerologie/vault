package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/api/handlers"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/dedup"
	"github.com/tinkerologie/vault/internal/diagnostics"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/migration"
	"github.com/tinkerologie/vault/internal/storage"
	"github.com/tinkerologie/vault/internal/testutil"
)

// The daemon endpoint contract (#963) pins the status and JSON shape of every
// response the Web UI reads, served through the real router from a seeded
// database. tests/endpoint-contract.spec.ts replays each request against the
// Playwright mock and fails when the mock answers with a different status or
// shape. tests/contracts/daemon-shapes.json (#890) covers the Logs, trend,
// capacity, health summary and discovery responses; this file covers the rest.
const endpointContractFile = "../../tests/contracts/daemon-endpoints.json"

// endpointCase is one request the contract records.
type endpointCase struct {
	// url may hold {tmp}, a directory GET /browse may list, and {request},
	// the id of a submitted Restore Request.
	// name keys the entry; it is the route ("GET /api/v1/jobs/{id}"), with a
	// variant in brackets when one route is recorded more than once.
	name string
	url  string
	body any
	// status is the response status the case expects; 0 means 200.
	status int
	// maps names object paths keyed by data rather than by schema.
	maps map[string]bool
	// optional names fields the daemon omits when empty (omitempty), so the
	// mock may leave them out.
	optional []string
}

// route is the "METHOD /pattern" part of a case's name.
func (c endpointCase) route() string {
	if i := strings.Index(c.name, " ["); i >= 0 {
		return c.name[:i]
	}
	return c.name
}

func (c endpointCase) method() string { return strings.SplitN(c.name, " ", 2)[0] }

func (c endpointCase) wantStatus() int {
	if c.status == 0 {
		return http.StatusOK
	}
	return c.status
}

// seedEndpointDB gives the contract's responses their optional parts: Storage
// Destination 1 with a capacity probe and samples, Job 1 with a container and
// a folder item, two finished Backup Runs with Restore Points, an open
// anomaly, a baseline, a Restore Drill, a Mount, a Notification Channel, a
// replication source, an ignored item, Dead Man's Switches and an
// AI Agent Key. Every name and path is synthetic.
func seedEndpointDB(t *testing.T, d *db.DB) {
	t.Helper()
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("seed %s: %v", what, err)
		}
	}
	ctx := context.Background()
	now := time.Now().UTC()
	destDir := t.TempDir()
	for _, f := range []string{"_vault/vault.db.latest.db", "contract-job/run/archive.tar.zst"} {
		full := filepath.Join(destDir, filepath.FromSlash(f))
		must("storage dir", os.MkdirAll(filepath.Dir(full), 0o755))
		must("storage file", os.WriteFile(full, []byte("contract"), 0o600))
	}
	// A scan offers one of these backups and leaves the other out (#1015).
	for run, manifest := range map[string]string{
		"good":  `{"version":2,"job_name":"contract-scan","backup_type":"full"}`,
		"newer": `{"version":99,"job_name":"contract-scan"}`,
	} {
		full := filepath.Join(destDir, "contract-scan", run)
		must("scan dir", os.MkdirAll(full, 0o755))
		must("scan manifest", os.WriteFile(filepath.Join(full, "manifest.json"), []byte(manifest), 0o600))
	}
	cfg, _ := json.Marshal(map[string]string{"path": destDir})
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "contract-dest", Type: "local", Config: string(cfg)})
	must("destination", err)
	must("capacity", d.UpdateStorageDestinationCapacity(destID, db.CapacityRecord{
		TotalBytes: 4 << 40, UsedBytes: 1 << 40, FreeBytes: 3 << 40, ProbedAt: now, Source: "statfs",
	}, ""))
	for i := range 3 {
		must("capacity sample", d.InsertCapacitySample(db.CapacitySample{DestID: destID, SampledAt: now.Add(time.Duration(i-3) * 24 * time.Hour), FreeBytes: int64(3-i) << 40, TotalBytes: 4 << 40}))
	}

	dedupCfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	dedupID, err := d.CreateStorageDestination(db.StorageDestination{Name: "contract-dedup", Type: "local", Config: string(dedupCfg), DedupEnabled: true})
	must("dedup destination", err)

	jobID, err := d.CreateJob(db.Job{Name: "contract-job", Enabled: true, StorageDestID: destID, Schedule: "0 2 * * *"})
	must("job", err)
	// The job selects the built-in Unraid Notification Channel.
	_, err = d.Exec(`INSERT INTO job_notification_channels (job_id, channel_id) VALUES (?, 1)`, jobID)
	must("job channel", err)
	_, err = d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: "plex", Settings: `{"image":"example/plex"}`})
	must("container item", err)
	_, err = d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "contract-folder", Settings: `{"path":"/mnt/user/contract"}`})
	must("folder item", err)
	// A fan-out job: the dedup destination is a Secondary Destination.
	must("secondary destination", d.SetJobDestinations(context.Background(), jobID, []db.JobDestination{{StorageDestID: dedupID, InheritRetention: true}}))

	var lastRP int64
	for i, status := range []string{"success", "failed"} {
		runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "full", RunType: "backup"})
		must("run", err)
		must("finish run", d.UpdateJobRun(db.JobRun{ID: runID, Status: status, ItemsDone: 1, SizeBytes: 1 << 30}))
		_, err = d.Exec(`UPDATE job_runs SET started_at = ? WHERE id = ?`, now.Add(-time.Duration(i+1)*time.Hour).Format("2006-01-02 15:04:05"), runID)
		must("age run", err)
		rpID, err := d.CreateRestorePoint(db.RestorePoint{
			JobRunID: runID, JobID: jobID, StorageDestID: destID, BackupType: "full", StoragePath: "contract-job/run",
			// retired-app has left the job, so GET /jobs?history=true lists it in historical_items.
			Metadata:  `{"item_sizes":{"plex":1024,"contract-folder":2048,"retired-app":512},"item_types":{"plex":"container","contract-folder":"folder","retired-app":"container"}}`,
			SizeBytes: 1 << 30,
		})
		must("restore point", err)
		lastRP = rpID
		started := now.Add(-time.Duration(i+1) * time.Hour)
		_, err = d.UpsertJobRunDestination(db.JobRunDestination{
			JobRunID: runID, StorageDestID: destID, Role: "primary", Status: status, RestorePointID: rpID, SizeBytes: 1 << 30,
			StartedAt: &started, CompletedAt: &now,
		})
		must("run destination", err)
	}
	// The Secondary Destination's copy of the newest run failed.
	_, err = d.UpsertJobRunDestination(db.JobRunDestination{
		JobRunID: 1, StorageDestID: dedupID, Role: "secondary", Status: "failed", Error: "destination unreachable", StartedAt: &now,
	})
	must("failed run destination", err)
	// The newest run was stopped by hand, so run reads carry who stopped it.
	_, err = d.Exec(`UPDATE job_runs SET stop_requested_at = ?, stopped_by = 'contract-user' WHERE id = 1`, now.Format(time.RFC3339))
	must("stop run", err)
	// An older Restore Point stayed on a Destination the job no longer uses,
	// so GET /jobs/{id} lists it and warns (#857).
	formerCfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	formerID, err := d.CreateStorageDestination(db.StorageDestination{Name: "contract-former", Type: "local", Config: string(formerCfg)})
	must("former destination", err)
	formerRun, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "full", RunType: "backup"})
	must("former run", err)
	must("finish former run", d.UpdateJobRun(db.JobRun{ID: formerRun, Status: "success", ItemsDone: 1, SizeBytes: 1 << 20}))
	_, err = d.Exec(`UPDATE job_runs SET started_at = ? WHERE id = ?`, now.Add(-72*time.Hour).Format("2006-01-02 15:04:05"), formerRun)
	must("age former run", err)
	formerPoint, err := d.CreateRestorePoint(db.RestorePoint{
		JobRunID: formerRun, JobID: jobID, StorageDestID: formerID, BackupType: "full", StoragePath: "contract-job/former",
		Metadata: `{"item_sizes":{"plex":1024}}`, SizeBytes: 1 << 20,
	})
	must("former restore point", err)
	// As after a check that did not find the backup on Proxmox Backup Server.
	must("unavailable restore point", d.SetPBSAvailability(t.Context(), formerPoint, "Proxmox Backup Server shows no backup of this Job.", ""))
	verifyID, err := d.CreateVerifyRun(lastRP, "quick")
	must("verify run", err)
	_ = verifyID

	expected, deviation, runID := 1.0, 3.5, int64(1)
	_, err = d.InsertOpenAnomaly(db.Anomaly{
		Fingerprint: "contract", Detector: "size_spike", Severity: "warning", ScopeKind: "job", ScopeID: jobID, JobRunID: &runID, NotifiedAt: &now,
		Metric: "bytes", Observed: 4, Expected: &expected, Deviation: &deviation, Summary: "Backup size jumped",
		Details: `{"reason":"size"}`, State: "open", FirstSeenAt: now, LastSeenAt: now,
	})
	must("anomaly", err)
	must("notify anomaly", d.MarkAnomalyNotified(1, now)) // the first anomaly
	must("baseline", d.UpsertJobBaseline(db.JobBaseline{JobID: jobID, SampleCount: 5, BytesMedian: 1, BytesMAD: 0.1, DurationMedian: 60, DurationMAD: 5, UpdatedAt: now}))

	drillID, err := d.CreateRestoreDrillRun(ctx, db.RestoreDrillRun{JobID: jobID, RestorePointID: &lastRP, Trigger: "manual", Status: "passed", StartedAt: now, Summary: "1 passed", ItemsTotal: 1, ItemsPassed: 1})
	must("drill", err)
	_, err = d.AddRestoreDrillItem(ctx, db.RestoreDrillItem{DrillRunID: drillID, ItemName: "postgres", DBEngine: "postgres", Status: "passed", ImageRef: "postgres:16"})
	must("drill item", err)

	_, err = d.CreateMountSession(db.MountSession{JobID: jobID, RestorePointID: &lastRP, StorageDestID: destID, MountPath: "/mnt/contract-mount", Status: "active", StartedAt: now, LastActivityAt: now})
	must("mount", err)

	_, err = d.CreateReplicationSource(db.ReplicationSource{Name: "contract-source", Type: "vault", URL: "http://192.0.2.1:24085", Config: "{}", StorageDestID: destID, Schedule: "0 3 * * *", Enabled: true})
	must("replication source", err)
	_, _, err = d.AddIgnoredItem("container", "contract-ignored")
	must("ignored item", err)
	_, err = d.CreateAssistantKey(ctx, "contract-assistant", strings.Repeat("a", 64))
	must("assistant key", err)

	// A Restore Point on a Deduplicated Destination another server made, with
	// no recovery copy of its key: pre-flight reports why it is locked (#1013).
	lockedCfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	lockedID, err := d.CreateStorageDestination(db.StorageDestination{Name: "contract-locked", Type: "local", Config: string(lockedCfg), DedupEnabled: true})
	must("locked destination", err)
	lockedAdapter, err := storage.NewAdapter("local", string(lockedCfg))
	must("locked adapter", err)
	_, err = dedup.InitRepo(d, lockedAdapter, lockedID, bytes.Repeat([]byte{0x42}, dedup.SecretSize))
	must("locked repository", err)
	lockedJob, err := d.CreateJob(db.Job{Name: "contract-locked", StorageDestID: lockedID})
	must("locked job", err)
	lockedRun, err := d.CreateJobRun(db.JobRun{JobID: lockedJob, Status: "running", BackupType: "full", RunType: "backup"})
	must("locked run", err)
	must("finish locked run", d.UpdateJobRun(db.JobRun{ID: lockedRun, Status: "success", ItemsDone: 1, SizeBytes: 1 << 20}))
	_, err = d.CreateRestorePoint(db.RestorePoint{
		JobRunID: lockedRun, JobID: lockedJob, StorageDestID: lockedID, BackupType: "full", StoragePath: "contract-locked/run",
		Metadata: `{"item_sizes":{"docs":1024,"plex":1024},"item_types":{"docs":"folder","plex":"container"},"item_manifests":{"docs":"` + strings.Repeat("ab", 32) + `","plex":"` + strings.Repeat("cd", 32) + `"}}`, SizeBytes: 1 << 20,
	})
	must("locked restore point", err)
}

// Fields the daemon leaves out when empty (omitempty), so the mock may too.
var (
	jobOptional          = []string{"notification_channel_ids", "secondary_destinations"}
	restorePointOptional = []string{
		"[].storage_dest_name", "[].manifest_id", "[].legacy_source", "[].legacy_set_id", "[].chain_warning",
		"[].missing_parent_restore_point_id", "[].retention_preserved", "[].retention_preserved_for",
		"[].base_full_restore_point_id", "[].base_full_created_at", "[].base_full_size_bytes", "[].unavailable_reason",
	}
	requestOptional = []string{
		"terminal_at", "terminal_reason", "review_digest", "configured_path", "run_id", "approval", "run", "resolved_path",
		"persistence_warning", "reused",
	}
	runOptional = []string{
		"stop_requested_at", "stopped_by", "destinations",
		"destinations[].error", "destinations[].restore_point_id", "destinations[].started_at", "destinations[].completed_at",
	}
	// Discovery reports error only when the host's service is unavailable.
	discoveryOptional = []string{"error"}
	anomalyOptional   = []string{"expected", "deviation", "job_run_id", "resolved_at", "acknowledged_at", "ack_action", "ack_by", "ack_reason", "notified_at"}
)

// prefixed returns paths with prefix put before each.
func prefixed(prefix string, paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = prefix + p
	}
	return out
}

// endpointCases are the requests the Web UI makes and reads, in order: reads
// first, then the writes, so no write changes what a read records.
func endpointCases() []endpointCase {
	return []endpointCase{
		{name: "GET /api/v1/health", url: "/api/v1/health", optional: []string{"startup"}},
		{name: "GET /api/v1/runner/status", url: "/api/v1/runner/status"},
		{name: "GET /api/v1/jobs/", url: "/api/v1/jobs", optional: prefixed("[].", jobOptional)},
		{name: "GET /api/v1/jobs/ [details]", url: "/api/v1/jobs?details=true", optional: prefixed("[].", jobOptional)},
		// An item without a Restore Point has no latest_restore_point.
		{name: "GET /api/v1/jobs/ [details history]", url: "/api/v1/jobs?details=true&history=true",
			optional: append(prefixed("[].", jobOptional), "[].items[].latest_restore_point", "[].historical_items")},
		// Keyed by job id.
		{name: "GET /api/v1/jobs/next-runs", url: "/api/v1/jobs/next-runs", maps: map[string]bool{"": true}},
		{name: "GET /api/v1/jobs/schedule-preview", url: "/api/v1/jobs/schedule-preview?schedule=0+2+*+*+*&count=3"},
		// Restore Point Destinations and advisories are sent only when there are some (#857).
		{name: "GET /api/v1/jobs/{id}", url: "/api/v1/jobs/1",
			optional: append([]string{"restore_point_destinations", "advisories"}, prefixed("job.", jobOptional)...)},
		{name: "GET /api/v1/jobs/{id} [missing]", url: "/api/v1/jobs/999", status: http.StatusNotFound},
		{name: "GET /api/v1/jobs/{id}/baseline", url: "/api/v1/jobs/1/baseline"},
		{name: "GET /api/v1/jobs/{id}/dead-mans-switch", url: "/api/v1/jobs/1/dead-mans-switch"},
		{name: "GET /api/v1/jobs/{id}/drills", url: "/api/v1/jobs/1/drills?limit=50"},
		{name: "GET /api/v1/jobs/{id}/drills/{drid}", url: "/api/v1/jobs/1/drills/1"},
		{name: "GET /api/v1/jobs/{id}/history", url: "/api/v1/jobs/1/history?limit=50", optional: prefixed("[].", runOptional)},
		// An unscheduled job reports scheduled: false alone.
		{name: "GET /api/v1/jobs/{id}/next-run", url: "/api/v1/jobs/1/next-run", optional: []string{"next_run"}},
		{name: "GET /api/v1/jobs/{id}/restore-points", url: "/api/v1/jobs/1/restore-points", optional: restorePointOptional},
		// legacy_exempt is set only for imported legacy history.
		{name: "GET /api/v1/jobs/{id}/retention-preview", url: "/api/v1/jobs/1/retention-preview?keep_daily=7", optional: []string{"legacy_exempt"}},
		{name: "GET /api/v1/jobs/{id}/stale-items", url: "/api/v1/jobs/1/stale-items"},
		{name: "GET /api/v1/history", url: "/api/v1/history?limit_per_job=200", optional: prefixed("[].", runOptional)},
		{name: "GET /api/v1/runs/{runId}", url: "/api/v1/runs/1", optional: runOptional},
		{name: "GET /api/v1/runs/{runId} [missing]", url: "/api/v1/runs/999", status: http.StatusNotFound},
		{name: "GET /api/v1/storage/gdrive", url: "/api/v1/storage/gdrive"},
		{name: "GET /api/v1/storage/", url: "/api/v1/storage"},
		{name: "GET /api/v1/storage/{id}", url: "/api/v1/storage/1"},
		{name: "GET /api/v1/storage/{id}/db-backups", url: "/api/v1/storage/1/db-backups"},
		{name: "GET /api/v1/storage/{id}/dedup-stats", url: "/api/v1/storage/2/dedup-stats"},
		{name: "GET /api/v1/storage/{id}/jobs", url: "/api/v1/storage/1/jobs"},
		{name: "GET /api/v1/storage/{id}/list", url: "/api/v1/storage/1/list"},
		{name: "GET /api/v1/destinations/{id}/capacity-trajectory", url: "/api/v1/destinations/1/capacity-trajectory"},
		{name: "GET /api/v1/anomalies/", url: "/api/v1/anomalies?state=open", optional: prefixed("anomalies[].", anomalyOptional)},
		{name: "GET /api/v1/anomalies/{id}", url: "/api/v1/anomalies/1", optional: anomalyOptional},
		{name: "GET /api/v1/mounts/", url: "/api/v1/mounts?active=true"},
		{name: "GET /api/v1/mounts/{id}", url: "/api/v1/mounts/1"},
		// Only some steps list items and their total size.
		{name: "GET /api/v1/recovery/plan", url: "/api/v1/recovery/plan", optional: []string{"steps[].items", "steps[].total_size"}},
		{name: "GET /api/v1/recovery/drills", url: "/api/v1/recovery/drills"},
		// Only a job's own paths carry its job_id.
		{name: "GET /api/v1/recovery/path-audit", url: "/api/v1/recovery/path-audit", optional: []string{"entries[].job_id"}},
		{name: "GET /api/v1/replication/", url: "/api/v1/replication"},
		{name: "GET /api/v1/replication/{id}", url: "/api/v1/replication/1"},
		{name: "GET /api/v1/replication/{id}/jobs", url: "/api/v1/replication/1/jobs"},
		{name: "GET /api/v1/ignored-items/", url: "/api/v1/ignored-items"},
		{name: "GET /api/v1/notifications/events", url: "/api/v1/notifications/events", optional: []string{"events[].opt_in"}},
		// A channel's config keys depend on its type.
		{name: "GET /api/v1/notifications/channels", url: "/api/v1/notifications/channels", maps: map[string]bool{"[].config": true}},
		{name: "GET /api/v1/notifications/channels/{id}", url: "/api/v1/notifications/channels/1", maps: map[string]bool{"config": true}, optional: []string{"jobs"}},
		{name: "GET /api/v1/dead-mans-switch/", url: "/api/v1/dead-mans-switch"},
		// Settings are a key-value bag: any key the operator saved comes back.
		{name: "GET /api/v1/settings/", url: "/api/v1/settings", maps: map[string]bool{"": true}},
		{name: "GET /api/v1/settings/api-key/", url: "/api/v1/settings/api-key"},
		{name: "GET /api/v1/settings/assistant-keys", url: "/api/v1/settings/assistant-keys"},
		{name: "GET /api/v1/settings/encryption", url: "/api/v1/settings/encryption"},
		{name: "GET /api/v1/settings/staging", url: "/api/v1/settings/staging"},
		{name: "GET /api/v1/settings/appdata", url: "/api/v1/settings/appdata"},
		{name: "GET /api/v1/settings/database", url: "/api/v1/settings/database"},
		{name: "GET /api/v1/settings/runtime", url: "/api/v1/settings/runtime"},
		{name: "GET /api/v1/release/changelog", url: "/api/v1/release/changelog", maps: map[string]bool{"releases[].sections": true}},
		{name: "GET /api/v1/restore-requests", url: "/api/v1/restore-requests?status=pending",
			optional: append(prefixed("requests[].", requestOptional), "next_before", "persistence_warning")},
		{name: "GET /api/v1/restore-requests/{id}", url: "/api/v1/restore-requests/{request}", optional: requestOptional},
		{name: "GET /api/v1/migrations/appdata/detect", url: "/api/v1/migrations/appdata/detect"},
		{name: "GET /api/v1/migrations/appdata/sessions", url: "/api/v1/migrations/appdata/sessions"},
		{name: "GET /api/v1/presets/flash", url: "/api/v1/presets/flash"},
		{name: "GET /api/v1/presets/exclusions", url: "/api/v1/presets/exclusions?image=example/plex&container=plex"},
		{name: "GET /api/v1/path-exists", url: "/api/v1/path-exists?path={tmp}"},
		{name: "GET /api/v1/browse", url: "/api/v1/browse?path={tmp}"},
		{name: "GET /api/v1/vms", url: "/api/v1/vms", optional: discoveryOptional},
		// The Flash Drive recommends excluding the Recycle Bin only when that plugin is installed.
		{name: "GET /api/v1/folders", url: "/api/v1/folders", optional: append([]string{"items[].settings.recommended_exclusions"}, discoveryOptional...)},
		{name: "GET /api/v1/plugins", url: "/api/v1/plugins", optional: discoveryOptional},
		{name: "GET /api/v1/zfs", url: "/api/v1/zfs", optional: discoveryOptional},
		{name: "GET /api/v1/anomalies/{id} [missing]", url: "/api/v1/anomalies/999", status: http.StatusNotFound},
		{name: "GET /api/v1/restore-requests/{id} [missing]", url: "/api/v1/restore-requests/missing", status: http.StatusNotFound},

		// Writes whose responses the Web UI reads.
		{name: "POST /api/v1/jobs/{id}/restore-points/{rpid}/preflight", url: "/api/v1/jobs/1/restore-points/1/preflight", body: map[string]any{"items": []string{"contract-folder"}}},
		// Only the decryptable check carries a code.
		{name: "POST /api/v1/jobs/{id}/restore-points/{rpid}/preflight [locked repository]", url: "/api/v1/jobs/2/restore-points/4/preflight", body: map[string]any{"items": []string{"docs"}}, optional: []string{"checks[].code"}},
		{name: "POST /api/v1/jobs/{id}/restore-points/{rpid}/write-targets", url: "/api/v1/jobs/1/restore-points/1/write-targets", body: map[string]any{"items": []string{"plex"}}, optional: []string{"items[].reason"}},
		{name: "POST /api/v1/jobs/{id}/restore-points/{rpid}/write-targets [locked repository]", url: "/api/v1/jobs/2/restore-points/4/write-targets", body: map[string]any{"items": []string{"plex"}}},
		{name: "POST /api/v1/jobs/{id}/drills [nothing to drill]", url: "/api/v1/jobs/1/drills", body: map[string]any{}, status: http.StatusUnprocessableEntity},
		{name: "POST /api/v1/storage/test [unreachable]", url: "/api/v1/storage/test", body: map[string]any{"type": "local", "config": `{"path":"/nonexistent/contract"}`}},
		{name: "POST /api/v1/storage/gdrive/poll [no code]", url: "/api/v1/storage/gdrive/poll", body: map[string]any{"type": "gdrive", "config": "{}"}, status: http.StatusBadRequest},
		{name: "POST /api/v1/storage/{id}/scan", url: "/api/v1/storage/1/scan", body: map[string]any{}},
		{name: "POST /api/v1/storage/{id}/import", url: "/api/v1/storage/1/import", body: map[string]any{"backups": []map[string]any{{"job_name": "contract-job", "storage_path": "contract-job"}}}},
		{name: "POST /api/v1/runs/ack", url: "/api/v1/runs/ack", body: map[string]any{"ids": []int{2}, "reason": "contract"}},
		{name: "POST /api/v1/anomalies/{id}/ack", url: "/api/v1/anomalies/1/ack", body: map[string]any{"action": "dismiss", "reason": "contract"}, optional: anomalyOptional},
		{name: "POST /api/v1/ignored-items/", url: "/api/v1/ignored-items", body: map[string]any{"item_type": "container", "item_name": "contract-new"}, status: http.StatusCreated},
		{name: "POST /api/v1/jobs/ [invalid]", url: "/api/v1/jobs", body: map[string]any{"name": ""}, status: http.StatusBadRequest},
		{name: "POST /api/v1/jobs/", url: "/api/v1/jobs", body: map[string]any{"name": "contract-new", "storage_dest_id": 1, "items": []map[string]any{{"item_type": "folder", "item_name": "contract-new", "settings": `{"path":"/mnt/user/contract-new"}`}}}, status: http.StatusCreated, optional: jobOptional},
		{name: "PUT /api/v1/jobs/{id}", url: "/api/v1/jobs/1", body: map[string]any{"name": "contract-job", "storage_dest_id": 1, "schedule": "0 2 * * *", "enabled": true},
			// The earlier stale-item scan marked the folder missing; present items have no missing_since.
			optional: append([]string{"items[].missing_since", "advisories"}, jobOptional...)},
		{name: "PATCH /api/v1/jobs/{id}", url: "/api/v1/jobs/1", body: map[string]any{"enabled": true},
			optional: append([]string{"items[].missing_since", "advisories"}, jobOptional...)},
		{name: "DELETE /api/v1/storage/{id} [in use]", url: "/api/v1/storage/1", status: http.StatusConflict},
	}
}

// contractSnapshots is a hybrid-mode snapshot manager, as the daemon runs
// on Unraid: GET /settings/database then reports the saved copy too.
type contractSnapshots struct{ path string }

func (s contractSnapshots) SnapshotPath() string        { return s.path }
func (s contractSnapshots) DefaultSnapshotPath() string { return s.path }
func (s contractSnapshots) SetSnapshotPathContext(context.Context, string) (*db.SnapshotMigration, error) {
	return &db.SnapshotMigration{}, nil
}
func (s contractSnapshots) LastSnapshot() time.Time { return time.Now() }
func (s contractSnapshots) RestorationSource() *db.RestorationInfo {
	return &db.RestorationInfo{Source: "primary", Path: s.path, Reason: "restored from the saved copy"}
}
func (s contractSnapshots) USBBackupEnabled() bool { return false }
func (s contractSnapshots) SetUSBBackupEnabledContext(context.Context, bool) db.FlushResult {
	return db.FlushResult{}
}
func (s contractSnapshots) SetUSBBackupPolicy(bool) {}
func (s contractSnapshots) FlushToUSBResultContext(context.Context) db.FlushResult {
	return db.FlushResult{}
}
func (s contractSnapshots) RefreshUSBBackupContext(context.Context) db.FlushResult {
	return db.FlushResult{}
}

// contractZFS reports a temporary directory as a ZFS mountpoint, so GET
// /browse may list it.
type contractZFS struct{ root string }

func (z contractZFS) ListZFSMountpoints() ([]handlers.ZFSMountInfo, error) {
	return []handlers.ZFSMountInfo{{Name: "contract/pool", Mountpoint: z.root}}, nil
}

// contractHost stands in for the machine, so the contract is the same on
// Linux, macOS and Windows: one VM, the Flash Drive preset, one plugin and
// one ZFS dataset are discovered, plex is running, the seeded folder's path
// is gone, so GET /jobs/{id}/stale-items reports it, and the path audit
// offers a pool and a share.
type contractHost struct{}

func (contractHost) VMs() ([]engine.BackupItem, error) {
	return []engine.BackupItem{{Name: "contract-vm", Type: "vm", Settings: map[string]any{
		"uuid": "00000000-0000-4000-8000-000000000001", "state": "running", "disk_format": "qcow2", "supports_incremental": true,
	}}}, nil
}

func (contractHost) Folders() ([]engine.BackupItem, error) {
	return []engine.BackupItem{{Name: "Flash Drive", Type: "folder", Settings: map[string]any{
		"path": "/boot", "preset": "flash", "flash_scope": "full", "include_logs": false,
		"recommended_exclusions": []string{"/boot/.Recycle.Bin"},
	}}}, nil
}

func (contractHost) Plugins() ([]engine.BackupItem, error) {
	return []engine.BackupItem{{Name: "contract.plugin", Type: "plugin", Settings: map[string]any{
		"id": "contract.plugin", "display_name": "Contract Plugin", "plg_path": "/boot/config/plugins/contract.plugin.plg",
		"config_dir": "/boot/config/plugins/contract.plugin", "has_config": true,
	}}}, nil
}

func (contractHost) ZFSDatasets() ([]engine.BackupItem, error) {
	return []engine.BackupItem{{Name: "contract/data", Type: "zfs", Settings: map[string]any{
		"dataset": "contract/data", "mountpoint": "/mnt/contract/data", "pool": "contract",
		"used": uint64(1 << 20), "available": uint64(1 << 30), "type": "filesystem", "mounted": true,
	}}}, nil
}

func (contractHost) Inventory() engine.LiveInventory {
	return engine.LiveInventory{
		Containers: map[string]bool{"plex": true}, VMs: map[string]bool{"contract-vm": true}, ZFS: map[string]bool{"contract/data": true},
		ContainersAvailable: true, VMsAvailable: true, ZFSAvailable: true,
		StatExists: func(string) bool { return false },
	}
}

func (contractHost) PathCandidates() []string {
	return []string{"/mnt/cache", "/mnt/user/appdata"}
}

func buildEndpointContract(t *testing.T) map[string]any {
	t.Helper()
	// Docker is unreachable everywhere, so a developer's or CI runner's
	// Docker daemon can't change what the handlers see.
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	database := testDB(t)
	seedEndpointDB(t, database)
	// No Appdata Backup plugin config is looked for on the machine.
	srv := NewServer(database, ServerConfig{Addr: ":0", MigrationOptions: []migration.Option{migration.WithPluginCandidates(nil)}})
	// The daemon wires these after building the router (cmd/vault).
	srv.settingsHandler.SetDiagnosticsCollector(diagnostics.NewCollector(database, func() diagnostics.RunnerStatus { return diagnostics.RunnerStatus{} }, "contract", nil))
	tmp := t.TempDir()
	if err := os.Mkdir(filepath.Join(tmp, "contract-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv.browseHandler.SetZFSLister(contractZFS{root: tmp})
	srv.SetHost(contractHost{})
	snapshot := filepath.Join(tmp, "vault.db.snapshot")
	if err := os.WriteFile(snapshot, []byte("contract"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.settingsHandler.SetSnapshotManager(contractSnapshots{path: snapshot})
	srv.jobHandler.SetNextRunResolver(func(int64) (string, bool) { return "2026-10-07T02:00:00Z", true })
	srv.SetStartupDiagnostics(&StartupDiagnostics{
		HybridMode: true, DetectedPool: "cache", PoolMounted: true, HasConfiguration: true, UnraidBootKind: "flash",
		RestorationInfo: &db.RestorationInfo{Source: "primary", Path: snapshot, Reason: "restored from the saved copy"},
		Configuration:   &db.ConfigurationSummary{},
	})
	// A pending Restore Request an AI Agent Key submitted for a folder.
	assistant := issueAssistantKey(t, srv, "Contract assistant")
	grantRestoreRequests(t, srv, assistant.ID, true)
	reqJob, reqPoint, _, _ := requestFolderFixture(t, database)
	request := submitFolderRequest(t, srv, assistant.Key, reqJob, reqPoint, "")
	routes := map[string]bool{}
	for _, r := range daemonRoutes(t) {
		routes[r] = true
	}

	out := map[string]any{}
	for _, c := range endpointCases() {
		if !routes[c.route()] {
			t.Errorf("%s: %s is not a daemon route", c.name, c.route())
			continue
		}
		var body []byte
		if c.body != nil {
			body, _ = json.Marshal(c.body)
		}
		target := strings.NewReplacer("{tmp}", tmp, "{request}", request.ID).Replace(c.url)
		req := httptest.NewRequest(c.method(), target, bytes.NewReader(body))
		req = asLocal(req)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		w := serve(srv, req)
		if w.Code != c.wantStatus() {
			t.Errorf("%s: status %d, want %d (%s)", c.name, w.Code, c.wantStatus(), w.Body.String())
			continue
		}
		var shape any = "empty"
		if w.Body.Len() > 0 {
			var v any
			if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
				t.Errorf("%s: decode: %v (%s)", c.name, err, w.Body.String())
				continue
			}
			shape = testutil.ShapeSkeleton(v, "", c.maps)
		}
		// The mock is asked for a host path instead of this run's temp dir.
		entry := map[string]any{"url": strings.ReplaceAll(c.url, "{tmp}", "/mnt/user"), "status": w.Code, "shape": shape}
		if c.body != nil {
			entry["body"] = c.body
		}
		if len(c.maps) > 0 {
			entry["map_paths"] = c.maps
		}
		if len(c.optional) > 0 {
			entry["optional_paths"] = c.optional
		}
		out[c.name] = entry
	}
	return out
}

func TestDaemonEndpointContract(t *testing.T) {
	checkContract(t, endpointContractFile, map[string]any{
		"_about": "Generated by TestDaemonEndpointContract (internal/api/contract_endpoints_test.go) through the router from a seeded database; " +
			"checked against the Playwright mock by tests/endpoint-contract.spec.ts (#963). Do not edit by hand.",
		"endpoints": buildEndpointContract(t),
	})
}
