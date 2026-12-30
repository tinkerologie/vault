package api

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/go-chi/httprate"

	"github.com/tinkerologie/vault/internal/api/handlers"
	destintake "github.com/tinkerologie/vault/internal/destinations"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
	"github.com/tinkerologie/vault/internal/logx"
	mcpserver "github.com/tinkerologie/vault/internal/mcp"
	"github.com/tinkerologie/vault/internal/memlimit"
	"github.com/tinkerologie/vault/internal/release"
	"github.com/tinkerologie/vault/internal/replication"
	"github.com/tinkerologie/vault/internal/restorerequest"
	"github.com/tinkerologie/vault/web"
)

// keyByRemoteAddr rate-limits by the TCP peer address (r.RemoteAddr) — the
// exact behaviour of the now-deprecated httprate.LimitByIP/KeyByIP, made
// explicit. RemoteAddr is set by net/http and cannot be forged via request
// headers. The Vault daemon is reached either directly on the LAN or through
// Unraid's server-side proxy.php (whose requests the auth middleware already
// treats as local); it never sits behind an untrusted reverse proxy, so keying
// off RemoteAddr is the correct trust model here. CanonicalizeIP buckets IPv6
// clients by their /64.
func keyByRemoteAddr(r *http.Request) (string, error) {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	return httprate.CanonicalizeIP(ip), nil
}

// setEncryptionRatePerMinute limits POST /settings/encryption, which hashes the
// submitted passphrase with bcrypt (issue #564).
const setEncryptionRatePerMinute = 10

const (
	recoveryCatalogRoute  = "/recovery/catalog"
	restorePointsRoute    = "/recovery/restore-points"
	recoveryEvidenceRoute = restorePointsRoute + "/{rpid}/evidence"
	restoreRequestsRoute  = "/restore-requests"
	restoreRequestRoute   = restoreRequestsRoute + "/{id}"
	withdrawRequestRoute  = restoreRequestRoute + "/withdraw"
)

func assistantRouteGuard(router chi.Router) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if p := requestPrincipal(r); p.level == accessAssistant {
				path := chi.RouteContext(r.Context()).RoutePath
				pattern := router.Find(chi.NewRouteContext(), r.Method, path)
				switch pattern {
				case "/mcp", "/mcp/*":
					switch r.Method {
					case http.MethodGet, http.MethodPost, http.MethodDelete:
						next.ServeHTTP(w, r)
						return
					}
				case recoveryCatalogRoute, restorePointsRoute, recoveryEvidenceRoute:
					if r.Method == http.MethodGet {
						next.ServeHTTP(w, r)
						return
					}
				case restoreRequestsRoute, withdrawRequestRoute:
					if p.restoreGrant != "" && r.Method == http.MethodPost {
						next.ServeHTTP(w, r)
						return
					}
				case restoreRequestRoute:
					if p.restoreGrant != "" && r.Method == http.MethodGet {
						next.ServeHTTP(w, r)
						return
					}
				}
				respondJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed for this AI Agent Key"})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (s *Server) setupRoutes() *chi.Mux {
	r := chi.NewRouter()
	r.Use(QuietRequestLogger)
	r.Use(middleware.Recoverer)
	r.Use(middleware.Heartbeat("/ping"))
	r.Use(BodySizeLimit(maxRequestBodySize))
	r.Use(CompressResponses)
	validOrigins, invalidOrigins := parseAllowedOrigins(s.config.AllowedOrigins)
	if len(invalidOrigins) > 0 {
		// A count, not the values: a rejected entry can be a URL with a login in it.
		log.Printf("Warning: ignoring %d allowed origin(s): each must be an exact http(s)://host[:port]", len(invalidOrigins))
	}
	allowedOrigins := newOriginSet(validOrigins)
	s.hub.SetAllowedOrigins(validOrigins)
	r.Use(FrameAncestors(validOrigins))
	r.Use(middleware.SetHeader("X-Content-Type-Options", "nosniff"))

	// Answer Private Network Access preflights before cors.Handler writes the
	// preflight response, so Chrome/Brave don't block listed origins (issue #250).
	r.Use(PrivateNetworkAccess(allowedOrigins))
	r.Use(cors.Handler(cors.Options{
		// AllowOriginFunc rather than AllowedOrigins: go-chi/cors reads an empty
		// AllowedOrigins as "allow all", and empty is the default here.
		AllowOriginFunc: func(_ *http.Request, origin string) bool { return allowedOrigins.has(origin) },
		AllowedMethods:  []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		AllowedHeaders:  []string{"Content-Type", "X-API-Key"},
		MaxAge:          300,
	}))

	r.Route("/api/v1", func(r chi.Router) {
		// Every route below is denied by default; see APIKeyAuth and
		// TestRouteInventoryDeniesByDefault.
		r.Use(CrossOriginGuard(allowedOrigins))
		r.Use(APIKeyAuth(s.db, s.assistantRevocations))
		r.Use(assistantRouteGuard(r))

		// Settings handler is shared between public and authenticated routes.
		settingsH := handlers.NewSettingsHandler(s.db, s.config.ServerKey)
		s.settingsHandler = settingsH
		// One budget for every route that hands out vault.key (#451, #784), so
		// alternating between them gives no extra copies.
		serverKeyLimit := httprate.LimitBy(5, time.Minute, keyByRemoteAddr)
		settingsH.SetScheduleReloadHook(func() error {
			if s.schedReload != nil {
				return s.schedReload()
			}
			return nil
		})
		settingsH.SetLogLevelChangeHook(func(level string) {
			logx.SetLevelString(level)
		})
		settingsH.SetMemoryLimitChangeHook(memlimit.Apply)

		r.Get("/health", s.handleHealth)

		r.Get("/ws", s.hub.HandleWS)

		healthH := handlers.NewHealthHandler(s.db)
		healthH.SetReadOnly(s.config.ReadOnly)
		r.Get("/health/summary", healthH.Summary)

		// Release / About card endpoints. Always accessible (also in replica mode):
		// these are purely informational metadata, no DB writes.
		releaseCache := release.NewCache("", "tinkerologie/vault", time.Hour)
		releaseH := handlers.NewReleaseHandler(release.Raw(), releaseCache)
		r.Route("/release", func(r chi.Router) {
			r.Get("/changelog", releaseH.Changelog)
			r.Get("/latest", releaseH.Latest)
		})

		// The reloader is late-bound because routes are built before the
		// scheduler exists.
		reloadScheduler := func() error {
			if s.schedReload != nil {
				return s.schedReload()
			}
			return nil
		}
		// One Destination Intake, shared by REST and MCP. The hook is
		// late-bound: the daemon sets it after routes are built.
		configChanged := func() {
			if s.configChangeHook != nil {
				s.configChangeHook()
			}
		}
		destinations := destintake.New(s.db, s.runner, reloadScheduler, configChanged)
		storageH := handlers.NewStorageHandler(s.db, s.runner, s.config.ServerKey, destinations)
		s.storageHandler = storageH
		settingsH.SetMaintenanceLock(storageH.MaintenanceLock())
		storageH.SetScheduleReloadHook(reloadScheduler)
		r.Route("/storage", func(r chi.Router) {
			// Storage CRUD is allowed in replica mode — replicas need
			// storage destinations configured for replication targets.
			r.Get("/", storageH.List)
			r.Post("/", storageH.Create)
			r.Post("/test", storageH.TestConfig)
			// Read-only: Disaster Recovery Step 1 checks for deduplicated
			// backups before it saves its connection (#900).
			r.Post("/detect-dedup", storageH.DetectDedup)
			r.Get("/gdrive", storageH.GDriveStatus)
			r.Post("/gdrive/connect", storageH.GDriveConnect)
			r.Post("/gdrive/poll", storageH.GDrivePoll)
			r.Get("/{id}", storageH.Get)
			r.Put("/{id}", storageH.Update)
			r.With(guardReplicaFileCleanup(s.config.ReadOnly)).Delete("/{id}", storageH.Delete)
			r.Post("/{id}/test", storageH.TestConnection)
			r.With(ExtendWriteDeadline(handlers.StorageHealthCheckWriteTimeout)).Post("/{id}/health-check", storageH.HealthCheck)
			r.Post("/{id}/capacity-check", storageH.RefreshCapacity)
			r.With(guardReplica(s.config.ReadOnly)).Post("/{id}/breaker/close", storageH.CloseBreaker)
			r.Post("/{id}/scan-orphans", storageH.ScanOrphans)
			r.With(guardReplica(s.config.ReadOnly)).Post("/{id}/delete-orphans", storageH.DeleteOrphans)
			r.Get("/{id}/dedup-stats", storageH.GetDedupStats)
			r.With(guardReplica(s.config.ReadOnly)).Post("/{id}/gc", storageH.RunDedupGC)
			r.With(ExtendWriteDeadline(handlers.StorageImportWriteTimeout)).Post("/{id}/scan", storageH.Scan)
			r.With(guardReplica(s.config.ReadOnly), ExtendWriteDeadline(handlers.StorageImportWriteTimeout)).Post("/{id}/import", storageH.Import)
			// Restoring the DB is a full-config overwrite — blocked on
			// replicas like the other write endpoints (see path-remap).
			if s.config.ReadOnly {
				r.With(ReadOnlyGuard).Post("/{id}/restore-db", storageH.RestoreDB)
			} else {
				r.Post("/{id}/restore-db", storageH.RestoreDB)
			}
			// Re-seal dedup destinations with this server's key after a
			// recovery (#451). It rewrites repo.json, so replicas may not;
			// scrypt per destination needs more than the default deadline.
			rewrap := r.With(ExtendWriteDeadline(handlers.DedupRewrapWriteTimeout))
			if s.config.ReadOnly {
				rewrap = rewrap.With(ReadOnlyGuard)
			}
			rewrap.Post("/dedup-keys/rewrap", storageH.RewrapDedupKeys)
			r.Get("/{id}/db-backups", storageH.ListDBBackups)
			r.Get("/{id}/jobs", storageH.DependentJobs)
			r.Get("/{id}/list", storageH.ListFiles)
			r.Get("/{id}/files", storageH.DownloadFile)
		})

		browseH := handlers.NewBrowseHandler()
		s.browseHandler = browseH
		r.Get("/browse", browseH.List)
		r.Get("/path-exists", browseH.Exists)

		// One Job Intake module, shared by the REST handlers below and the
		// MCP adapter further down. Sharing the instance is what makes "REST
		// and MCP enforce the same policy" structural rather than a
		// convention a later caller can quietly break.
		intake := jobintake.New(s.db, s.runner, reloadScheduler, s.configChangeHook, browseH.ValidatePath)
		intake.SetEmptyingCheck(destinations.EmptyingFiles)
		s.jobIntake = intake

		jobH := handlers.NewJobHandler(s.db, s.runner, reloadScheduler, intake)
		jobH.SetReadOnly(s.config.ReadOnly)
		if !s.config.ReadOnly {
			// A replica serves no icons, so its items report none (#939).
			jobH.SetIconLocator(handlers.NewIconHandler(s.config.IconCacheDir))
		}
		s.jobHandler = jobH
		if s.nextRunResolver != nil {
			jobH.SetNextRunResolver(s.nextRunResolver)
		}

		mountH := handlers.NewMountHandler(s.mountMgr, s.db)
		s.mountHandler = mountH
		drillH := handlers.NewDrillHandler(s.db, s.drills)
		drillH.SetScheduleReload(reloadScheduler)
		// Late-bound: the daemon sets its flush hook after routes are built,
		// and SetConfigChangeHook does not reach this handler (#855).
		drillH.SetConfigChangeHook(func() {
			if s.configChangeHook != nil {
				s.configChangeHook()
			}
		})

		// Dead Man's Switch (#788): Global under /dead-mans-switch, per-Job
		// under /jobs/{id}. Test Pings reach operator-chosen monitors through
		// the outbound SSRF policy and are rate limited like channel tests.
		dmsH := handlers.NewDeadMansSwitchHandler(s.db, s.config.Version)
		s.deadMansSwitchHandler = dmsH
		dmsTestLimit := httprate.LimitBy(handlers.ChannelTestRatePerMinute, time.Minute, keyByRemoteAddr)

		r.Route("/jobs", func(r chi.Router) {
			if s.config.ReadOnly {
				r.Use(ReadOnlyGuard)
			}
			r.Get("/", jobH.List)
			r.Post("/", jobH.Create)
			r.Get("/next-runs", jobH.AllNextRuns)
			r.Get("/schedule-preview", jobH.SchedulePreview)
			r.Get("/{id}", jobH.Get)
			r.Put("/{id}", jobH.Update)
			r.Patch("/{id}", jobH.Patch)
			r.Delete("/{id}", jobH.Delete)
			r.Get("/{id}/history", jobH.GetHistory)
			r.Get("/{id}/restore-points", jobH.GetRestorePoints)
			r.Get("/{id}/retention-preview", jobH.RetentionPreview)
			r.Delete("/{id}/restore-points/{rpid}", jobH.DeleteRestorePoint)
			// Listing a large remote restore point can outlast the server-wide
			// write timeout (#449): extend this route's write deadline, and
			// bound the handler just inside it so a timeout still gets a reply.
			r.With(ExtendWriteDeadline(handlers.RestorePointContentsWriteTimeout)).Get("/{id}/restore-points/{rpid}/contents",
				s.trackTimedRead(jobH.RestorePointContents, handlers.RestorePointContentsHandlerTimeout, handlers.RestorePointContentsTimeoutBody))
			r.Post("/{id}/restore-points/{rpid}/preflight", jobH.RestorePointPreflight)
			r.Post("/{id}/restore-points/{rpid}/write-targets", jobH.RestorePointWriteTargets)
			r.Post("/{id}/restore-points/{rpid}/verify", jobH.VerifyRestorePoint)
			r.Get("/{id}/restore-points/{rpid}/verify-runs", jobH.ListRestorePointVerifyRuns)
			r.Get("/{id}/verify-runs/{vrid}", jobH.GetVerifyRun)
			// Restore Drills (#793). Replicas refuse the POSTs (ReadOnlyGuard);
			// AI Agent Keys are refused by default (assistantRouteGuard).
			r.Post("/{id}/drills", drillH.StartJobDrill)
			r.Post("/{id}/restore-points/{rpid}/drills", drillH.StartRestorePointDrill)
			r.Get("/{id}/drills", drillH.ListJobDrills)
			r.Get("/{id}/drills/{drid}", drillH.GetJobDrill)
			r.Post("/{id}/drills/{drid}/cancel", drillH.CancelJobDrill)
			r.Put("/{id}/drill-schedule", drillH.UpdateJobDrillSchedule)
			r.Post("/{id}/run", jobH.RunNow)
			r.Post("/{id}/cancel", jobH.Cancel)
			r.Post("/{id}/restore", jobH.Restore)
			r.Post("/{id}/restore-points/{rpid}/mount", mountH.MountRestorePoint)
			r.Get("/{id}/next-run", jobH.NextRun)
			r.Get("/{id}/stale-items", jobH.GetStaleItems)
			r.Post("/{id}/stale-items/remove", jobH.RemoveStaleItems)
			r.Delete("/{id}/items/{itemId}", jobH.DeleteJobItem)
			// Per-Job Dead Man's Switch (#788).
			r.Get("/{id}/dead-mans-switch", dmsH.GetJob)
			r.Put("/{id}/dead-mans-switch", dmsH.UpdateJob)
			r.Delete("/{id}/dead-mans-switch", dmsH.DeleteJob)
			r.With(dmsTestLimit).Post("/{id}/dead-mans-switch/test", dmsH.TestJob)
		})

		// Flash Drive Backup downloads (#797). They restore into private
		// staging, so a replica refuses them like any restore.
		flashH := handlers.NewFlashExportHandler(s.db, s.runner)
		r.Route("/restore-points/{id}", func(r chi.Router) {
			if s.config.ReadOnly {
				r.Use(ReadOnlyGuard)
			}
			long := r.With(ExtendWriteDeadline(handlers.FlashExportWriteTimeout))
			long.Post("/flash-zip", flashH.FlashZIP)
			long.Post("/flash-file", flashH.FlashFile)
		})

		r.Route("/mounts", func(r chi.Router) {
			if s.config.ReadOnly {
				r.Use(ReadOnlyGuard)
			}
			r.Get("/", mountH.List)
			r.Get("/{id}", mountH.Get)
			r.Post("/{id}/unmount", mountH.Unmount)
		})

		migrationH := handlers.NewMigrationHandler(s.migrationService)
		s.migrationHandler = migrationH
		r.Route("/migrations/appdata", func(r chi.Router) {
			if s.config.ReadOnly {
				r.Use(func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						respondJSON(w, http.StatusForbidden, map[string]string{"error": "this is a read-only replica"})
					})
				})
			}
			longMigration := r.With(ExtendWriteDeadline(10 * time.Minute))
			r.Get("/detect", migrationH.Detect)
			r.Get("/sessions", migrationH.ListSessions)
			longMigration.Post("/sessions/discover", migrationH.Discover)
			r.Get("/sessions/{id}", migrationH.GetSession)
			longMigration.Post("/sessions/{id}/refresh", migrationH.RefreshSession)
			r.Post("/sessions/{id}/cancel", migrationH.CancelOperation)
			longMigration.Post("/sessions/{id}/verify", migrationH.VerifySession)
			longMigration.Get("/sessions/{id}/artifacts/{artifactId}/contents", migrationH.BrowseArtifactContents)
			longMigration.Post("/sessions/{id}/artifacts/{artifactId}/restore", migrationH.RestoreArtifact)
			longMigration.Post("/sessions/{id}/artifacts/{artifactId}/inplace-plan", migrationH.BuildInPlacePlan)
			r.With(LocalOnly).Post("/sessions/{id}/artifacts/{artifactId}/inplace-approve", migrationH.ApproveInPlacePlan)
			longMigration.Post("/sessions/{id}/artifacts/{artifactId}/inplace-restore", migrationH.ExecuteInPlaceRestore)
			longMigration.Post("/sessions/{id}/import", migrationH.ImportSets)
			r.Post("/sessions/{id}/reconstruct", migrationH.Reconstruct)
			r.Post("/sessions/{id}/reviews/{reviewId}", migrationH.ResolveReview)
			r.Post("/sessions/{id}/complete", migrationH.CompleteSession)
			r.Delete("/imported-history/{jobId}", migrationH.RemoveImportedHistory)
			longMigration.Post("/repair/scan", migrationH.ScanPreviousImports)
			longMigration.Post("/repair/apply", migrationH.ApplyPreviousImportRepair)
		})

		r.Get("/runner/status", jobH.RunnerStatus)

		r.Route("/queue", func(r chi.Router) {
			if s.config.ReadOnly {
				r.Use(ReadOnlyGuard)
			}
			r.Post("/{id}/cancel", jobH.CancelQueueEntry)
		})

		runlogH := handlers.NewRunLogHandler(s.db)
		// Static /runs/logs wins over /runs/{runId} in chi, so the batch
		// tail (#915) never reads "logs" as a run id.
		r.Get("/runs/logs", runlogH.ListBatch)
		r.Get("/runs/{runId}", runlogH.Get)
		r.Get("/runs/{runId}/logs", runlogH.List)
		runAckH := handlers.NewRunAckHandler(s.db, s.runner)
		r.With(guardReplica(s.config.ReadOnly)).Post("/runs/ack", runAckH.Acknowledge)

		r.Route("/settings", func(r chi.Router) {
			if s.config.ReadOnly {
				r.Use(ReadOnlyGuard)
			}
			r.Get("/", settingsH.List)
			r.Put("/", settingsH.Update)
			r.Get("/encryption", settingsH.GetEncryptionStatus)
			r.With(httprate.LimitBy(setEncryptionRatePerMinute, time.Minute, keyByRemoteAddr)).Post("/encryption", settingsH.SetEncryption)
			r.With(httprate.LimitBy(10, time.Minute, keyByRemoteAddr)).Post("/encryption/verify", settingsH.VerifyEncryption)
			r.With(LocalOnly).Get("/encryption/passphrase", settingsH.GetEncryptionPassphrase)
			// Recovery copy of vault.key (#451): as sensitive as the API key,
			// so it gets the same rate limit.
			r.With(LocalOnly, serverKeyLimit).Get("/server-key", settingsH.GetServerKey)
			r.With(LocalOnly, httprate.LimitBy(5, time.Minute, keyByRemoteAddr)).Post("/server-key/acknowledge", settingsH.AcknowledgeServerKey)
			r.Get("/staging", settingsH.GetStagingInfo)
			r.Put("/staging", settingsH.SetStagingOverride)
			r.Get("/appdata", settingsH.GetAppdataPath)
			r.Put("/appdata", settingsH.SetAppdataPath)
			r.Get("/database", settingsH.GetDatabaseInfo)
			r.Put("/database", settingsH.SetSnapshotPath)
			r.Get("/diagnostics", settingsH.GetDiagnostics)
			r.Get("/runtime", settingsH.GetRuntime)
		})

		// Notification Channels (ADR 0015). Test sends reach operator-chosen
		// endpoints through the outbound SSRF policy, and are rate limited.
		notifyH := handlers.NewNotificationHandler(s.db)
		s.notificationHandler = notifyH
		r.Route("/notifications", func(r chi.Router) {
			if s.config.ReadOnly {
				r.Use(ReadOnlyGuard)
			}
			testLimit := httprate.LimitBy(handlers.ChannelTestRatePerMinute, time.Minute, keyByRemoteAddr)
			r.Get("/events", notifyH.Events)
			r.Get("/channels", notifyH.List)
			r.Post("/channels", notifyH.Create)
			r.With(testLimit).Post("/channels/test", notifyH.TestDraft)
			r.Get("/channels/{id}", notifyH.Get)
			r.Put("/channels/{id}", notifyH.Update)
			r.Delete("/channels/{id}", notifyH.Delete)
			r.With(testLimit).Post("/channels/{id}/test", notifyH.TestSaved)
		})

		r.Route("/dead-mans-switch", func(r chi.Router) {
			if s.config.ReadOnly {
				r.Use(ReadOnlyGuard)
			}
			r.Get("/", dmsH.GetGlobal)
			r.Put("/", dmsH.UpdateGlobal)
			r.With(dmsTestLimit).Post("/test", dmsH.TestGlobal)
		})

		// Ignored Items (#834): containers and VMs excluded from backup
		// protection tracking and auto_include_containers.
		ignoredItemsH := handlers.NewIgnoredItemsHandler(s.db, s.runner)
		s.ignoredItemsHandler = ignoredItemsH
		r.Route("/ignored-items", func(r chi.Router) {
			if s.config.ReadOnly {
				r.Use(ReadOnlyGuard)
			}
			r.Get("/", ignoredItemsH.List)
			r.Post("/", ignoredItemsH.Add)
			r.Delete("/{type}/{name}", ignoredItemsH.Delete)
		})

		// API key management sits outside /settings so a replica can use it: a
		// read-only replica still needs a key before anything remote can reach it.
		r.Route("/settings/api-key", func(r chi.Router) {
			r.Get("/", settingsH.GetAPIKeyStatus)
			r.With(LocalOnly, httprate.LimitBy(5, time.Minute, keyByRemoteAddr)).Post("/generate", settingsH.GenerateAPIKey)
			r.With(LocalOnly).Get("/key", settingsH.GetAPIKey)
			r.With(LocalOnly, httprate.LimitBy(5, time.Minute, keyByRemoteAddr)).Post("/rotate", settingsH.RotateAPIKey)
			r.With(LocalOnly).Delete("/", settingsH.RevokeAPIKey)
		})

		activityH := handlers.NewActivityHandler(s.db)
		r.Route("/activity", func(r chi.Router) {
			r.Get("/", activityH.List)
			r.Get("/count", activityH.Count)
			r.With(guardReplica(s.config.ReadOnly)).Delete("/", activityH.Purge)
		})

		historyH := handlers.NewHistoryHandler(s.db)
		r.Get("/history", historyH.List)
		r.With(guardReplica(s.config.ReadOnly)).Delete("/history", historyH.Purge)
		r.Get("/history/trend", historyH.Trend)

		// Discovery endpoints are only relevant in daemon mode.
		if !s.config.ReadOnly {
			iconH := handlers.NewIconHandler(s.config.IconCacheDir)
			discoverH := handlers.NewDiscoverHandler(s.db)
			discoverH.SetIconLocator(iconH)
			s.discoverHandler = discoverH
			r.Get("/containers", discoverH.ListContainers)
			r.Get("/containers/{name}/mounts", discoverH.ContainerMounts)
			r.Get("/vms", discoverH.ListVMs)
			r.Get("/folders", discoverH.ListFolders)
			r.Get("/plugins", discoverH.ListPlugins)
			r.Get("/zfs", discoverH.ListZFSDatasets)

			r.Get("/icons/{type}/{name}", iconH.GetIcon)
		}

		presetsH := handlers.NewPresetsHandler()
		r.Get("/presets/exclusions", presetsH.GetExclusions)
		r.Get("/presets/flash", presetsH.GetFlash)

		// One path for changes to Replication Sources, shared by REST and MCP.
		sources := replication.NewSources(s.db, s.runner, reloadScheduler, configChanged)
		replH := handlers.NewReplicationHandler(s.db, s.Syncer, s.config.ServerKey, sources)
		s.replicationHandler = replH
		r.Route("/replication", func(r chi.Router) {
			r.Get("/", replH.List)
			r.Post("/", replH.Create)
			r.Post("/test-url", replH.TestURL)
			r.Get("/{id}", replH.Get)
			r.Put("/{id}", replH.Update)
			// A replica's job is to receive, so it keeps the routes that set up
			// and run its sources. Deleting one drops its restore point records.
			r.With(guardReplica(s.config.ReadOnly)).Delete("/{id}", replH.Delete)
			r.Post("/{id}/test", replH.TestConnection)
			r.Post("/{id}/sync", replH.SyncNow)
			r.Get("/{id}/jobs", replH.ListReplicatedJobs)
		})

		anomalyH := handlers.NewAnomalyHandler(s.db)
		s.anomalyHandler = anomalyH
		r.Route("/anomalies", func(r chi.Router) {
			r.Get("/", anomalyH.List)
			r.With(guardReplica(s.config.ReadOnly)).Post("/ack-bulk", anomalyH.AckBulk)
			r.Get("/{id}", anomalyH.Get)
			r.With(guardReplica(s.config.ReadOnly)).Post("/{id}/ack", anomalyH.Ack)
		})
		r.Get("/jobs/{id}/baseline", anomalyH.GetBaseline)
		r.Get("/destinations/{id}/capacity-trajectory", anomalyH.GetTrajectory)

		recoveryH := handlers.NewRecoveryHandler(s.db, s.config.Version, destinations)
		s.recoveryHandler = recoveryH
		// Share the restore lifecycle lock: a path remap must never commit
		// while restore-db is swapping the database file out from under it.
		recoveryH.SetMaintenanceLock(storageH.MaintenanceLock())
		r.Get("/recovery/plan", recoveryH.GetPlan)
		r.Get("/recovery/drills", drillH.RecoveryDrills)
		// Drill Targets (#856): replicas refuse changes; AI Agent Keys are
		// refused by default (assistantRouteGuard).
		if !s.config.ReadOnly {
			drillH.SetDrillTargetChecker(checkDrillTarget)
			drillH.SetDrillTargetLister(listDrillTargetCandidates)
		}
		r.With(ExtendWriteDeadline(handlers.DrillTargetWriteTimeout)).Get("/recovery/drill-targets/candidates", drillH.DrillTargetCandidates)
		r.With(guardReplica(s.config.ReadOnly), ExtendWriteDeadline(handlers.DrillTargetWriteTimeout)).Post("/recovery/drill-targets", drillH.AddDrillTarget)
		r.With(guardReplica(s.config.ReadOnly)).Delete("/recovery/drill-targets/{id}", drillH.DeleteDrillTarget)
		// Disaster Recovery Kit (#784): vault.key only from the host, within
		// the Server Key budget. Replicas don't record exports.
		kitH := handlers.NewRecoveryKitHandler(s.db, s.config.Version, s.config.ServerKey)
		r.With(guardReplica(s.config.ReadOnly), serverKeyGuard(LocalOnly, serverKeyLimit)).Post("/recovery/kit", kitH.Export)
		r.Get("/recovery/path-audit", recoveryH.PathAudit)
		if s.config.ReadOnly {
			r.With(ReadOnlyGuard).Post("/recovery/path-remap", recoveryH.PathRemap)
		} else {
			r.Post("/recovery/path-remap", recoveryH.PathRemap)
		}

		// AI Agent Keys and MCP are available in daemon mode.
		if !s.config.ReadOnly {
			r.Get(recoveryCatalogRoute, recoveryH.Catalog)
			r.Get(restorePointsRoute, recoveryH.FindRestorePoints)
			r.Get(recoveryEvidenceRoute, recoveryH.GetRecoveryEvidence)
			assistantKeys := handlers.NewAssistantKeyHandler(s.db, s.assistantRevocations, storageH.MaintenanceLock(), func() {
				if s.configChangeHook != nil {
					s.configChangeHook()
				}
			})
			r.Get("/settings/assistant-keys", assistantKeys.List)
			r.With(LocalOnly, httprate.LimitBy(5, time.Minute, keyByRemoteAddr)).Post("/settings/assistant-keys", assistantKeys.Create)
			r.With(LocalOnly).Delete("/settings/assistant-keys/{id}", assistantKeys.Revoke)
			r.With(LocalOnly).Patch("/settings/assistant-keys/{id}", assistantKeys.SetRestoreRequest)
			s.restoreRequests = restorerequest.New(s.db, s.assistantRevocations, storageH.MaintenanceLock(),
				s.runner, s.config.RestoreRequestFlush, s.config.RestoreRequestClock)
			requests := handlers.NewRestoreRequestHandler(s.restoreRequests, s.config.OperatorProof)
			r.Post(restoreRequestsRoute, requests.Submit)
			r.Get(restoreRequestsRoute, requests.List)
			r.Get(restoreRequestRoute, requests.Get)
			r.Post(withdrawRequestRoute, requests.Withdraw)
			r.With(LocalOnly, ExtendWriteDeadline(handlers.RestoreApprovalWriteTimeout)).Post(restoreRequestRoute+"/approve", requests.Approve)
			r.With(LocalOnly, ExtendWriteDeadline(handlers.RestoreApprovalWriteTimeout)).Post(restoreRequestRoute+"/review", requests.ReviewMetadata)
			r.With(LocalOnly).Post("/restore-runs/{runID}/stop", requests.StopRun)
			s.mcp = mcpserver.New(s.db, s.runner, intake, destinations, sources, mcpserver.Config{
				Version: s.config.Version, ReadOnly: s.config.ReadOnly, RestoreRequests: s.restoreRequests,
			})
			assistantKeys.SetRevokeHook(s.mcp.CloseAssistant)
			adminMCP := s.mcp.HTTPHandler()
			mcpHandler := func(w http.ResponseWriter, r *http.Request) {
				p := requestPrincipal(r)
				if p.level == accessAssistant {
					s.mcp.ServeAssistant(w, r, p.assistantID, p.assistantDigest, p.restoreGrant, func() bool {
						key, err := s.db.FindAssistantKey(r.Context(), p.assistantDigest)
						if err != nil || key.ID != p.assistantID || !s.assistantRevocations.Permits(p.assistantDigest) {
							return false
						}
						currentGrant := ""
						if s.assistantRevocations.PermitsRestoreRequests(key) {
							currentGrant = key.RestoreGrant
						}
						return currentGrant == p.restoreGrant
					})
					return
				}
				ctx := r.Context()
				requester := restorerequest.PrincipalFrom(ctx)
				switch p.level {
				case accessAPIKey:
					requester.LegacyMCP = restorerequest.LegacyMCPAPIKey
				case accessLocal:
					requester.LegacyMCP = restorerequest.LegacyMCPLocal
				}
				adminMCP.ServeHTTP(w, r.WithContext(restorerequest.WithPrincipal(ctx, requester)))
			}
			r.HandleFunc("/mcp", mcpHandler)
			r.HandleFunc("/mcp/*", mcpHandler)
		}
	})

	// Serve embedded SPA — static files and SPA catch-all for client-side routing.
	distFS, err := fs.Sub(web.Dist, "dist")
	if err != nil {
		panic("failed to create sub filesystem for web dist: " + err.Error())
	}
	fileServer := http.FileServer(http.FS(distFS))

	// Prepare runtime config injection so the SPA respects Unraid settings
	// (e.g., 12h / 24h time format) even when accessed directly on the daemon port.
	injectedIndex := buildInjectedIndex(distFS)

	r.Get("/*", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		// Try to serve the file directly (css, js, images, etc.).
		if path != "" {
			if f, err := distFS.Open(path); err == nil {
				_ = f.Close()
				// Vite emits content-hashed filenames under /assets, so those
				// bytes can never change identity — cache them hard. Anything
				// else keeps the conservative revalidate policy below.
				if strings.HasPrefix(path, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				} else {
					w.Header().Set("Cache-Control", "no-cache")
				}
				fileServer.ServeHTTP(w, r)
				return
			}
		}
		// Fall back to injected index.html for SPA client-side routing.
		//
		// index.html must never be cached: it is the only document that names
		// the current content-hashed bundle. Served without cache headers the
		// browser applied heuristic caching and kept loading the PREVIOUS
		// bundle after a plugin upgrade, so users ran stale UI against a new
		// API until they manually hard-refreshed.
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(injectedIndex)
	})

	return r
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	mode := "daemon"
	if s.config.ReadOnly {
		mode = "replica"
	}
	resp := map[string]any{
		"status":     "ok",
		"version":    s.config.Version,
		"commit":     s.config.Commit,
		"build_date": s.config.BuildDate,
		"mode":       mode,
	}
	// Surface boot-time persistence diagnostics so operators (and
	// `make verify`) can confirm at a glance whether configuration
	// survived a restart or upgrade. Field is omitted entirely when
	// the daemon hasn't recorded any startup info yet (defensive —
	// in normal operation it's always set during daemon.RunE).
	if s.startupDiagnostics != nil {
		resp["startup"] = s.startupDiagnostics
	}
	respondJSON(w, http.StatusOK, resp)
}

// buildInjectedIndex reads index.html from the embedded SPA filesystem and
// injects a runtime config script tag so the SPA can detect Unraid settings
// (e.g., time format) even when accessed directly on the daemon port.
func buildInjectedIndex(distFS fs.FS) []byte {
	raw, err := fs.ReadFile(distFS, "index.html")
	if err != nil {
		return raw // serve as-is if read fails
	}

	cfg := map[string]string{
		"mode":       "direct",
		"timeFormat": detectUnraidTimeFormat(),
	}
	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		return raw
	}
	script := fmt.Sprintf("<script>window.__VAULT_RUNTIME_CONFIG__=%s;</script>", cfgJSON)

	html := strings.Replace(string(raw), "</head>", script+"\n</head>", 1)
	return []byte(html)
}

// detectUnraidTimeFormat reads Unraid's display time preference from
// /boot/config/plugins/dynamix/dynamix.cfg. Returns "24h", "12h", or "auto".
func detectUnraidTimeFormat() string {
	const cfgPath = "/boot/config/plugins/dynamix/dynamix.cfg"
	return detectTimeFormatFromPath(cfgPath)
}

// detectTimeFormatFromPath reads a dynamix.cfg INI file and returns the time
// format preference. Extracted for testability.
func detectTimeFormatFromPath(path string) string {
	data, err := os.ReadFile(path) // #nosec G304 //nolint:gosec // path is a hardcoded constant from detectUnraidTimeFormat
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("Warning: could not read Unraid time-format config %q: %v — falling back to \"auto\"", path, err)
		}
		return "auto"
	}
	return parseTimeFormatINI(string(data))
}

// parseTimeFormatINI parses Unraid dynamix.cfg INI content and returns the
// time format: "24h", "12h", or "auto" if not determinable.
// It checks [display][time] first, then falls back to [notify][time].
// Unraid 7.x stores the user-facing time format in [notify][time] while
// [display][date] uses strftime-style "%c" (locale-dependent).
func parseTimeFormatINI(content string) string {
	sections := map[string]map[string]string{}
	currentSection := ""
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			currentSection = line[1 : len(line)-1]
			if sections[currentSection] == nil {
				sections[currentSection] = map[string]string{}
			}
			continue
		}
		if currentSection != "" {
			if k, v, ok := strings.Cut(line, "="); ok {
				sections[currentSection][strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
			}
		}
	}

	// Check [display][time] first, then fall back to [notify][time].
	timeFmt := sections["display"]["time"]
	if timeFmt == "" {
		timeFmt = sections["notify"]["time"]
	}
	if timeFmt == "" {
		return "auto"
	}

	// PHP date format: H or G = 24-hour clock.
	if strings.ContainsAny(timeFmt, "HG") {
		return "24h"
	}
	return "12h"
}
