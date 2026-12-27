package mcpserver

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/vault/internal/db"
	destintake "github.com/tinkerologie/vault/internal/destinations"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
	"github.com/tinkerologie/vault/internal/replication"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/ws"
)

// setupCountingReloads builds an MCP session whose Job Intake records every
// scheduler reload, so a test can assert that a Job written over MCP actually
// reached the scheduler.
func setupCountingReloads(t *testing.T) (*mcp.ClientSession, *db.DB, *atomic.Int64) {
	t.Helper()

	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("opening db: %v", err)
	}
	t.Cleanup(func() { database.Close() })

	hub := ws.NewHub()
	go hub.Run()
	r := runner.New(database, hub, nil)

	var reloads atomic.Int64
	intake := jobintake.New(database, r, func() error {
		reloads.Add(1)
		return nil
	}, nil, nil)
	srv := New(database, r, intake, destintake.New(database, r, nil, nil), replication.NewSources(database, r, nil, nil), Config{Version: "reload-test"})

	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = srv.Server().Run(ctx, serverTransport) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "vault-test", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("connecting client: %v", err)
	}
	t.Cleanup(func() { session.Close() })

	return session, database, &reloads
}

// TestMCPJobWritesReachTheScheduler is the regression test for the defect this
// module was built to close.
//
// The MCP tools wrote Jobs straight to the database and never reloaded the
// scheduler. The scheduler only loads Jobs at Start() and on an explicit
// Reload(), so a Job created through an AI assistant was persisted, displayed
// in the UI with its schedule, and silently never ran — until someone
// restarted the daemon. A changed schedule and a deleted Job were stale in the
// same way.
func TestMCPJobWritesReachTheScheduler(t *testing.T) {
	session, _, reloads := setupCountingReloads(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	storage := callTool(t, session, ctx, "create_storage", map[string]any{
		"name":   "S-reload",
		"type":   "local",
		"config": `{"path":"/tmp/reload-test"}`,
	})
	storageID := jsonField[float64](t, storage, "id")

	created := callTool(t, session, ctx, "create_job", map[string]any{
		"name":            "scheduled-over-mcp",
		"schedule":        "0 3 * * *",
		"storage_dest_id": storageID,
		"items": []map[string]any{
			{"item_type": "container", "item_name": "x", "item_id": "1"},
		},
	})
	jobID := jsonField[float64](t, created, "id")
	if got := reloads.Load(); got != 1 {
		t.Fatalf("scheduler reloads after create_job = %d, want 1 — the job would never run", got)
	}

	callTool(t, session, ctx, "update_job", map[string]any{
		"id": jobID, "schedule": "0 5 * * *",
	})
	if got := reloads.Load(); got != 2 {
		t.Fatalf("scheduler reloads after update_job = %d, want 2 — the old schedule would keep firing", got)
	}

	callTool(t, session, ctx, "delete_job", map[string]any{"id": jobID})
	if got := reloads.Load(); got != 3 {
		t.Fatalf("scheduler reloads after delete_job = %d, want 3 — the deleted job would keep firing", got)
	}
}

// TestMCPCreateJobValidates pins that create_job now refuses the same input the
// REST adapter refuses. It previously persisted anything: an unparseable
// schedule left a Job marked scheduled that the cron parser could never run,
// and a nonexistent storage destination surfaced as an opaque database error.
func TestMCPCreateJobValidates(t *testing.T) {
	session, _, _ := setupCountingReloads(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	items := []map[string]any{{"item_type": "container", "item_name": "x", "item_id": "1"}}
	cases := []struct {
		name string
		args map[string]any
	}{
		{"blank name", map[string]any{"name": "   ", "schedule": "0 3 * * *", "items": items}},
		{"unparseable schedule", map[string]any{"name": "bad-cron", "schedule": "every tuesday", "items": items}},
		{"missing storage destination", map[string]any{
			"name": "bad-dest", "schedule": "0 3 * * *", "storage_dest_id": float64(999999), "items": items,
		}},
		{"invalid compression", map[string]any{
			"name": "bad-comp", "schedule": "0 3 * * *", "compression": "lzma", "items": items,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if r := callToolRaw(t, session, ctx, "create_job", tc.args); !r.IsError {
				t.Errorf("create_job accepted %s, want rejection", tc.name)
			}
		})
	}
}

// TestMCPCreateJobUsesSharedDefaults pins that a Job created over MCP gets the
// same defaults as one created over REST. Each adapter used to carry its own
// copy, and they disagreed — a divergence invisible until the retention sweep
// deleted the wrong restore points.
func TestMCPCreateJobUsesSharedDefaults(t *testing.T) {
	session, database, _ := setupCountingReloads(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	storage := callTool(t, session, ctx, "create_storage", map[string]any{
		"name":   "S-defaults",
		"type":   "local",
		"config": `{"path":"/tmp/defaults-test"}`,
	})
	created := callTool(t, session, ctx, "create_job", map[string]any{
		"name":            "defaults",
		"schedule":        "0 3 * * *",
		"storage_dest_id": jsonField[float64](t, storage, "id"),
		"items":           []map[string]any{{"item_type": "container", "item_name": "x", "item_id": "1"}},
	})
	jobID := int64(jsonField[float64](t, created, "id"))

	got, err := database.GetJob(jobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	want := db.DefaultJob()
	if got.BackupTypeChain != want.BackupTypeChain {
		t.Errorf("BackupTypeChain = %q, want %q", got.BackupTypeChain, want.BackupTypeChain)
	}
	if got.RetentionCount != want.RetentionCount || got.RetentionDays != want.RetentionDays {
		t.Errorf("retention = (%d, %d), want (%d, %d)",
			got.RetentionCount, got.RetentionDays, want.RetentionCount, want.RetentionDays)
	}
	if got.NotifyOn != want.NotifyOn {
		t.Errorf("NotifyOn = %q, want %q", got.NotifyOn, want.NotifyOn)
	}
}

// TestMCPUpdateJobReplicatedDestinationIsReadOnly600 pins that update_job
// refuses moving a replicated job off its source's destination, and still
// accepts an edit that leaves the destination alone.
func TestMCPUpdateJobReplicatedDestinationIsReadOnly600(t *testing.T) {
	session, database, reloads := setupCountingReloads(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var dests [2]int64
	for i, name := range []string{"a", "b"} {
		id, err := database.CreateStorageDestination(db.StorageDestination{
			Name: name, Type: "local", Config: `{"path":"` + t.TempDir() + `"}`,
		})
		if err != nil {
			t.Fatal(err)
		}
		dests[i] = id
	}
	srcID, err := database.CreateReplicationSource(db.ReplicationSource{
		Name: "peer", Type: "remote_vault", URL: "http://peer.invalid:24085", StorageDestID: dests[0], Config: "{}",
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := database.CreateReplicatedJob(db.Job{
		Name: "[peer] nightly", BackupTypeChain: "full", Compression: "zstd", Encryption: "none",
		NotifyOn: "failure", StorageDestID: dests[0], SourceID: srcID,
	})
	if err != nil {
		t.Fatal(err)
	}

	if r := callToolRaw(t, session, ctx, "update_job", map[string]any{"id": jobID, "storage_dest_id": dests[1]}); !r.IsError {
		t.Fatal("update_job moved a replicated job to another destination, want rejection")
	}
	if got := reloads.Load(); got != 0 {
		t.Fatalf("scheduler reloads after a refused update = %d, want 0", got)
	}
	callTool(t, session, ctx, "update_job", map[string]any{"id": jobID, "retention_count": 9})
	job, err := database.GetJob(jobID)
	if err != nil {
		t.Fatal(err)
	}
	if job.StorageDestID != dests[0] || job.RetentionCount != 9 {
		t.Fatalf("job = dest %d retention %d, want dest %d retention 9", job.StorageDestID, job.RetentionCount, dests[0])
	}
}

func TestMCPContainerImageDigestOnlyCreateAndUpdate(t *testing.T) {
	session, database, _ := setupCountingReloads(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	storage := callTool(t, session, ctx, "create_storage", map[string]any{
		"name":   "S-digest",
		"type":   "local",
		"config": `{"path":"` + t.TempDir() + `"}`,
	})
	storageID := jsonField[float64](t, storage, "id")

	// Omitted on create_job defaults to false.
	defaultRes := callTool(t, session, ctx, "create_job", map[string]any{
		"name":            "mcp-default-archive",
		"schedule":        "0 3 * * *",
		"storage_dest_id": storageID,
		"items":           []map[string]any{{"item_type": "container", "item_name": "app", "item_id": "1"}},
	})
	defaultJobID := int64(jsonField[float64](t, defaultRes, "id"))
	defaultJob, err := database.GetJob(defaultJobID)
	if err != nil {
		t.Fatal(err)
	}
	if defaultJob.ContainerImageDigestOnly {
		t.Fatalf("create_job omitted container_image_digest_only = true, want false")
	}

	// Explicit true on create_job persists true.
	optInRes := callTool(t, session, ctx, "create_job", map[string]any{
		"name":                        "mcp-digest-only",
		"schedule":                    "0 3 * * *",
		"storage_dest_id":             storageID,
		"container_image_digest_only": true,
		"items":                       []map[string]any{{"item_type": "container", "item_name": "app", "item_id": "1"}},
	})
	optInJobID := int64(jsonField[float64](t, optInRes, "id"))
	optInJob, err := database.GetJob(optInJobID)
	if err != nil {
		t.Fatal(err)
	}
	if !optInJob.ContainerImageDigestOnly {
		t.Fatalf("create_job container_image_digest_only=true persisted false")
	}

	// Omitted on partial update_job leaves existing setting intact.
	callTool(t, session, ctx, "update_job", map[string]any{
		"id":       optInJobID,
		"schedule": "0 4 * * *",
	})
	afterUnrelatedUpdate, err := database.GetJob(optInJobID)
	if err != nil {
		t.Fatal(err)
	}
	if !afterUnrelatedUpdate.ContainerImageDigestOnly {
		t.Fatalf("update_job omitting container_image_digest_only cleared true")
	}

	// Explicit false on update_job disables it; explicit true re-enables it.
	callTool(t, session, ctx, "update_job", map[string]any{
		"id":                          optInJobID,
		"container_image_digest_only": false,
	})
	afterFalse, err := database.GetJob(optInJobID)
	if err != nil {
		t.Fatal(err)
	}
	if afterFalse.ContainerImageDigestOnly {
		t.Fatalf("update_job container_image_digest_only=false left true")
	}

	callTool(t, session, ctx, "update_job", map[string]any{
		"id":                          defaultJobID,
		"container_image_digest_only": true,
	})
	afterTrue, err := database.GetJob(defaultJobID)
	if err != nil {
		t.Fatal(err)
	}
	if !afterTrue.ContainerImageDigestOnly {
		t.Fatalf("update_job container_image_digest_only=true left false")
	}
}
