// Package mcpserver provides an MCP (Model Context Protocol) server for Vault.
// It exposes backup job management, storage destinations, and status
// operations as MCP tools for AI assistants to interact with.
package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/vault/internal/api/handlers"
	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/db"
	destintake "github.com/tinkerologie/vault/internal/destinations"
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/health"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
	"github.com/tinkerologie/vault/internal/notify"
	"github.com/tinkerologie/vault/internal/replication"
	"github.com/tinkerologie/vault/internal/restorerequest"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/storage"
)

// MCPServer wraps the MCP server with access to Vault's database and runner.
type MCPServer struct {
	db     *db.DB
	runner *runner.Runner
	// intake is the Job Intake module, shared with the REST adapter. Every
	// Job write below goes through it; none of them may touch s.db directly.
	// Before it existed, jobs created here were never handed to the scheduler
	// and so silently never ran.
	intake *jobintake.Intake
	// destinations is Destination Intake, shared with the REST adapter in the
	// same way. Creating, updating and deleting a Destination go through it.
	destinations *destintake.Intake
	// sources deletes Replication Sources, shared with the REST adapter.
	sources           *replication.Sources
	server            *mcp.Server
	config            Config
	notifyEnv         notify.Env
	notifyTestLimiter *slidingWindowLimiter

	assistantMu      sync.Mutex
	assistants       map[int64]*assistantTransport
	assistantStop    context.Context
	assistantsClosed bool
}

// Config controls MCP metadata exposed to clients.
type Config struct {
	Version         string
	ReadOnly        bool
	RestoreRequests *restorerequest.Service
	NotifyEnv       notify.Env
}

// New creates a new MCP server with all Vault tools registered.
func New(database *db.DB, r *runner.Runner, intake *jobintake.Intake, destinations *destintake.Intake, sources *replication.Sources, configs ...Config) *MCPServer {
	cfg := Config{Version: "dev"}
	if len(configs) > 0 {
		cfg = configs[0]
		if cfg.Version == "" {
			cfg.Version = "dev"
		}
	}

	s := &MCPServer{
		db:                database,
		runner:            r,
		intake:            intake,
		destinations:      destinations,
		sources:           sources,
		config:            cfg,
		notifyEnv:         cfg.NotifyEnv,
		notifyTestLimiter: newSlidingWindowLimiter(handlers.ChannelTestRatePerMinute, time.Minute),
		assistants:        make(map[int64]*assistantTransport),
		assistantStop:     context.Background(),
	}

	mcpSrv := mcp.NewServer(
		&mcp.Implementation{
			Name:    "vault",
			Version: cfg.Version,
		},
		nil,
	)

	s.server = mcpSrv
	s.registerTools()
	return s
}

// Server returns the underlying MCP server.
func (s *MCPServer) Server() *mcp.Server {
	return s.server
}

// HTTPHandler returns an http.Handler for the Streamable HTTP transport.
func (s *MCPServer) HTTPHandler() http.Handler {
	return mcp.NewStreamableHTTPHandler(
		func(_ *http.Request) *mcp.Server { return s.server },
		nil,
	)
}

// SetShutdownContext stops subscriptions whose RPC contexts outlive their
// HTTP requests. The runtime calls this before it starts serving.
func (s *MCPServer) SetShutdownContext(stop context.Context) {
	s.assistantMu.Lock()
	s.assistantStop = stop
	s.assistantMu.Unlock()
	stopSubscriptionsOnShutdown(s.server, stop)
}

func stopSubscriptionsOnShutdown(server *mcp.Server, stop context.Context) {
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "subscriptions/listen" {
				listenCtx, cancel := context.WithCancel(ctx)
				stopCancel := context.AfterFunc(stop, cancel)
				defer stopCancel()
				defer cancel()
				ctx = listenCtx
			}
			return next(ctx, method, req)
		}
	})
}

// Close closes and joins sessions after the HTTP transport has stopped.
func (s *MCPServer) Close() {
	s.assistantMu.Lock()
	s.assistantsClosed = true
	assistants := s.assistants
	s.assistants = nil
	s.assistantMu.Unlock()
	for _, entry := range assistants {
		entry.close()
	}
	closeSessions(s.server)
}

func closeSessions(server *mcp.Server) {
	for session := range server.Sessions() {
		_ = session.Close()
	}
}

// registerTools adds all Vault management tools to the MCP server.
func (s *MCPServer) registerTools() {
	// Job tools
	s.addListJobsTool()
	s.addGetJobTool()
	s.addCreateJobTool()
	s.addUpdateJobTool()
	s.addDeleteJobTool()
	s.addRunJobTool()
	s.addGetJobHistoryTool()

	// Storage tools
	s.addListStorageTool()
	s.addGetStorageTool()
	s.addCreateStorageTool()
	s.addUpdateStorageTool()
	s.addDeleteStorageTool()
	s.addTestStorageTool()
	s.addListStorageFilesTool()

	// Discover tools
	s.addListContainersTool()
	s.addListVMsTool()
	s.addListFoldersTool()
	s.addListPluginsTool()

	// Health and status tools
	s.addGetHealthTool()
	s.addGetHealthSummaryTool()
	s.addGetRecoveryKitStatusTool()
	s.addGetRunnerStatusTool()
	s.addGetActivityLogTool()
	s.addGetRunLogsTool()

	// Restore tools
	registerRecoveryCatalog(s.server, s.db)
	registerRecoveryEvidence(s.server, s.db)
	s.addListRestorePointsTool()
	registerLegacyRestoreItem(s.server, s.config.RestoreRequests)
	guardRestoreToolCalls(s.server, true)

	// Replication tools
	s.addListReplicationTool()
	s.addGetReplicationTool()
	s.addDeleteReplicationTool()

	// Anomaly tools
	s.addAnomalyTools()

	// Notification Channel tools
	s.addNotificationTools()
}

// --- Job Tools ---

type listJobsInput struct{}

func (s *MCPServer) addListJobsTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "list_jobs",
		Description: "List all backup jobs configured in Vault",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ listJobsInput) (*mcp.CallToolResult, any, error) {
		jobs, err := s.db.ListJobs()
		if err != nil {
			return nil, nil, fmt.Errorf("listing jobs: %w", err)
		}
		r, _ := textResult(jobs)
		return r, nil, nil
	})
}

type getJobInput struct {
	ID int64 `json:"id"`
}

func (s *MCPServer) addGetJobTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "get_job",
		Description: "Get a specific backup job with its items by ID",
	}, func(_ context.Context, _ *mcp.CallToolRequest, input getJobInput) (*mcp.CallToolResult, any, error) {
		job, err := s.db.GetJob(input.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("getting job %d: %w", input.ID, err)
		}
		items, err := s.db.GetJobItems(input.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("getting job items: %w", err)
		}
		result := map[string]any{"job": job, "items": items}
		if adv := handlers.JobAdvisories(s.db, job, items); len(adv) > 0 {
			result["advisories"] = adv
		}
		r, _ := textResult(result)
		return r, nil, nil
	})
}

type runJobInput struct {
	ID int64 `json:"id"`
}

func (s *MCPServer) addRunJobTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "run_job",
		Description: "Trigger an immediate backup run for a specific job",
	}, func(_ context.Context, _ *mcp.CallToolRequest, input runJobInput) (*mcp.CallToolResult, any, error) {
		_, err := s.db.GetJob(input.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("job %d not found: %w", input.ID, err)
		}
		// Manual "run now" invocations bypass automatic retry scheduling.
		if err := s.runner.StartJobManual(input.ID); err != nil {
			return nil, nil, err
		}
		r, _ := textResult(map[string]any{"message": "backup started", "job_id": input.ID})
		return r, nil, nil
	})
}

type secondaryDestSpec struct {
	StorageDestID    int64 `json:"storage_dest_id"`
	InheritRetention *bool `json:"inherit_retention,omitempty"`
	RetentionCount   int   `json:"retention_count,omitempty"`
	RetentionDays    int   `json:"retention_days,omitempty"`
	KeepLatest       int   `json:"keep_latest,omitempty"`
	KeepDaily        int   `json:"keep_daily,omitempty"`
	KeepWeekly       int   `json:"keep_weekly,omitempty"`
	KeepMonthly      int   `json:"keep_monthly,omitempty"`
	KeepYearly       int   `json:"keep_yearly,omitempty"`
}

func toJobDestinations(specs []secondaryDestSpec) []db.JobDestination {
	out := make([]db.JobDestination, 0, len(specs))
	for i, spec := range specs {
		inherit := true
		if spec.InheritRetention != nil {
			inherit = *spec.InheritRetention
		}
		out = append(out, db.JobDestination{
			StorageDestID:    spec.StorageDestID,
			InheritRetention: inherit,
			RetentionCount:   spec.RetentionCount,
			RetentionDays:    spec.RetentionDays,
			KeepLatest:       spec.KeepLatest,
			KeepDaily:        spec.KeepDaily,
			KeepWeekly:       spec.KeepWeekly,
			KeepMonthly:      spec.KeepMonthly,
			KeepYearly:       spec.KeepYearly,
			SortOrder:        i,
		})
	}
	return out
}

type createJobInput struct {
	Name                     string              `json:"name"`
	Description              string              `json:"description,omitempty"`
	Schedule                 string              `json:"schedule"`
	StorageDestID            int64               `json:"storage_dest_id"`
	SecondaryDestinations    []secondaryDestSpec `json:"secondary_destinations,omitempty"`
	Compression              string              `json:"compression,omitempty"`
	Encryption               string              `json:"encryption,omitempty"`
	ContainerImageDigestOnly bool                `json:"container_image_digest_only,omitempty" jsonschema:"omit container image.tar on classic Destinations when a proven sha256 repository digest exists; default false"`
	Items                    []jobItemSpec       `json:"items"`
}

type jobItemSpec struct {
	ItemType string `json:"item_type"`
	ItemName string `json:"item_name"`
	ItemID   string `json:"item_id"`
	Settings string `json:"settings,omitempty"`
}

func (s *MCPServer) addCreateJobTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "create_job",
		Description: "Create a new backup job with items",
	}, func(_ context.Context, _ *mcp.CallToolRequest, input createJobInput) (*mcp.CallToolResult, any, error) {
		// Start from the shared defaults rather than hand-rolling them here.
		// This tool used to carry its own copy, which disagreed with the REST
		// handler's — an identical job created over MCP got a different
		// retention policy, invisible until the retention sweep deleted the
		// wrong restore points.
		job := db.DefaultJob()
		job.Name = input.Name
		job.Description = input.Description
		job.Schedule = input.Schedule
		job.StorageDestID = input.StorageDestID
		if len(input.SecondaryDestinations) > 0 {
			job.SecondaryDestinations = toJobDestinations(input.SecondaryDestinations)
		}
		if input.Compression != "" {
			job.Compression = input.Compression
		}
		if input.Encryption != "" {
			job.Encryption = input.Encryption
		}
		job.ContainerImageDigestOnly = input.ContainerImageDigestOnly

		items := make([]db.JobItem, 0, len(input.Items))
		for i, spec := range input.Items {
			settings := spec.Settings
			if settings == "" {
				settings = "{}"
			}
			items = append(items, db.JobItem{
				ItemType:  spec.ItemType,
				ItemName:  spec.ItemName,
				ItemID:    spec.ItemID,
				Settings:  settings,
				SortOrder: i,
			})
		}

		saved, savedItems, err := s.intake.Create(job, items)
		if err != nil {
			return nil, nil, intakeError("creating job", err)
		}
		result := map[string]any{"id": saved.ID, "message": "job created"}
		if adv := handlers.JobAdvisories(s.db, saved, savedItems); len(adv) > 0 {
			result["advisories"] = adv
		}
		r, _ := textResult(result)
		return r, nil, nil
	})
}

// intakeError wraps a Job Intake failure for return to an MCP client. A
// validation failure is the caller's fault and its message is safe and useful
// to surface verbatim; anything else is a server fault reported as-is.
func intakeError(action string, err error) error {
	if ve, ok := jobintake.IsValidation(err); ok {
		return fmt.Errorf("%s: %s", action, ve.Message)
	}
	return fmt.Errorf("%s: %w", action, err)
}

type deleteJobInput struct {
	ID int64 `json:"id"`
	// DeleteFiles also removes the job's backup data from its destination.
	// Defaults to false: deletion is a sensitive operation, so an MCP client
	// must ask for the destructive variant explicitly.
	DeleteFiles bool `json:"delete_files,omitempty"`
}

func (s *MCPServer) addDeleteJobTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "delete_job",
		Description: "Delete a backup job and all its items. Set delete_files to also erase its backup data. On a Proxmox Backup Server destination, that needs retention_mode vault in its config. Otherwise the server manages the retention, only the records of Vault are removed, and the backups stay there.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, input deleteJobInput) (*mcp.CallToolResult, any, error) {
		// Job Intake supplies the guards this tool used to skip entirely: it
		// refuses while a restore for the job is mid-write, cancels a running
		// backup first, and reloads the scheduler afterwards.
		outcome, err := s.intake.Delete(input.ID, jobintake.DeleteOptions{DeleteFiles: input.DeleteFiles})
		if err != nil {
			return nil, nil, intakeError(fmt.Sprintf("deleting job %d", input.ID), err)
		}
		msg := "job deleted"
		if outcome.CleanupStarted {
			msg = "job deleted; backup data cleanup running in the background"
		}
		r, _ := textResult(map[string]any{"message": msg})
		return r, nil, nil
	})
}

// --- Storage Tools ---

type listStorageInput struct{}

func (s *MCPServer) addListStorageTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "list_storage",
		Description: "List all configured storage destinations. supports says what each one can be used for.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ listStorageInput) (*mcp.CallToolResult, any, error) {
		dests, err := s.db.ListStorageDestinations()
		if err != nil {
			return nil, nil, fmt.Errorf("listing storage: %w", err)
		}
		views := make([]storageView, 0, len(dests))
		for _, dest := range dests {
			views = append(views, newStorageView(dest))
		}
		r, _ := textResult(views)
		return r, nil, nil
	})
}

// storageView is a Destination as the tools show it: secrets masked, and with
// what it supports, as in the REST API.
type storageView struct {
	db.StorageDestination
	Supports map[destsupport.Action]bool `json:"supports"`
}

func newStorageView(dest db.StorageDestination) storageView {
	dest.Config = credentials.Mask(dest.Config)
	return storageView{StorageDestination: dest, Supports: dest.Support()}
}

type getStorageInput struct {
	ID int64 `json:"id"`
}

func (s *MCPServer) addGetStorageTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "get_storage",
		Description: "Get details of a specific storage destination. supports says what it can be used for.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, input getStorageInput) (*mcp.CallToolResult, any, error) {
		dest, err := s.db.GetStorageDestination(input.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("getting storage %d: %w", input.ID, err)
		}
		r, _ := textResult(newStorageView(dest))
		return r, nil, nil
	})
}

type testStorageInput struct {
	ID int64 `json:"id"`
}

func (s *MCPServer) addTestStorageTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "test_storage",
		Description: "Test connectivity to a storage destination",
	}, func(_ context.Context, _ *mcp.CallToolRequest, input testStorageInput) (*mcp.CallToolResult, any, error) {
		dest, err := s.db.GetStorageDestination(input.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("getting storage %d: %w", input.ID, err)
		}
		conn, err := connectStorage(dest)
		if err != nil {
			r, _ := textResult(map[string]any{"success": false, "error": err.Error()})
			return r, nil, nil
		}
		defer deststore.Close(conn)
		if err := conn.TestConnection(); err != nil {
			r, _ := textResult(map[string]any{"success": false, "error": err.Error()})
			return r, nil, nil
		}
		r, _ := textResult(map[string]any{"success": true, "message": "connection successful"})
		return r, nil, nil
	})
}

// --- Status Tools ---

type getHealthInput struct{}

func (s *MCPServer) addGetHealthTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "get_health",
		Description: "Check the Vault server health status",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ getHealthInput) (*mcp.CallToolResult, any, error) {
		mode := "daemon"
		if s.config.ReadOnly {
			mode = "replica"
		}
		r, _ := textResult(map[string]string{
			"status":  "ok",
			"version": s.config.Version,
			"mode":    mode,
		})
		return r, nil, nil
	})
}

type getRunnerStatusInput struct{}

func (s *MCPServer) addGetRunnerStatusTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "get_runner_status",
		Description: "Get the current backup or restore runner status: the item running, its phase (scanning, preparing, processing, transferring, verifying, finalizing), bytes and files done and total (0 total means unknown), transfer rate, ETA, last progress time, and queued jobs",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ getRunnerStatusInput) (*mcp.CallToolResult, any, error) {
		r, _ := textResult(s.runner.Status())
		return r, nil, nil
	})
}

type getActivityLogInput struct {
	Limit    int    `json:"limit,omitempty"`
	Category string `json:"category,omitempty"`
	BeforeID int64  `json:"before_id,omitempty"`
}

func (s *MCPServer) addGetActivityLogTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "get_activity_log",
		Description: "Retrieve recent activity log entries from Vault. Pass before_id (the id of the last entry of the previous page) to page backwards through history.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, input getActivityLogInput) (*mcp.CallToolResult, any, error) {
		limit := input.Limit
		if limit <= 0 {
			limit = 50
		}
		if input.BeforeID < 0 {
			return nil, nil, fmt.Errorf("before_id must be a non-negative integer")
		}
		entries, err := s.db.ListActivityLogs(limit, input.Category, input.BeforeID)
		if err != nil {
			return nil, nil, fmt.Errorf("listing activity log: %w", err)
		}
		r, _ := textResult(entries)
		return r, nil, nil
	})
}

// --- Run Log Tools ---

type getRunLogsInput struct {
	RunID int64 `json:"run_id"`
	After int64 `json:"after,omitempty"`
	Limit int   `json:"limit,omitempty"`
}

func (s *MCPServer) addGetRunLogsTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "get_run_logs",
		Description: "Retrieve streaming log entries for a specific backup or restore run",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input getRunLogsInput) (*mcp.CallToolResult, any, error) {
		if input.RunID < 1 {
			return nil, nil, fmt.Errorf("run_id is required and must be positive")
		}
		if input.After < 0 {
			return nil, nil, fmt.Errorf("after must be a non-negative integer")
		}
		if input.Limit < 0 {
			return nil, nil, fmt.Errorf("limit must be a non-negative integer")
		}
		if _, err := s.db.GetJobRun(input.RunID); err != nil {
			return nil, nil, fmt.Errorf("run %d not found: %w", input.RunID, err)
		}
		limit := input.Limit
		if limit == 0 {
			limit = 500
		}
		entries, err := s.db.ListRunLogEntries(ctx, input.RunID, input.After, limit)
		if err != nil {
			return nil, nil, fmt.Errorf("listing run logs: %w", err)
		}
		if entries == nil {
			entries = []db.RunLogEntry{}
		}
		r, _ := textResult(entries)
		return r, nil, nil
	})
}

// --- Restore Tools ---

type listRestorePointsInput struct {
	JobID int64 `json:"job_id"`
}

func (s *MCPServer) addListRestorePointsTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "list_restore_points",
		Description: "List the restore points of a backup job. unavailable_reason is set when Proxmox Backup Server did not show the backup the last time Vault looked, and says why.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input listRestorePointsInput) (*mcp.CallToolResult, any, error) {
		job, err := s.db.GetJob(input.JobID)
		if err != nil {
			return nil, nil, fmt.Errorf("getting job %d: %w", input.JobID, err)
		}
		rps, err := s.db.ListRestorePoints(input.JobID)
		if err != nil {
			return nil, nil, fmt.Errorf("listing restore points: %w", err)
		}
		annotated, err := runner.AnnotateRestorePoints(ctx, s.db, job, rps)
		if err != nil {
			return nil, nil, fmt.Errorf("evaluating retention for job %d: %w", input.JobID, err)
		}
		r, _ := textResult(annotated)
		return r, nil, nil
	})
}

// --- Update Job Tool ---

type updateJobInput struct {
	ID                    int64                `json:"id"`
	Name                  string               `json:"name,omitempty"`
	Description           string               `json:"description,omitempty"`
	Enabled               *bool                `json:"enabled,omitempty"`
	Schedule              string               `json:"schedule,omitempty"`
	RetentionCount        *int                 `json:"retention_count,omitempty"`
	RetentionDays         *int                 `json:"retention_days,omitempty"`
	Compression           string               `json:"compression,omitempty"`
	Encryption            string               `json:"encryption,omitempty"`
	StorageDestID         *int64               `json:"storage_dest_id,omitempty"`
	SecondaryDestinations *[]secondaryDestSpec `json:"secondary_destinations,omitempty"`
	BackupTypeChain       string               `json:"backup_type_chain,omitempty"`
	ContainerMode         string               `json:"container_mode,omitempty"`
	VMMode                string               `json:"vm_mode,omitempty"`
	NotifyOn              string               `json:"notify_on,omitempty"`
	VerifyBackup          *bool                `json:"verify_backup,omitempty"`
	// Container orchestration (#798).
	ContainerOrder            string `json:"container_order,omitempty" jsonschema:"unraid (Docker-tab order) or custom (item order)"`
	RespectAutostartDelays    *bool  `json:"respect_autostart_delays,omitempty" jsonschema:"apply Unraid post-start waits when restarting stopped containers"`
	DefaultStopTimeoutSeconds *int   `json:"default_stop_timeout_seconds,omitempty" jsonschema:"graceful stop timeout 1-600 s, or 0 for the Docker default"`
	// Snapshot-and-Resume (#799).
	SnapshotResume *bool `json:"snapshot_resume,omitempty" jsonschema:"stop each container only long enough for a read-only ZFS or btrfs snapshot, then archive from the snapshot"`
	// Post-backup auto-update (#801).
	AutoUpdateContainers *bool `json:"auto_update_containers,omitempty" jsonschema:"after a successful backup, pull each container's image tag and recreate it on a newer image, rolling back if it fails its health check"`
	// Cold VM graceful shutdown (#836).
	AutoUpdateObserveSeconds *int   `json:"auto_update_observe_seconds,omitempty" jsonschema:"auto-update: seconds a container without a HEALTHCHECK must keep running on its new image, 30-300 (default 30)"`
	VMShutdownTimeoutSeconds *int   `json:"vm_shutdown_timeout_seconds,omitempty" jsonschema:"cold VM backups: seconds to wait for a graceful guest shutdown, 30-3600 (default 300)"`
	VMShutdownFailurePolicy  string `json:"vm_shutdown_failure_policy,omitempty" jsonschema:"cold VM backups when the guest does not shut down in time: force (power off and continue) or abort (fail the item and notify)"`
	// Scheduled Restore Drills (#795).
	DrillSchedule *string `json:"drill_schedule,omitempty" jsonschema:"cron expression for scheduled Restore Drills of the latest Restore Point, or an empty string for manual drills only"`
	// Digest-Only Container Backups (#665, ADR 0018).
	ContainerImageDigestOnly *bool `json:"container_image_digest_only,omitempty" jsonschema:"omit container image.tar on classic Destinations when a proven sha256 repository digest exists; falls back to image.tar for digest-less images"`
}

func (s *MCPServer) addUpdateJobTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "update_job",
		Description: "Update an existing backup job. Only provided fields are changed.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, input updateJobInput) (*mcp.CallToolResult, any, error) {
		job, err := s.db.GetJob(input.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("getting job %d: %w", input.ID, err)
		}
		if input.Name != "" {
			job.Name = input.Name
		}
		if input.Description != "" {
			job.Description = input.Description
		}
		if input.Enabled != nil {
			job.Enabled = *input.Enabled
		}
		if input.Schedule != "" {
			job.Schedule = input.Schedule
		}
		if input.RetentionCount != nil {
			job.RetentionCount = *input.RetentionCount
		}
		if input.RetentionDays != nil {
			job.RetentionDays = *input.RetentionDays
		}
		if input.Compression != "" {
			job.Compression = input.Compression
		}
		if input.Encryption != "" {
			job.Encryption = input.Encryption
		}
		if input.StorageDestID != nil {
			job.StorageDestID = *input.StorageDestID
		}
		if input.SecondaryDestinations != nil {
			job.SecondaryDestinations = toJobDestinations(*input.SecondaryDestinations)
		} else {
			// Preserve existing secondary destinations when omitted.
			job.SecondaryDestinations = nil
		}
		if input.BackupTypeChain != "" {
			job.BackupTypeChain = input.BackupTypeChain
		}
		if input.ContainerMode != "" {
			job.ContainerMode = input.ContainerMode
		}
		if input.VMMode != "" {
			job.VMMode = input.VMMode
		}
		if input.NotifyOn != "" {
			job.NotifyOn = input.NotifyOn
		}
		if input.VerifyBackup != nil {
			job.VerifyBackup = *input.VerifyBackup
		}
		if input.ContainerOrder != "" {
			job.ContainerOrder = input.ContainerOrder
		}
		if input.RespectAutostartDelays != nil {
			job.RespectAutostartDelays = input.RespectAutostartDelays
		}
		if input.DefaultStopTimeoutSeconds != nil {
			job.DefaultStopTimeoutSeconds = input.DefaultStopTimeoutSeconds
		}
		if input.SnapshotResume != nil {
			job.SnapshotResume = input.SnapshotResume
		}
		if input.AutoUpdateContainers != nil {
			job.AutoUpdateContainers = input.AutoUpdateContainers
		}
		if input.AutoUpdateObserveSeconds != nil {
			job.AutoUpdateObserveSeconds = *input.AutoUpdateObserveSeconds
			if job.AutoUpdateObserveSeconds == 0 {
				job.AutoUpdateObserveSeconds = -1
			}
		}
		if input.VMShutdownTimeoutSeconds != nil {
			// 0 would mean "keep" to Job Intake; send it as an out-of-range
			// value so the caller gets the validation error.
			job.VMShutdownTimeoutSeconds = *input.VMShutdownTimeoutSeconds
			if job.VMShutdownTimeoutSeconds == 0 {
				job.VMShutdownTimeoutSeconds = -1
			}
		}
		if input.VMShutdownFailurePolicy != "" {
			job.VMShutdownFailurePolicy = input.VMShutdownFailurePolicy
		}
		if input.DrillSchedule != nil {
			job.DrillSchedule = *input.DrillSchedule
		}
		if input.ContainerImageDigestOnly != nil {
			job.ContainerImageDigestOnly = *input.ContainerImageDigestOnly
		}
		// The merge above is this tool's own concern — it is how an
		// optional-field MCP schema turns into a whole Job. The write itself
		// goes through Job Intake, so the merged job is validated and the
		// scheduler picks up a changed schedule. Passing nil items leaves the
		// job's items untouched; this tool does not edit them.
		updated, updatedItems, err := s.intake.UpdateUnchanged(input.ID, job, nil, job.UpdatedAt)
		if err != nil {
			return nil, nil, intakeError(fmt.Sprintf("updating job %d", input.ID), err)
		}
		result := map[string]any{"message": "job updated", "id": input.ID}
		if adv := handlers.JobAdvisories(s.db, updated, updatedItems); len(adv) > 0 {
			result["advisories"] = adv
		}
		r, _ := textResult(result)
		return r, nil, nil
	})
}

// --- Job History Tool ---

type getJobHistoryInput struct {
	ID    int64 `json:"id"`
	Limit int   `json:"limit,omitempty"`
}

// addGetJobHistoryTool registers get_job_history, which lists a job's runs.
func (s *MCPServer) addGetJobHistoryTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "get_job_history",
		Description: "Get the run history for a specific backup job",
	}, func(_ context.Context, _ *mcp.CallToolRequest, input getJobHistoryInput) (*mcp.CallToolResult, any, error) {
		limit := input.Limit
		if limit <= 0 {
			limit = 20
		}
		runs, err := s.db.GetJobRuns(input.ID, limit)
		if err != nil {
			return nil, nil, fmt.Errorf("getting job history: %w", err)
		}
		r, _ := textResult(runs)
		return r, nil, nil
	})
}

// --- Storage CRUD Tools ---

// These are variables so tests can observe when a Destination is closed.
var (
	newStorageAdapter = deststore.Open
	connectStorage    = deststore.Connect
)

type createStorageInput struct {
	Name            string `json:"name"`
	Type            string `json:"type"`
	Config          string `json:"config"`
	CountsAsOffsite *bool  `json:"counts_as_offsite,omitempty" jsonschema:"whether Restore Points here count as an offsite copy; omit for the backend default (local no, remote yes)"`
	// HealthCheckOnDemand skips the periodic health check (#961).
	HealthCheckOnDemand bool `json:"health_check_on_demand,omitempty" jsonschema:"true to skip the periodic background health check, for storage powered off between backup windows; each Backup Run still checks it when it starts"`
}

func (s *MCPServer) addCreateStorageTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "create_storage",
		Description: "Create a new storage destination. Type is one of: local, smb, nfs, sftp, webdav, s3, pbs. Google Drive needs a sign-in, so add it in the Vault UI. Config is a JSON string with the backend-specific configuration. For pbs (Proxmox Backup Server) it has host, port (default 8007), datastore, namespace (optional, must exist), token_id (user@realm!token) and token_secret, or username (user@realm) and password; prefer a token, and a user with two-factor authentication needs one. If the certificate is not from a trusted authority, add one of fingerprint (SHA-256 of the certificate), ca_cert (PEM of the authority) or insecure_skip_verify (true accepts every certificate; use it only when the user asks for it). bandwidth_limit_mbps limits backups and restores. retention_mode is pbs (default: prune jobs on the server delete old backups, and Vault deletes none) or vault (Vault deletes the snapshots that the retention policy of each job does not keep). To encrypt what Vault stores on pbs, add encryption_key (the content of a PBS keyfile) and encryption_key_passphrase (if it has one); a Job with encryption needs this. The keyfile cannot be removed or replaced while an encrypted Job or Restore Point needs it: add a second pbs destination for another keyfile. Tell the user to keep a copy of the keyfile outside the server. Only Jobs with folder items (the flash drive too), container items and plugin items can use a pbs destination, as Primary or Secondary Destination. After a change of the login, the owner of the backup groups must be changed in Proxmox Backup Server.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, input createStorageInput) (*mcp.CallToolResult, any, error) {
		dest := db.StorageDestination{
			Name:                input.Name,
			Type:                input.Type,
			Config:              input.Config,
			CountsAsOffsite:     input.CountsAsOffsite,
			HealthCheckOnDemand: input.HealthCheckOnDemand,
		}
		saved, err := s.destinations.Create(dest)
		if err != nil {
			return nil, nil, fmt.Errorf("creating storage: %w", err)
		}
		r, _ := textResult(map[string]any{"id": saved.ID, "message": "storage created"})
		return r, nil, nil
	})
}

type updateStorageInput struct {
	ID                   int64  `json:"id"`
	Name                 string `json:"name,omitempty"`
	Type                 string `json:"type,omitempty" jsonschema:"fixed when the destination is created; omit it or send the current type"`
	Config               string `json:"config,omitempty"`
	CountsAsOffsite      *bool  `json:"counts_as_offsite,omitempty" jsonschema:"whether Restore Points here count as an offsite copy; omit to keep the current setting"`
	ResetCountsAsOffsite bool   `json:"reset_counts_as_offsite,omitempty" jsonschema:"set true to clear the counts_as_offsite override and use the backend default; cannot be combined with counts_as_offsite"`
	HealthCheckOnDemand  *bool  `json:"health_check_on_demand,omitempty" jsonschema:"true to skip the periodic background health check (each Backup Run still checks the destination when it starts), false to check it periodically again; omit to keep the current setting"`
}

func (s *MCPServer) addUpdateStorageTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "update_storage",
		Description: "Update an existing storage destination. Only provided fields are changed. The type cannot be changed, and read-only legacy destinations cannot be updated. Tell the user about each entry of warnings in the answer.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, input updateStorageInput) (*mcp.CallToolResult, any, error) {
		if input.ResetCountsAsOffsite && input.CountsAsOffsite != nil {
			return nil, nil, fmt.Errorf("cannot specify both counts_as_offsite and reset_counts_as_offsite")
		}
		change := destintake.Change{HealthCheckOnDemand: input.HealthCheckOnDemand}
		if input.Name != "" {
			change.Name = &input.Name
		}
		if input.Type != "" {
			change.Type = &input.Type
		}
		if input.Config != "" {
			change.Config = &input.Config
		}
		if input.ResetCountsAsOffsite || input.CountsAsOffsite != nil {
			change.CountsAsOffsite = &destintake.OffsiteOverride{Value: input.CountsAsOffsite}
		}
		_, warnings, err := s.destinations.Update(input.ID, change)
		if err != nil {
			return nil, nil, fmt.Errorf("updating storage %d: %w", input.ID, err)
		}
		resp := map[string]any{"message": "storage updated", "id": input.ID}
		if len(warnings) > 0 {
			resp["warnings"] = warnings
		}
		r, _ := textResult(resp)
		return r, nil, nil
	})
}

type deleteStorageInput struct {
	ID int64 `json:"id"`
}

func (s *MCPServer) addDeleteStorageTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "delete_storage",
		Description: "Delete a storage destination. Fails if jobs still use it as Primary or it still holds Restore Points. Read-only legacy destinations cannot be deleted.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, input deleteStorageInput) (*mcp.CallToolResult, any, error) {
		out, err := s.destinations.Delete(input.ID, destintake.DeleteOptions{})
		if err != nil {
			return nil, nil, fmt.Errorf("cannot delete storage %d: %w", input.ID, err)
		}
		resp := map[string]any{"message": "storage deleted"}
		if out.DetachedJobs > 0 {
			resp["detached_jobs"] = out.DetachedJobs
		}
		r, _ := textResult(resp)
		return r, nil, nil
	})
}

type listStorageFilesInput struct {
	ID     int64  `json:"id"`
	Prefix string `json:"prefix,omitempty"`
}

func (s *MCPServer) addListStorageFilesTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "list_storage_files",
		Description: "List files and directories in a storage destination, optionally filtered by prefix",
	}, func(_ context.Context, _ *mcp.CallToolRequest, input listStorageFilesInput) (*mcp.CallToolResult, any, error) {
		dest, err := s.db.GetStorageDestination(input.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("getting storage %d: %w", input.ID, err)
		}
		adapter, err := newStorageAdapter(dest, destsupport.FileStorage)
		if err != nil {
			return nil, nil, fmt.Errorf("creating adapter: %w", err)
		}
		defer storage.CloseAdapter(adapter)
		files, err := adapter.List(input.Prefix)
		if err != nil {
			return nil, nil, fmt.Errorf("listing files: %w", err)
		}
		r, _ := textResult(files)
		return r, nil, nil
	})
}

// --- Discover Tools ---

type listContainersInput struct{}

func (s *MCPServer) addListContainersTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "list_containers",
		Description: "List all Docker containers available for backup",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ listContainersInput) (*mcp.CallToolResult, any, error) {
		handler, err := engine.NewContainerHandler()
		if err != nil {
			r, _ := textResult(map[string]any{"items": []any{}, "available": false, "error": err.Error()})
			return r, nil, nil
		}
		items, err := handler.ListItems()
		if err != nil {
			r, _ := textResult(map[string]any{"items": []any{}, "available": false, "error": err.Error()})
			return r, nil, nil
		}
		r, _ := textResult(map[string]any{"items": items, "available": true})
		return r, nil, nil
	})
}

type listVMsInput struct{}

func (s *MCPServer) addListVMsTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "list_vms",
		Description: "List all libvirt virtual machines available for backup",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ listVMsInput) (*mcp.CallToolResult, any, error) {
		items, err := engine.LocalVMs{}.ListItems()
		if err != nil {
			r, _ := textResult(map[string]any{"items": []any{}, "available": false, "error": err.Error()})
			return r, nil, nil
		}
		r, _ := textResult(map[string]any{"items": items, "available": true})
		return r, nil, nil
	})
}

type listFoldersInput struct{}

func (s *MCPServer) addListFoldersTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "list_folders",
		Description: "List folder presets available for backup (e.g. Flash Drive)",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ listFoldersInput) (*mcp.CallToolResult, any, error) {
		handler, err := engine.NewFolderHandler()
		if err != nil {
			r, _ := textResult(map[string]any{"items": []any{}, "available": false, "error": err.Error()})
			return r, nil, nil
		}
		items, err := handler.ListItems()
		if err != nil {
			r, _ := textResult(map[string]any{"items": []any{}, "available": false, "error": err.Error()})
			return r, nil, nil
		}
		r, _ := textResult(map[string]any{"items": items, "available": true})
		return r, nil, nil
	})
}

type listPluginsInput struct{}

func (s *MCPServer) addListPluginsTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "list_plugins",
		Description: "List installed Unraid plugins available for backup",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ listPluginsInput) (*mcp.CallToolResult, any, error) {
		handler, err := engine.NewPluginHandler() //nolint:staticcheck // platform-dependent
		if err != nil {                           //nolint:staticcheck // platform-dependent: stub returns error on non-Linux
			r, _ := textResult(map[string]any{"items": []any{}, "available": false, "error": err.Error()})
			return r, nil, nil
		}
		items, err := handler.ListItems() //nolint:staticcheck // platform-dependent
		if err != nil {                   //nolint:staticcheck // platform-dependent: stub returns error on non-Linux
			r, _ := textResult(map[string]any{"items": []any{}, "available": false, "error": err.Error()})
			return r, nil, nil
		}
		r, _ := textResult(map[string]any{"items": items, "available": true})
		return r, nil, nil
	})
}

// --- Health Summary Tool ---

type getHealthSummaryInput struct{}

func (s *MCPServer) addGetHealthSummaryTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name: "get_health_summary",
		Description: "Get an aggregated health summary including health score, protection rate, and recent backup statistics. " +
			"Items are classified as protected (a recent enough restore point), out of date (the newest restore point is older " +
			"than the job's schedule allows), or pending (in a job, not yet backed up), the same way the Vault Dashboard counts them. " +
			"setup_checklist lists the Setup Readiness Checklist steps (stable id, complete) and whether the Dashboard keeps it collapsed. " +
			"drills_passing and drills_failing count Database Dump items by their latest Restore Drill; last_drill_at is when the latest drill finished",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ getHealthSummaryInput) (*mcp.CallToolResult, any, error) {
		// One computation with GET /health/summary, so assistants and the
		// Dashboard never disagree about what is protected (#708).
		result, err := health.BuildSummary(ctx, s.db, time.Now(), health.WithReadOnly(s.config.ReadOnly))
		if err != nil {
			return nil, nil, fmt.Errorf("building health summary: %w", err)
		}
		r, _ := textResult(result)
		return r, nil, nil
	})
}

// --- Replication Tools ---

type listReplicationInput struct{}

func (s *MCPServer) addListReplicationTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "list_replication",
		Description: "List all configured replication sources",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ listReplicationInput) (*mcp.CallToolResult, any, error) {
		sources, err := s.db.ListReplicationSources()
		if err != nil {
			return nil, nil, fmt.Errorf("listing replication sources: %w", err)
		}
		for i := range sources {
			sources[i].Config = credentials.Mask(sources[i].Config)
		}
		r, _ := textResult(sources)
		return r, nil, nil
	})
}

type getReplicationInput struct {
	ID int64 `json:"id"`
}

func (s *MCPServer) addGetReplicationTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "get_replication",
		Description: "Get details of a specific replication source by ID",
	}, func(_ context.Context, _ *mcp.CallToolRequest, input getReplicationInput) (*mcp.CallToolResult, any, error) {
		src, err := s.db.GetReplicationSource(input.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("getting replication source %d: %w", input.ID, err)
		}

		src.Config = credentials.Mask(src.Config)

		// Include replicated jobs.
		jobs, err := s.db.ListReplicatedJobs(input.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("listing replicated jobs: %w", err)
		}
		result := map[string]any{"source": src, "replicated_jobs": jobs}
		r, _ := textResult(result)
		return r, nil, nil
	})
}

type deleteReplicationInput struct {
	ID int64 `json:"id"`
}

func (s *MCPServer) addDeleteReplicationTool() {
	mcp.AddTool(s.server, &mcp.Tool{
		Name:        "delete_replication",
		Description: "Delete a replication source and its replicated jobs",
	}, func(_ context.Context, _ *mcp.CallToolRequest, input deleteReplicationInput) (*mcp.CallToolResult, any, error) {
		if err := s.sources.Delete(input.ID); err != nil {
			return nil, nil, fmt.Errorf("deleting replication source %d: %w", input.ID, err)
		}
		r, _ := textResult(map[string]any{"message": "replication source deleted"})
		return r, nil, nil
	})
}
