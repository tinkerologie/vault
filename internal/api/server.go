package api

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/containerd/errdefs"
	"github.com/go-chi/chi/v5"
	dockerclient "github.com/moby/moby/client"
	"github.com/tinkerologie/vault/internal/anomaly"
	"github.com/tinkerologie/vault/internal/api/handlers"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/drill"
	"github.com/tinkerologie/vault/internal/engine"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
	mcpserver "github.com/tinkerologie/vault/internal/mcp"
	"github.com/tinkerologie/vault/internal/migration"
	"github.com/tinkerologie/vault/internal/mount"
	"github.com/tinkerologie/vault/internal/operatorproof"
	"github.com/tinkerologie/vault/internal/replication"
	"github.com/tinkerologie/vault/internal/restorerequest"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/ws"
)

// ServerConfig holds configuration options for the API server.
type ServerConfig struct {
	Addr      string
	TLSCert   string
	TLSKey    string
	ServerKey []byte // AES-256 key for sealing secrets at rest.
	Version   string // Application version injected at build time.
	Commit    string // Short git commit injected at build time.
	BuildDate string // Build date injected at build time.
	ReadOnly  bool   // When true, write endpoints return 403 (replica mode).
	// AllowedOrigins lists the exact browser origins that may call the API
	// cross-origin. Empty by default; those callers still need the API key.
	AllowedOrigins      []string
	CredentialDir       string       // durable directory containing vault.key
	RestoreRequestFlush func() error // synchronous durability barrier for request transitions
	RestoreRequestClock func() time.Time
	OperatorProof       *operatorproof.Verifier
	vmRestoreHost       func() (runner.VMRestoreHost, error)
	MigrationOptions    []migration.Option
	// IconCacheDir is where the daemon's background icon fetcher caches
	// remote container icons (#949). Empty on replicas and in tests.
	IconCacheDir string
	// DrillTargetJournalDir is the persistent directory for Drill Target
	// recovery records (#856): beside the database the daemon restores
	// from, never the RAM-backed working directory. Empty refuses drills
	// into a Drill Target.
	DrillTargetJournalDir string
	// DrillTargetJournalEarlier are directories earlier builds kept the
	// records in, still scanned at start-up.
	DrillTargetJournalEarlier []string
}

type Server struct {
	db                   *db.DB
	hub                  *ws.Hub
	runner               *runner.Runner
	drills               *drill.Service
	syncer               *replication.Syncer
	router               *chi.Mux
	config               ServerConfig
	schedReload          ScheduleReloader
	runStarted           atomic.Bool
	mcp                  *mcpserver.MCPServer
	assistantRevocations *db.AssistantRevocations
	restoreRequests      *restorerequest.Service
	timedReads           sync.WaitGroup

	// nextRunResolver looks up the next scheduled run time for a job.
	nextRunResolver func(jobID int64) (string, bool)

	settingsHandler *handlers.SettingsHandler
	browseHandler   *handlers.BrowseHandler
	jobHandler      *handlers.JobHandler
	// discoverHandler serves discovery; nil on a read-only replica.
	discoverHandler *handlers.DiscoverHandler
	// jobIntake is the Job Intake module shared by the REST and MCP
	// adapters; held here so late-bound hooks reach it too.
	jobIntake           *jobintake.Intake
	storageHandler      *handlers.StorageHandler
	replicationHandler  *handlers.ReplicationHandler
	anomalyHandler      *handlers.AnomalyHandler
	recoveryHandler     *handlers.RecoveryHandler
	mountHandler        *handlers.MountHandler
	mountMgr            *mount.Manager
	migrationService    *migration.Service
	migrationHandler    *handlers.MigrationHandler
	notificationHandler *handlers.NotificationHandler
	// deadMansSwitchHandler serves the Dead Man's Switch settings (#788).
	deadMansSwitchHandler *handlers.DeadMansSwitchHandler
	// ignoredItemsHandler manages Ignored Items excluded from protection tracking (#834).
	ignoredItemsHandler *handlers.IgnoredItemsHandler

	// configChangeHook is called after any handler mutates persistent
	// configuration. It flushes the DB to USB flash.
	configChangeHook handlers.ConfigChangeHook

	// preShutdownHook is called immediately upon SIGTERM, before the
	// runner drain begins. Used by the daemon to flush the DB snapshot
	// + USB backup so configuration is safely on flash even if the
	// rc.vault SIGKILL escalation fires during the drain window
	// (issue #108).
	preShutdownHook func()

	// startupDiagnostics is a snapshot of startup-time facts (pool
	// mount status, hybrid mode, configuration validation result).
	// Exposed via /api/v1/health so support can diagnose persistence
	// issues from a single endpoint (issue #108).
	startupDiagnostics *StartupDiagnostics
}

// StartupDiagnostics carries the facts daemon startup learned about
// the environment and database state at boot. Read-only after the
// daemon finishes initialisation; surfaced verbatim by /health.
type StartupDiagnostics struct {
	HybridMode       bool                     `json:"hybrid_mode"`
	DetectedPool     string                   `json:"detected_pool,omitempty"`
	PoolMounted      bool                     `json:"pool_mounted"`
	PoolRetryWaitMs  int64                    `json:"pool_retry_wait_ms"`
	RestorationInfo  *db.RestorationInfo      `json:"restoration,omitempty"`
	HasConfiguration bool                     `json:"has_configuration"`
	Configuration    *db.ConfigurationSummary `json:"configuration,omitempty"`
	UnraidBootKind   string                   `json:"unraid_boot_kind,omitempty"` // "flash" | "internal" | "unknown"
}

func NewServer(database *db.DB, cfg ServerConfig) *Server {
	s := &Server{
		db:     database,
		hub:    ws.NewHub(),
		config: cfg,
	}
	s.runner = runner.New(database, s.hub, cfg.ServerKey, cfg.vmRestoreHost)
	// Restore Drills (#793, ADR 0016): SQLite on the host, and the Docker
	// kinds (#794), which connect to Docker only when a drill needs it.
	s.drills = drill.NewService(database, s.runner, drill.Limits{},
		drill.AllKinds(openDumpDriller, database)...)
	s.drills.SetContainerReaper(reapDrillContainers)
	s.drills.SetDrillTargetRestorer(restoreInterruptedDrillTarget)
	s.drills.SetDrillTargetJournalDir(cfg.DrillTargetJournalDir, cfg.DrillTargetJournalEarlier...)
	s.mountMgr = mount.NewManager(database, s.hub, cfg.ServerKey)
	migOpts := make([]migration.Option, 0, len(cfg.MigrationOptions)+5)
	migOpts = append(migOpts,
		migration.WithBroadcaster(s.hub),
		migration.WithContainerLister(dockerContainerLister{}),
		migration.WithContainerLifecycle(dockerContainerLifecycle{}),
		migration.WithExecutionGate(runnerExecutionGate{runner: s.runner}),
		migration.WithScheduleReloader(func() error {
			if s.schedReload != nil {
				return s.schedReload()
			}
			return nil
		}),
	)
	migOpts = append(migOpts, cfg.MigrationOptions...)
	s.migrationService = migration.NewService(database, migOpts...)
	if !cfg.ReadOnly {
		dir := cfg.CredentialDir
		if dir == "" && database.Path() != ":memory:" {
			dir = filepath.Dir(database.Path())
		}
		s.assistantRevocations = db.LoadAssistantRevocations(dir)
		if !s.assistantRevocations.Ready() {
			log.Print("Warning: assistant key revocation ledger unavailable; refusing Assistant Keys")
		}
	}
	s.router = s.setupRoutes()
	return s
}

// ReconcileRestoreRequests applies overdue request expiry in daemon mode.
func (s *Server) ReconcileRestoreRequests(ctx context.Context) error {
	if s.restoreRequests == nil {
		return nil
	}
	return s.restoreRequests.ReconcileExpiry(ctx)
}

// ScheduleReloader is a function that reloads the scheduler after job changes.
type ScheduleReloader = func() error

// SetScheduleReloader sets the function called to reload the scheduler
// after job CRUD operations. Must be called before serving requests.
func (s *Server) SetScheduleReloader(fn ScheduleReloader) {
	s.schedReload = fn
}

// SetNextRunResolver sets the function used by job handlers to look up next run
// times. The router (and its job handler) is built in NewServer, before the
// daemon has a scheduler to wire, so propagate to the already-registered
// handler here — otherwise the /jobs/next-runs endpoints return empty.
func (s *Server) SetNextRunResolver(fn func(jobID int64) (string, bool)) {
	s.nextRunResolver = fn
	if s.jobHandler != nil {
		s.jobHandler.SetNextRunResolver(fn)
	}
}

// SetConfigChangeHook registers a function called after any handler mutates
// persistent configuration (jobs, storage, settings, replication). The hook
// is forwarded to each CRUD handler so every mutation endpoint can fire it
// (typically used by the daemon to flush the DB snapshot to USB flash).
func (s *Server) SetConfigChangeHook(fn handlers.ConfigChangeHook) {
	s.configChangeHook = fn
	if s.jobHandler != nil {
		s.jobHandler.SetConfigChangeHook(fn)
	}
	if s.jobIntake != nil {
		s.jobIntake.SetConfigChangeHook(fn)
	}
	if s.settingsHandler != nil {
		s.settingsHandler.SetConfigChangeHook(fn)
	}
	if s.storageHandler != nil {
		s.storageHandler.SetConfigChangeHook(fn)
	}
	if s.replicationHandler != nil {
		s.replicationHandler.SetConfigChangeHook(fn)
	}
	if s.recoveryHandler != nil {
		s.recoveryHandler.SetConfigChangeHook(fn)
	}
	if s.migrationHandler != nil {
		s.migrationHandler.SetConfigChangeHook(fn)
	}
	if s.notificationHandler != nil {
		s.notificationHandler.SetConfigChangeHook(fn)
	}
	if s.deadMansSwitchHandler != nil {
		s.deadMansSwitchHandler.SetConfigChangeHook(fn)
	}
	if s.ignoredItemsHandler != nil {
		s.ignoredItemsHandler.SetConfigChangeHook(fn)
	}
	if s.syncer != nil {
		s.syncer.SetConfigChangeHook(fn)
	}
}

// SetDeadMansSwitchReconfigure installs the callback that wakes the Global
// Dead Man's Switch loop after its settings change (#788).
func (s *Server) SetDeadMansSwitchReconfigure(fn func()) {
	if s.deadMansSwitchHandler != nil {
		s.deadMansSwitchHandler.SetReconfigure(fn)
	}
}

// SetPreShutdownHook registers a function called immediately on SIGTERM,
// before the runner drain. The daemon uses this to flush the DB snapshot
// and USB backup so configuration survives even when rc.vault escalates
// to SIGKILL during a long-running drain (issue #108). The hook runs
// synchronously in the runtime before draining; keep it under a few seconds.
func (s *Server) SetPreShutdownHook(fn func()) {
	s.preShutdownHook = fn
}

// SetStartupDiagnostics records boot-time persistence facts that the
// daemon learned during initialisation. Exposed via /api/v1/health so
// support can verify configuration survived an Unraid restart/upgrade
// without parsing the daemon log (issue #108).
func (s *Server) SetStartupDiagnostics(d *StartupDiagnostics) {
	s.startupDiagnostics = d
}

// SetHost sets what discovery lists, the stale-item scan checks job items
// against and the path audit offers as replacement paths, in place of the
// machine Vault runs on.
func (s *Server) SetHost(host handlers.Host) {
	if s.discoverHandler != nil {
		s.discoverHandler.SetHost(host)
	}
	if s.jobHandler != nil {
		s.jobHandler.SetHost(host)
	}
	if s.recoveryHandler != nil {
		s.recoveryHandler.SetHost(host)
	}
}

// Hub returns the WebSocket hub for external use (e.g., scheduler).
func (s *Server) Hub() *ws.Hub {
	return s.hub
}

// Runner returns the backup runner for external use (e.g., scheduler).
func (s *Server) Runner() *runner.Runner {
	return s.runner
}

// Drills returns the Restore Drill service, for daemon start-up recovery and
// the drill scheduler.
func (s *Server) Drills() *drill.Service {
	return s.drills
}

// MountManager returns the mount lifecycle manager.
func (s *Server) MountManager() *mount.Manager {
	return s.mountMgr
}

// SetReplicationSyncer sets the replication syncer for use by API handlers.
func (s *Server) SetReplicationSyncer(syncer *replication.Syncer) {
	s.syncer = syncer
	// A destination a sync binds is configuration, flushed like the rest.
	if syncer != nil && s.configChangeHook != nil {
		syncer.SetConfigChangeHook(s.configChangeHook)
	}
}

// Syncer returns the replication syncer for use by API handlers.
func (s *Server) Syncer() *replication.Syncer {
	return s.syncer
}

// SettingsHandler returns the settings handler for external configuration.
func (s *Server) SettingsHandler() *handlers.SettingsHandler {
	return s.settingsHandler
}

// BrowseHandler returns the browse handler for external configuration.
func (s *Server) BrowseHandler() *handlers.BrowseHandler {
	return s.browseHandler
}

// SetAnomalyEvaluator wires an anomaly.Evaluator into the anomaly handler
// so that Ack/AckBulk endpoints also broadcast WebSocket events. Called from
// daemon.go after buildAnomalyEvaluator returns a non-nil evaluator, during
// synchronous startup before StartWithContext, so no mutex is needed on the
// handler's acker field (matches the SetReplicationSyncer convention).
func (s *Server) SetAnomalyEvaluator(ev *anomaly.Evaluator) {
	if s.anomalyHandler != nil && ev != nil {
		s.anomalyHandler.SetEvaluator(ev)
	}
}

// CheckTLSPair rejects a half-configured TLS setup, which would otherwise fall
// back to plain HTTP. Callers run it before anything advertises the listener.
func CheckTLSPair(cert, key string) error {
	if (cert == "") != (key == "") {
		return errors.New("--tls-cert and --tls-key must be set together; refusing to fall back to plain HTTP")
	}
	return nil
}

// isLoopbackAddr reports whether a listen address only accepts local traffic.
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func respondJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		log.Printf("Warning: failed to write JSON response: %v", err)
	}
}

// dockerContainerLister adapts engine.ContainerHandler to migration.ContainerLister.
type dockerContainerLister struct{}

func (dockerContainerLister) ListContainers(_ context.Context) ([]migration.ContainerInfo, error) {
	h, err := engine.NewContainerHandler()
	if err != nil {
		return nil, err
	}
	items, err := h.ListItems()
	if err != nil {
		return nil, err
	}
	out := make([]migration.ContainerInfo, 0, len(items))
	for _, it := range items {
		id, _ := it.Settings["id"].(string)
		img, _ := it.Settings["image"].(string)
		state, _ := it.Settings["state"].(string)
		out = append(out, migration.ContainerInfo{
			Name:  it.Name,
			ID:    id,
			Image: img,
			State: state,
		})
	}
	return out, nil
}

// dockerContainerLifecycle adapts the Docker Engine client to migration.ContainerLifecycle.
type dockerContainerLifecycle struct{}

func (dockerContainerLifecycle) IsRunning(ctx context.Context, name string) (bool, bool, error) {
	cli, err := dockerclient.New(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		return false, false, err
	}
	defer cli.Close()
	res, err := cli.ContainerInspect(ctx, name, dockerclient.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return false, false, nil
		}
		return false, false, err
	}
	running := res.Container.State != nil && res.Container.State.Running
	return running, true, nil
}

func (dockerContainerLifecycle) Stop(ctx context.Context, name string) error {
	cli, err := dockerclient.New(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		return err
	}
	defer cli.Close()
	_, err = cli.ContainerStop(ctx, name, dockerclient.ContainerStopOptions{})
	return err
}

func (dockerContainerLifecycle) Start(ctx context.Context, name string) error {
	cli, err := dockerclient.New(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		return err
	}
	defer cli.Close()
	_, err = cli.ContainerStart(ctx, name, dockerclient.ContainerStartOptions{})
	return err
}

// runnerExecutionGate adapts *runner.Runner to migration.ExecutionGate so
// live in-place legacy restores serialize with native backups and restores.
type runnerExecutionGate struct {
	runner *runner.Runner
}

func (g runnerExecutionGate) Acquire(ctx context.Context) (func(), error) {
	if g.runner == nil {
		return func() {}, nil
	}
	return g.runner.AcquireExclusiveSlot(ctx)
}
