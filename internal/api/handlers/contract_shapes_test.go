package handlers

import (
	"context"
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// The daemon shape contract (#890) pins the JSON shape of the responses the
// Playwright mock API (tests/mocks/vault-api.ts) imitates. This test builds the
// shapes from the real handlers; tests/mock-contract.spec.ts checks the mock's
// defaults against the same committed file, so the two cannot drift apart.
//
// Regenerate after an intentional API change with:
//
//	go test ./internal/api/handlers -run TestDaemonShapeContract -update-contracts
var updateContracts = flag.Bool("update-contracts", false, "rewrite tests/contracts/daemon-shapes.json from the live handlers")

const contractFile = "../../../tests/contracts/daemon-shapes.json"

// mapPaths lists object fields keyed by data (category names, item keys)
// rather than by a fixed schema. Their skeleton keeps a single "*" entry.
var contractMapPaths = map[string]map[string]bool{
	"history_trend":           {"points[].categories": true},
	"history_trend_duration":  {},
	"storage_capacity":        {},
	"capacity_check":          {},
	"health_summary":          {"item_last_backup_at": true},
	"discovery_containers":    {},
	"restore_item_latest":     {},
	"activity_list":           {},
	"activity_count":          {},
	"activity_run_details":    {},
	"run_logs":                {},
	"run_logs_batch":          {"runs": true},
	"recovery_drills":         {},
	"drill_target":            {},
	"drill_target_candidates": {},
}

// contractOptionalPaths lists fields the daemon omits when empty (omitempty),
// so a mock object without them still matches. The contract records them from
// a response that has them.
var contractOptionalPaths = map[string][]string{
	"activity_list": {"[].run_gone"},
	// A drill outcome leaves out what does not apply to it (#794, #855, #856).
	"recovery_drills": {
		"items[].engines",
		"items[].latest.image_ref", "items[].latest.used_tag_fallback", "items[].latest.oom_killed",
		"items[].latest.custom_image", "items[].latest.designated_container", "items[].latest.target_changed",
		"items[].last_passed.image_ref", "items[].last_passed.used_tag_fallback", "items[].last_passed.oom_killed",
		"items[].last_passed.custom_image", "items[].last_passed.designated_container", "items[].last_passed.target_changed",
	},
}

// shapeSkeleton replaces every scalar with its JSON type name, keeps the first
// element of each array and collapses data-keyed maps, so the result only
// changes when a field is added, removed, renamed or changes type.
func shapeSkeleton(v any, path string, maps map[string]bool) any {
	switch t := v.(type) {
	case map[string]any:
		if maps[path] {
			if len(t) == 0 {
				return map[string]any{}
			}
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			return map[string]any{"*": shapeSkeleton(t[keys[0]], path+".*", maps)}
		}
		out := make(map[string]any, len(t))
		for k, val := range t {
			child := k
			if path != "" {
				child = path + "." + k
			}
			out[k] = shapeSkeleton(val, child, maps)
		}
		return out
	case []any:
		if len(t) == 0 {
			return []any{}
		}
		return []any{shapeSkeleton(t[0], path+"[]", maps)}
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	default:
		return "null"
	}
}

func decodeAny(t *testing.T, body []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}
	return v
}

// seedContractDB gives every contract field a non-empty value: a container
// job with a completed, sized Backup Run and a Restore Point, and a probed
// Destination.
func seedContractDB(t *testing.T, d *db.DB) (destID, runID int64) {
	t.Helper()
	cfg, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "contract-dest", Type: "local", Config: string(cfg)})
	if err != nil {
		t.Fatalf("create destination: %v", err)
	}
	if err := d.UpdateStorageDestinationCapacity(destID, db.CapacityRecord{
		TotalBytes: 4 << 40, UsedBytes: 1 << 40, FreeBytes: 3 << 40, ProbedAt: time.Now().UTC(), Source: "statfs",
	}, ""); err != nil {
		t.Fatalf("set capacity: %v", err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "contract-job", Enabled: true, StorageDestID: destID})
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	seedProtectedItem(t, d, jobID, "plex", time.Hour)
	runID, err = d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "full"})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	if err := d.UpdateJobRun(db.JobRun{ID: runID, Status: "success", ItemsDone: 1, SizeBytes: 1 << 30}); err != nil {
		t.Fatalf("finish run: %v", err)
	}
	// Give the run a duration so the duration trend has a point too.
	if _, err := d.Exec(`UPDATE job_runs SET started_at = ? WHERE id = ?`, time.Now().UTC().Add(-3*time.Minute).Format("2006-01-02 15:04:05"), runID); err != nil {
		t.Fatalf("age run: %v", err)
	}
	return destID, runID
}

// contractRunDetails mirrors the details the runner writes on a finished
// Backup Run's activity entry (terminalDetails in internal/runner/runner.go,
// "Backup %s: %s"). The Logs page reads these keys to expand the run's log,
// name its job and filter by job.
func contractRunDetails(runID int64) string {
	b, _ := json.Marshal(map[string]any{
		"job_id": 1, "job_name": "contract-job", "run_id": runID, "backup_type": "full",
		"destination": "contract-dest", "items_done": 1, "items_failed": 0,
		"size_bytes": 1 << 30, "duration_seconds": 180, "failed_items": []string{"plex"},
		"run_log": true,
	})
	return string(b)
}

// seedContractLogs gives the Logs endpoints a run with log lines, its finished
// activity entry, and a newer entry whose run has since been deleted, so the
// newest activity row carries run_gone.
func seedContractLogs(t *testing.T, d *db.DB, runID int64) {
	t.Helper()
	if _, err := d.AppendRunLog(context.Background(), db.RunLogEntry{
		RunID: runID, Level: "info", Message: "Backup completed: contract-job", Data: `{"status":"completed"}`,
	}); err != nil {
		t.Fatalf("append run log: %v", err)
	}
	for _, details := range []string{contractRunDetails(runID), contractRunDetails(runID + 1000)} {
		if _, err := d.CreateActivityLog(db.ActivityLogEntry{
			Level: "info", Category: "backup", Message: "Backup completed: contract-job", Details: details,
		}); err != nil {
			t.Fatalf("create activity: %v", err)
		}
	}
}

func buildDaemonShapes(t *testing.T) map[string]any {
	t.Helper()
	sh := newStorageHandlerForTest(t)
	d := sh.db
	destID, runID := seedContractDB(t, d)
	seedContractLogs(t, d, runID)

	get := func(name string, serve func(w http.ResponseWriter, r *http.Request), url string) any {
		w := httptest.NewRecorder()
		serve(w, newReq(http.MethodGet, url, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status %d (%s)", name, w.Code, w.Body.String())
		}
		return decodeAny(t, w.Body.Bytes())
	}

	trend := get("history_trend", NewHistoryHandler(d).Trend, "/api/v1/history/trend?period=30d&metric=size")
	if pts, _ := trend.(map[string]any)["points"].([]any); len(pts) == 0 {
		t.Fatalf("history_trend: seeded run produced no points: %v", trend)
	}

	duration := get("history_trend_duration", NewHistoryHandler(d).Trend, "/api/v1/history/trend?period=30d&metric=duration")
	if pts, _ := duration.(map[string]any)["points"].([]any); len(pts) == 0 {
		t.Fatalf("history_trend_duration: seeded run produced no points: %v", duration)
	}

	list, _ := get("storage", sh.List, "/api/v1/storage").([]any)
	if len(list) == 0 {
		t.Fatalf("storage: no destinations listed")
	}
	capacity := list[0].(map[string]any)["capacity"]
	if capacity == nil {
		t.Fatalf("storage: seeded destination has no capacity")
	}

	w := httptest.NewRecorder()
	sh.RefreshCapacity(w, reqWithID(http.MethodPost, "/api/v1/storage/x/capacity-check", idStr(destID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("capacity_check: status %d (%s)", w.Code, w.Body.String())
	}
	probe := decodeAny(t, w.Body.Bytes()).(map[string]any)

	health := get("health_summary", NewHealthHandler(d).Summary, "/api/v1/health/summary")

	// Disaster Recovery Step 1's read-only dedup check (#900).
	detectBody, _ := json.Marshal(localBody(t.TempDir()))
	dw := httptest.NewRecorder()
	sh.DetectDedup(dw, newReq(http.MethodPost, "/api/v1/storage/detect-dedup", detectBody))
	if dw.Code != http.StatusOK {
		t.Fatalf("storage_detect_dedup: status %d (%s)", dw.Code, dw.Body.String())
	}
	detect := decodeAny(t, dw.Body.Bytes())

	// Discovered containers carry has_icon so the UI requests only icons that
	// exist (#939).
	fakeContractDocker(t)
	discoverH := NewDiscoverHandler(nil)
	discoverH.SetIconLocator(stubIcons{"container:plex": true})
	containers := get("discovery_containers", discoverH.ListContainers, "/api/v1/containers")
	if items, _ := containers.(map[string]any)["items"].([]any); len(items) != 1 || items[0].(map[string]any)["has_icon"] != true {
		t.Fatalf("discovery_containers: want the fake container with an icon, got %v", containers)
	}

	drills, target, candidates := drillContractShapes(t)

	// Restore wizard step 1's freshness line: a job item's newest Restore
	// Point (#927). Only this object is pinned: the mock's job fixtures carry
	// UI aliases (type, name) the daemon doesn't send.
	jobs, _ := get("restore_item_latest", NewJobHandler(d, nil, nil, nil).List, "/api/v1/jobs?details=true&history=true").([]any)
	var latest any
	for _, job := range jobs {
		for _, item := range job.(map[string]any)["items"].([]any) {
			if l, ok := item.(map[string]any)["latest_restore_point"]; ok {
				latest = l
			}
		}
	}
	if latest == nil {
		t.Fatalf("restore_item_latest: seeded item has no latest_restore_point: %v", jobs)
	}

	// Logs page: the newest activity page, its count, and a finished run's
	// log tail (#914).
	activity, _ := get("activity_list", NewActivityHandler(d).List, "/api/v1/activity?limit=30").([]any)
	if len(activity) < 2 {
		t.Fatalf("activity_list: want the seeded entries, got %v", activity)
	}
	newest := activity[0].(map[string]any)
	if newest["run_gone"] != true {
		t.Fatalf("activity_list: newest entry should mark its deleted run gone: %v", newest)
	}
	runDetails := decodeAny(t, []byte(activity[1].(map[string]any)["details"].(string)))
	count := get("activity_count", NewActivityHandler(d).Count, "/api/v1/activity/count")

	lw := httptest.NewRecorder()
	NewRunLogHandler(d).List(lw, withURLParam(newReq(http.MethodGet, "/api/v1/runs/x/logs?tail=true&limit=1000", nil), "runId", idStr(runID)))
	if lw.Code != http.StatusOK {
		t.Fatalf("run_logs: status %d (%s)", lw.Code, lw.Body.String())
	}
	runLogs := decodeAny(t, lw.Body.Bytes())
	if entries, _ := runLogs.(map[string]any)["entries"].([]any); len(entries) == 0 {
		t.Fatalf("run_logs: seeded run has no entries: %v", runLogs)
	}

	// The batch tail the Logs page asks for once per activity page (#915).
	batch := get("run_logs_batch", NewRunLogHandler(d).ListBatch,
		"/api/v1/runs/logs?ids="+idStr(runID)+"&tail=true&limit=1000")
	if runs, _ := batch.(map[string]any)["runs"].(map[string]any); len(runs) != 1 {
		t.Fatalf("run_logs_batch: want the seeded run, got %v", batch)
	}

	return map[string]any{
		"activity_list":           shapeSkeleton(activity, "", contractMapPaths["activity_list"]),
		"activity_count":          shapeSkeleton(count, "", contractMapPaths["activity_count"]),
		"activity_run_details":    shapeSkeleton(runDetails, "", contractMapPaths["activity_run_details"]),
		"run_logs":                shapeSkeleton(runLogs, "", contractMapPaths["run_logs"]),
		"run_logs_batch":          shapeSkeleton(batch, "", contractMapPaths["run_logs_batch"]),
		"history_trend":           shapeSkeleton(trend, "", contractMapPaths["history_trend"]),
		"history_trend_duration":  shapeSkeleton(duration, "", contractMapPaths["history_trend_duration"]),
		"storage_capacity":        shapeSkeleton(capacity, "", contractMapPaths["storage_capacity"]),
		"capacity_check":          shapeSkeleton(probe, "", contractMapPaths["capacity_check"]),
		"health_summary":          shapeSkeleton(health, "", contractMapPaths["health_summary"]),
		"storage_detect_dedup":    shapeSkeleton(detect, "", nil),
		"restore_item_latest":     shapeSkeleton(latest, "", contractMapPaths["restore_item_latest"]),
		"discovery_containers":    shapeSkeleton(containers, "", contractMapPaths["discovery_containers"]),
		"recovery_drills":         shapeSkeleton(drills, "", contractMapPaths["recovery_drills"]),
		"drill_target":            shapeSkeleton(target, "", contractMapPaths["drill_target"]),
		"drill_target_candidates": shapeSkeleton(candidates, "", contractMapPaths["drill_target_candidates"]),
	}
}

// drillContractShapes returns the Disaster Recovery page's Restore Drills
// card (GET /recovery/drills) with a Drill Target and an item drilled into
// it, and a Drill Target as POST /recovery/drill-targets answers (#856).
func drillContractShapes(t *testing.T) (drills, target, candidates any) {
	t.Helper()
	e := newDrillEnv(t)
	ctx := t.Context()
	if _, err := e.db.AddJobItem(db.JobItem{JobID: e.jobID, ItemType: "container", ItemName: "pg", ItemID: "pg"}); err != nil {
		t.Fatal(err)
	}
	rp := e.restorePoint(t, e.jobID, map[string]string{"pg": "postgres"})
	if err := e.db.RecordDBDumpSample(db.DBDumpSample{JobID: e.jobID, RunID: rp.JobRunID, ItemName: "pg", Kind: "postgres", UncompressedBytes: 4096}); err != nil {
		t.Fatal(err)
	}
	run, err := e.db.CreateRestoreDrillRun(ctx, db.RestoreDrillRun{JobID: e.jobID, RestorePointID: &rp.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.AddRestoreDrillItem(ctx, db.RestoreDrillItem{DrillRunID: run, ItemName: "pg", DBEngine: "postgres", Status: db.DrillItemPassed,
		ImageRef: "postgres:16 (image 0123456789ab)", UsedTagFallback: true, OOMKilled: true, CustomImage: true,
		ProbeDetail: "PostgreSQL: dump replayed", DesignatedContainer: "pg-drill", TargetChanged: true}); err != nil {
		t.Fatal(err)
	}
	if err := e.db.FinishRestoreDrillRun(ctx, run, db.DrillStatusPassed, "1 of 1 passed", db.RestoreDrillCounts{Total: 1, Passed: 1}, time.Now(), time.Second); err != nil {
		t.Fatal(err)
	}
	e.h.SetDrillTargetChecker(func(_ context.Context, name string, kind engine.DatabaseKind, _ []string) (engine.DrillTargetInfo, error) {
		return engine.DrillTargetInfo{ID: "0123456789ab", Name: name, Kind: kind}, nil
	})
	w := httptest.NewRecorder()
	e.h.AddDrillTarget(w, newReq(http.MethodPost, "/api/v1/recovery/drill-targets", []byte(`{"container_name":"pg-drill","db_kind":"postgres","confirm":true}`)))
	if w.Code != http.StatusCreated {
		t.Fatalf("drill_target: status %d (%s)", w.Code, w.Body.String())
	}
	target = decodeAny(t, w.Body.Bytes())

	cw := e.call(e.h.RecoveryDrills, http.MethodGet, "/api/v1/recovery/drills")
	if cw.Code != http.StatusOK {
		t.Fatalf("recovery_drills: status %d (%s)", cw.Code, cw.Body.String())
	}
	drills = decodeAny(t, cw.Body.Bytes())

	// The Drill targets picker (#856): one refused candidate with its reason.
	e.h.SetDrillTargetLister(func(context.Context, []string) ([]engine.DrillTargetCandidate, error) {
		return []engine.DrillTargetCandidate{{Name: "pg-prod", Kind: engine.DatabasePostgres, Reason: "a Job backs it up"}}, nil
	})
	pw := e.call(e.h.DrillTargetCandidates, http.MethodGet, "/api/v1/recovery/drill-targets/candidates")
	if pw.Code != http.StatusOK {
		t.Fatalf("drill_target_candidates: status %d (%s)", pw.Code, pw.Body.String())
	}
	candidates = decodeAny(t, pw.Body.Bytes())
	card := drills.(map[string]any)
	items, _ := card["items"].([]any)
	targets, _ := card["drill_targets"].([]any)
	jobs, _ := card["jobs"].([]any)
	if len(items) != 1 || len(targets) != 1 || len(jobs) != 1 || items[0].(map[string]any)["latest"] == nil {
		t.Fatalf("recovery_drills: want the seeded item, job and target, got %v", drills)
	}
	return drills, target, candidates
}

// fakeContractDocker points the Docker client at a loopback server listing one
// running container, as GET /containers sees it on a host.
func fakeContractDocker(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.47")
		w.Header().Set("Ostype", "linux")
		w.Header().Set("Content-Type", "application/json")
		if dockerVersionPrefix458.ReplaceAllString(r.URL.Path, "") == "/containers/json" {
			_, _ = w.Write([]byte(`[{"Id":"0123456789abcdef0123","Names":["/plex"],"Image":"lscr.io/linuxserver/plex","State":"running"}]`))
			return
		}
		_, _ = w.Write([]byte(`OK`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_API_VERSION", "")
}

func TestDaemonShapeContract(t *testing.T) {
	got, err := json.MarshalIndent(map[string]any{
		"_about":         "Generated by TestDaemonShapeContract (internal/api/handlers/contract_shapes_test.go); checked against the Playwright mock by tests/mock-contract.spec.ts (#890). Do not edit by hand.",
		"map_paths":      contractMapPaths,
		"optional_paths": contractOptionalPaths,
		"shapes":         buildDaemonShapes(t),
		// Request limits the web client must mirror (#915), checked by
		// web/src/lib/runlog-batch-limits.test.js and the Playwright mock.
		"limits": map[string]int{
			"run_logs_batch_max_ids":   MaxRunLogBatchIDs,
			"run_logs_batch_max_lines": MaxRunLogBatchLines,
		},
	}, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got = append(got, '\n')

	path := filepath.FromSlash(contractFile)
	if *updateContracts {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatalf("write contract: %v", err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v (generate it with -update-contracts)", path, err)
	}
	// Compare parsed JSON so the file's formatting (Prettier rewraps it in
	// pre-commit) never matters, only its content.
	var gotV, wantV any
	if err := json.Unmarshal(got, &gotV); err != nil {
		t.Fatalf("decode generated contract: %v", err)
	}
	if err := json.Unmarshal(want, &wantV); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	if !reflect.DeepEqual(gotV, wantV) {
		t.Fatalf("daemon response shapes changed; update the Playwright mock defaults in tests/mocks/vault-api.ts, then run\n"+
			"  go test ./internal/api/handlers -run TestDaemonShapeContract -update-contracts\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func TestShapeSkeleton(t *testing.T) {
	t.Parallel()
	in := map[string]any{
		"s": "x", "n": 1.5, "b": true, "z": nil, "empty": []any{},
		"list": []any{map[string]any{"k": "v"}, map[string]any{"other": 1.0}},
		"cats": map[string]any{"vms": 2.0, "containers": 1.0},
	}
	got, _ := json.Marshal(shapeSkeleton(in, "", map[string]bool{"cats": true}))
	want := `{"b":"boolean","cats":{"*":"number"},"empty":[],"list":[{"k":"string"}],"n":"number","s":"string","z":"null"}`
	if string(got) != want {
		t.Fatalf("skeleton = %s, want %s", got, want)
	}
	if got, _ := json.Marshal(shapeSkeleton(map[string]any{}, "", map[string]bool{"": true})); string(got) != `{}` {
		t.Fatalf("empty map skeleton = %s", got)
	}
}
