package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/tinkerologie/vault/internal/anomaly"
	"github.com/tinkerologie/vault/internal/api"
	"github.com/tinkerologie/vault/internal/api/handlers"
	"github.com/tinkerologie/vault/internal/config"
	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/diagnostics"
	"github.com/tinkerologie/vault/internal/dms"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/drillops"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/logbuf"
	"github.com/tinkerologie/vault/internal/logx"
	"github.com/tinkerologie/vault/internal/memlimit"
	"github.com/tinkerologie/vault/internal/notify"
	"github.com/tinkerologie/vault/internal/operatorproof"
	"github.com/tinkerologie/vault/internal/outbound"
	"github.com/tinkerologie/vault/internal/replication"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/safepath"
	"github.com/tinkerologie/vault/internal/scheduler"
	"github.com/tinkerologie/vault/internal/snapresume"
	"github.com/tinkerologie/vault/internal/storage"
	"github.com/tinkerologie/vault/internal/tempdir"
	"github.com/tinkerologie/vault/internal/unraid"
)

// daemonLogBufferBytes caps the in-memory log ring used by the
// diagnostics bundle. 1 MiB ≈ the last few thousand log lines — enough
// to cover a typical multi-job nightly run end-to-end while staying
// well under the daemon's RSS budget. Sized once at package level so
// tests can override via the unexported var if needed.
const daemonLogBufferBytes = 1 << 20

var hybridWorkingDir = "/var/local/vault"

// Test seams. Production values are fixed; tests override them to exercise
// daemon startup without real Unraid paths, wall-clock waits, or OS signals.
var (
	daemonUSBBackupPath   = "/boot/config/plugins/vault/vault.db.backup"
	poolDetectionSleep    = time.Sleep
	shutdownNotifyContext = signal.NotifyContext
	daemonStartHeartbeat  = func(ctx context.Context, path, version string) func() {
		heartbeatCtx, cancel := context.WithCancel(ctx)
		hb := runner.NewHeartbeat(path, version, 30*time.Second)
		done := hb.Start(heartbeatCtx)
		return func() {
			cancel()
			<-done
		}
	}
	bootKindMountInfo = "/proc/self/mountinfo"
)

var daemonCmd = &cobra.Command{
	Use:   "daemon",
	Short: "Start the Vault daemon (API server + scheduler)",
	RunE: func(cmd *cobra.Command, args []string) error {
		dbPath, _ := cmd.Flags().GetString("db")
		addr, _ := cmd.Flags().GetString("addr")
		tlsCert, _ := cmd.Flags().GetString("tls-cert")
		tlsKey, _ := cmd.Flags().GetString("tls-key")
		mdns, _ := cmd.Flags().GetBool("mdns")
		if err := api.CheckTLSPair(tlsCert, tlsKey); err != nil {
			return err
		}
		allowedOrigins, _ := cmd.Flags().GetStringSlice("allowed-origin")

		// Tee the standard logger into an in-memory ring buffer so the
		// diagnostics bundle can include the last ~1 MiB of daemon log
		// output. Wired here at the very top of RunE so every
		// subsequent log.Printf is captured, including pool-discovery
		// and DB-restoration messages that are critical for support
		// reports. The ring buffer write path is always-nil-safe and
		// the original stderr destination is preserved.
		logRing := logbuf.New(daemonLogBufferBytes)
		logx.Setup(io.MultiWriter(os.Stderr, logRing))

		releaseLock, err := holdMaintenanceLock(cmd)
		if err != nil {
			return err
		}
		defer releaseLock()

		// Hybrid mode detection: if a pool drive is mounted, use a RAM-backed
		// working database with periodic snapshots to the pool drive. This
		// avoids USB flash wear from SQLite WAL writes.
		usbBackupPath := daemonUSBBackupPath

		var (
			hybridMode      bool
			snapshotPath    string
			snapshotMgr     *db.SnapshotManager
			actualDBPath    = dbPath
			detectedPool    string
			defaultSnapPath string
		)

		// Determine the vault.cfg path (same directory as the DB flag) and read
		// the boot-time USB shadow preference before any candidate selection.
		cfgPath := filepath.Join(filepath.Dir(dbPath), "vault.cfg")
		usbBackupEnabled := config.ReadUSBBackupEnabled(cfgPath)
		effectiveUSBBackupPath := ""
		if usbBackupEnabled {
			effectiveUSBBackupPath = usbBackupPath
		}

		// Pool detection with retry — Unraid's boot sequence can launch
		// plugins before the array/pool drives are fully mounted. Without
		// a retry window, the daemon falls through to boot-device-direct
		// mode for its entire lifetime (and on the first start after a
		// hybrid-migrated install, the primary DB has already been
		// renamed to vault.db.backup, so a fresh empty schema is created
		// and configuration appears lost — issue #108). Wait up to 30 s
		// for a pool to appear mounted before giving up.
		const (
			poolDetectionMaxAttempts = 15
			poolDetectionInterval    = 2 * time.Second
		)
		poolRetryStart := time.Now()
		for attempt := 1; attempt <= poolDetectionMaxAttempts; attempt++ {
			detectedPool = unraid.PreferredPool()
			if detectedPool != "" && unraid.IsMountedPool(detectedPool) {
				if attempt > 1 {
					log.Printf("Pool %s became available after %v (attempt %d/%d)",
						detectedPool,
						time.Duration(attempt-1)*poolDetectionInterval,
						attempt, poolDetectionMaxAttempts)
				}
				break
			}
			if attempt == 1 {
				log.Printf("No mounted pool detected yet, waiting up to %v for array startup...",
					time.Duration(poolDetectionMaxAttempts)*poolDetectionInterval)
			}
			if attempt < poolDetectionMaxAttempts {
				poolDetectionSleep(poolDetectionInterval)
			}
		}
		poolRetryWait := time.Since(poolRetryStart)

		// Log final discovered-pools state — helps diagnose "No cache
		// drive detected" reports where a pool exists under /mnt/ but
		// isn't mounted (issue #69).
		if pools := unraid.DiscoverPools(); len(pools) > 0 {
			for _, p := range pools {
				if unraid.IsMountedPool(p) {
					log.Printf("Discovered pool: %s (mounted)", p)
				} else {
					log.Printf("Discovered pool: %s (NOT mounted)", p)
				}
			}
		}
		if detectedPool != "" {
			defaultSnapPath = filepath.Join(detectedPool, ".vault", "vault.db")
			cacheState := checkCacheMount(detectedPool)
			switch cacheState {
			case cacheMounted:
				hybridMode = true
				log.Printf("Pool drive detected and mounted at %s", detectedPool)
			case cacheEmptyNotMounted:
				log.Printf("Warning: %s exists but appears unmounted — the array may not be started yet", detectedPool)
				log.Println("Warning: falling back to USB-direct mode with degraded persistence")
			case cacheNotExist:
				log.Printf("Warning: pool %s not accessible — database writes go directly to USB flash (increased wear)", detectedPool)
			}
		} else {
			log.Println("Warning: no pool drive detected — database writes go directly to USB flash (increased wear)")
		}

		// usbStartedEmpty is set when a USB-direct boot has no earlier copy to
		// open, so db.Open creates an empty database. The mark it leaves lets
		// the next hybrid boot tell that database from one emptied on purpose.
		usbStartedEmpty := false
		if hybridMode {
			workingDir := hybridWorkingDir
			if err := os.MkdirAll(workingDir, 0o750); err != nil {
				return fmt.Errorf("creating hybrid working directory: %w", err)
			}
			actualDBPath = filepath.Join(workingDir, "vault.db")

			// Read the snapshot path from vault.cfg BEFORE any restoration.
			// This resolves the chicken-and-egg problem where the snapshot_path_override
			// setting is stored inside the database that hasn't been restored yet.
			snapshotPath = snapshotPathFromCfg(cfgPath, defaultSnapPath)

			// First-run migration: if the USB DB exists and no snapshot exists
			// yet, copy the USB DB to the snapshot path so it becomes the seed.
			if _, usbErr := os.Stat(dbPath); usbErr == nil {
				if _, snapErr := os.Stat(snapshotPath); os.IsNotExist(snapErr) {
					if err := seedSnapshotFromUSB(dbPath, snapshotPath, defaultSnapPath, cfgPath); err != nil {
						return err
					}
				}
			}

			log.Printf("Hybrid mode: working DB at %s, snapshots at %s", actualDBPath, snapshotPath)
		} else {
			// Non-hybrid (USB-direct) restoration fallback. If the
			// primary DB at /boot/.../vault.db is missing — typical
			// after a hybrid-mode first-run migration retired it — but the USB
			// safety-net backup exists and USB shadow backups are enabled, copy
			// it back into place BEFORE db.Open creates a fresh empty schema.
			// When USB_BACKUP_ENABLED=false, do not promote leftover shadow
			// artifacts; keep the live USB database available directly.
			primaryExists := false
			if fi, err := os.Stat(actualDBPath); err == nil && fi.Size() > 0 {
				primaryExists = true
			}
			backupExists := false
			var backupSize int64
			if effectiveUSBBackupPath != "" {
				if fi, err := os.Stat(effectiveUSBBackupPath); err == nil && fi.Size() > 0 {
					backupExists = true
					backupSize = fi.Size()
				}
			}
			if !primaryExists && backupExists {
				log.Printf("Non-hybrid mode: primary DB %s missing or empty; restoring from USB backup %s (%d bytes)",
					actualDBPath, effectiveUSBBackupPath, backupSize)
				if err := restoreUSBPrimaryFromBackup(effectiveUSBBackupPath, actualDBPath); err != nil {
					log.Printf("Warning: USB backup restore failed: %v — daemon will start with a fresh database", err)
					usbStartedEmpty = true
				} else {
					log.Printf("Configuration restored from USB backup at %s", effectiveUSBBackupPath)
				}
			} else if primaryExists && backupExists &&
				newestDBMtime(effectiveUSBBackupPath) > newestDBMtime(actualDBPath) {
				// A leftover live DB from an older USB-direct session must not
				// shadow a newer USB backup: serving it would run this session
				// on stale configuration, and its mtime would advance as the
				// daemon writes, letting stale state outrank newer snapshots
				// on the next hybrid boot (issue #241 review).
				log.Printf("Non-hybrid mode: USB backup %s is newer than live DB %s; restoring from backup",
					effectiveUSBBackupPath, actualDBPath)
				if err := restoreUSBPrimaryFromBackup(effectiveUSBBackupPath, actualDBPath); err != nil {
					log.Printf("Warning: USB backup restore failed: %v — continuing with existing live DB", err)
				}
			} else if !primaryExists && !backupExists {
				log.Printf("Warning: neither primary DB nor USB backup found — daemon will start with a fresh database (configuration will need to be reconfigured)")
				usbStartedEmpty = true
			}
		}

		var (
			database  *db.DB
			dedupPath string
		)
		if hybridMode {
			// Keep initial pre-restoration handle cache-free; dedup.db is opened
			// and any legacy rows are migrated only after restoreWithFallback
			// selects and restores the authoritative vault.db.
			database, err = db.OpenWithoutDedup(actualDBPath)
		} else {
			if mkErr := os.MkdirAll(hybridWorkingDir, 0o750); mkErr != nil {
				return fmt.Errorf("creating dedup working directory: %w", mkErr)
			}
			dedupPath, err = db.ResolveDedupDBPath("", hybridWorkingDir)
			if err != nil {
				return fmt.Errorf("resolving dedup database path: %w", err)
			}
			database, err = db.OpenWithOptions(actualDBPath, db.OpenOptions{DedupPath: dedupPath})
		}
		if err != nil {
			return err
		}
		defer func() { _ = database.Close() }() // #nosec G104 — best-effort close at shutdown
		if !hybridMode {
			reconcileLastDedupDBPath(database)
			markAutoCreatedEmpty(database, usbStartedEmpty)
		}

		// The closure reads database when called: hybrid mode replaces it below.
		storage.SetHostKeyPinner(durableHostKeyPinner(func() *db.DB { return database }, func() error {
			if snapshotMgr == nil {
				return nil
			}
			return snapshotMgr.SaveSnapshotAndUSBBackup()
		}))

		// In hybrid mode, attempt restoration using a fallback chain.
		if hybridMode {
			snapshotAuth, err := loadSnapshotAuth(dbPath, cfgPath)
			if err != nil {
				return err
			}
			snapshotMgr = db.NewSnapshotManager(database, snapshotPath, defaultSnapPath)
			snapshotMgr.SetSnapshotAuth(snapshotAuth)
			restorationInfo := restoreWithFallback(snapshotMgr, snapshotPath, defaultSnapPath, dbPath, effectiveUSBBackupPath)
			snapshotMgr.SetRestorationInfo(restorationInfo)
			log.Printf("Database restoration: source=%s, path=%s (%s)",
				restorationInfo.Source, restorationInfo.Path, restorationInfo.Reason)

			dedupPath, err = db.ResolveDedupDBPath(snapshotPath, hybridWorkingDir)
			if err != nil {
				return fmt.Errorf("resolving dedup database path: %w", err)
			}

			// If startup restored from a USB source, or if the restored vault.db
			// was last opened against a different dedup.db (e.g. a USB-direct
			// session using /var/local/vault/dedup.db), any pre-existing pool
			// dedup.db is stale. Retire it before reopening so
			// ensureIndexPopulated rebuilds cleanly from storage.
			shouldRetireStaleDedup := false
			if restorationInfo != nil && restorationInfo.Source != "fresh" {
				switch restorationInfo.Source {
				case "usb_direct", "usb_backup", "usb", "usb-live", "usb-backup":
					shouldRetireStaleDedup = true
				}
				if !shouldRetireStaleDedup {
					if prevDedup, gerr := database.GetSetting(db.SettingLastDedupDBPath, ""); gerr == nil && prevDedup != "" && !db.SameDedupDBLocation(prevDedup, dedupPath) {
						shouldRetireStaleDedup = true
					}
				}
			}
			if shouldRetireStaleDedup {
				retireStaleDedupDB(dedupPath)
			}

			_ = database.Close()
			database, err = db.OpenWithOptions(actualDBPath, db.OpenOptions{DedupPath: dedupPath})
			if err != nil {
				return fmt.Errorf("re-opening database after snapshot restore: %w", err)
			}

			// Reconcile the restored SQLite usb_backup_enabled setting with the
			// authoritative vault.cfg boot policy so restoring an older DB
			// cannot undo an operator's opt-out.
			reconcileUSBBackupSetting(database, usbBackupEnabled)
			reconcileLastDedupDBPath(database)

			// Re-create the snapshot manager with the final DB handle.
			// vault.cfg is the sole authority for the snapshot path — no
			// sync-back from the restored DB's snapshot_path_override setting.
			// The running SetSnapshotPath handler writes both DB and vault.cfg
			// atomically and saves a fresh snapshot at the new location, so
			// existing snapshots are always consistent with vault.cfg.
			snapshotMgr = db.NewSnapshotManager(database, snapshotPath, defaultSnapPath)
			snapshotMgr.SetSnapshotAuth(snapshotAuth)
			snapshotMgr.ConfigureUSBBackup(usbBackupPath, usbBackupEnabled)
			snapshotMgr.SetWorkingDedupDir(hybridWorkingDir)
			if !usbBackupEnabled {
				if rmErr := snapshotMgr.RetireUSBBackupArtifacts(); rmErr != nil {
					log.Printf("Warning: retiring disabled USB shadow backup: %v", rmErr)
				}
			}
			snapshotMgr.SetRestorationInfo(restorationInfo)

			// Refresh the pool Configuration Snapshot and (when enabled) the
			// USB shadow immediately after a non-fresh, integrity-passing
			// restoration. Retire the absorbed live USB DB and remove retired
			// vault.db.migrated artifacts only once both required copies land.
			if restorationInfo != nil && restorationInfo.Source != "fresh" {
				res := snapshotMgr.FlushToUSBResult()
				if res.SnapshotErr != nil {
					log.Printf("Warning: initial pool snapshot flush after restoration failed: %v", res.SnapshotErr)
				}
				if res.ShadowErr != nil {
					log.Printf("Warning: initial USB backup flush after restoration failed: %v", res.ShadowErr)
				} else if res.ShadowOutcome == db.USBShadowWritten {
					log.Printf("Refreshed USB backup at %s after restoration from %s",
						usbBackupPath, restorationInfo.Source)
				}
				shadowSatisfied := !usbBackupEnabled || res.ShadowOutcome == db.USBShadowWritten
				if res.SnapshotErr == nil && shadowSatisfied {
					retireUSBLiveDB(dbPath)
					cleanupMigratedUSBArtifacts(dbPath)
				} else {
					log.Printf("Warning: preserving boot recovery copies until persistence gate passes (snapshot_err=%v, usb_enabled=%t, usb_outcome=%d)",
						res.SnapshotErr, usbBackupEnabled, res.ShadowOutcome)
				}
			}
		} else {
			reconcileUSBBackupSetting(database, usbBackupEnabled)
		}

		// Apply configured log level from database settings.
		applyLogLevel(database)
		applyMemoryLimit(database)

		// Validate that the database contains operator configuration
		// (≥1 job or ≥1 storage destination). If not, log a prominent
		// warning so an empty start after a failed restoration is
		// obvious in the support log and via /api/v1/health (issue #108).
		var configSummary *db.ConfigurationSummary
		if summary, validateErr := database.ValidateHasConfiguration(context.Background()); validateErr != nil {
			log.Printf("Warning: failed to validate database configuration: %v", validateErr)
		} else {
			configSummary = summary
			if summary.HasConfiguration {
				log.Printf("Database configuration validated: %d jobs, %d storage destinations, %d settings",
					summary.Jobs, summary.StorageDests, summary.Settings)
			} else {
				log.Printf("WARNING: database contains no jobs or storage destinations — this is normal for a fresh install, but unexpected after an upgrade/restart. Fallback paths attempted: snapshot=%q, usb_backup=%s. If you expected your previous configuration, see https://github.com/tinkerologie/vault/issues/108",
					snapshotPath, usbBackupPath)
			}
		}

		// Build startup diagnostics snapshot exposed via /api/v1/health
		// so `make verify`, the Settings page, and support tooling can
		// confirm persistence end-to-end without parsing the daemon log.
		startupDiag := &api.StartupDiagnostics{
			HybridMode:      hybridMode,
			DetectedPool:    detectedPool,
			PoolMounted:     detectedPool != "" && unraid.IsMountedPool(detectedPool),
			PoolRetryWaitMs: poolRetryWait.Milliseconds(),
			UnraidBootKind:  detectBootKind(),
			Configuration:   configSummary,
		}
		if configSummary != nil {
			startupDiag.HasConfiguration = configSummary.HasConfiguration
		}
		if snapshotMgr != nil {
			startupDiag.RestorationInfo = snapshotMgr.RestorationSource()
		}
		log.Printf("Startup diagnostics: hybrid=%v, pool=%q, pool_mounted=%v, wait=%v, boot_kind=%s, has_config=%v",
			startupDiag.HybridMode, startupDiag.DetectedPool, startupDiag.PoolMounted,
			poolRetryWait.Round(time.Millisecond), startupDiag.UnraidBootKind, startupDiag.HasConfiguration)

		// Prune activity log entries older than 90 days on startup.
		if err := database.DeleteOldActivityLogs(90); err != nil {
			log.Printf("Warning: failed to prune old activity logs: %v", err)
		}

		// Remove failed/error job runs older than 30 days.
		if cleaned, err := database.DeleteOldFailedRuns(30); err != nil {
			log.Printf("Warning: failed to prune old failed runs: %v", err)
		} else if cleaned > 0 {
			log.Printf("Pruned %d old failed job run(s)", cleaned)
		}

		// History retention: purge run history older than the configured
		// number of days, but only runs that no longer have a restore point
		// (recoverable backups are governed solely by per-job backup
		// retention). Default 365 days; "0" disables purging. Any other
		// invalid value (including empty) falls back to the 365 default.
		retDays := 365
		if v, err := database.GetSetting("history_retention_days", docsmeta.DefaultFor("history_retention_days")); err == nil {
			if n, perr := strconv.Atoi(strings.TrimSpace(v)); perr == nil {
				retDays = n
			} else {
				log.Printf("Warning: invalid history_retention_days %q (%v); using default %d", v, perr, retDays)
			}
		}
		if cleaned, err := database.PurgeEligibleRuns(retDays); err != nil {
			log.Printf("Warning: failed to purge old run history: %v", err)
		} else if cleaned > 0 {
			log.Printf("Purged %d old job run(s) past history retention", cleaned)
		}

		// Mark any "running" job runs as failed — they were interrupted by
		// a previous daemon crash or restart.
		if cleaned, err := database.CleanupStaleRuns(); err != nil {
			log.Printf("Warning: failed to clean up stale job runs: %v", err)
		} else if cleaned > 0 {
			log.Printf("Cleaned up %d stale job run(s) from previous session", cleaned)
		}

		// Startup recovery cap for activity rows written before the live
		// cap in CreateActivityLog existed (or by older versions).
		if err := database.CapActivityLogs(db.MaxActivityLogRows); err != nil {
			log.Printf("Warning: failed to cap activity logs: %v", err)
		}
		// Startup recovery cap for run-log entries; AppendRunLog already
		// enforces the bound live on every insert.
		if err := database.CapRunLogEntriesPerRun(cmd.Context(), db.MaxRunLogEntriesPerRun); err != nil {
			log.Printf("Warning: failed to cap run logs: %v", err)
		}

		// Reclaim disk space after cleanup when freelist pages exceed threshold.
		if vacuumed, err := database.VacuumIfNeeded(cmd.Context()); err != nil {
			log.Printf("Warning: failed to vacuum database: %v", err)
		} else if vacuumed {
			log.Println("Compacted database at startup (VACUUM)")
		}

		// Clean up staging directories left behind by crashed backup/restore runs.
		if dests, err := database.ListStorageDestinations(); err == nil {
			configs := make([]tempdir.StorageConfig, len(dests))
			for i, d := range dests {
				configs[i] = tempdir.StorageConfig{Type: d.Type, Config: d.Config, StageBeside: d.StageBesideDestination}
			}
			tempdir.CleanupStale(configs)
			// Dumps staged outside a .vault-stage directory (the /tmp last
			// resort) are not covered by CleanupStale (#790).
			engine.CleanupStaleDatabaseDumps(os.TempDir())
		} else {
			log.Printf("Warning: failed to list storage destinations for cleanup: %v", err)
		}

		// Snapshot-and-Resume leftovers of a crash (#799, ADR 0017): only
		// Vault's own @vault_appdata_* / .vault_snap_* snapshots and its
		// temporary snapshot mounts. In the background so a slow zfs or
		// btrfs command never delays startup; Backup Runs reap again
		// before taking snapshots.
		go func() {
			rep := snapresume.Default.ReapOrphans(context.Background())
			if len(rep.Removed) > 0 {
				log.Printf("Removed %d leftover Snapshot-and-Resume snapshot(s): %v", len(rep.Removed), rep.Removed)
			}
			for _, err := range rep.Errors {
				log.Printf("Warning: Snapshot-and-Resume orphan reaper: %v", err)
			}
		}()

		// Load or generate the server key for sealing secrets at rest.
		// Stored alongside the database file.
		keyPath := filepath.Join(filepath.Dir(dbPath), "vault.key")
		serverKey, err := crypto.LoadOrCreateServerKey(keyPath)
		if err != nil {
			return fmt.Errorf("loading server key: %w", err)
		}

		// Seal storage and replication secrets and any legacy passphrase, then
		// rewrite the older database copies. Backups matter more than this step,
		// so a failure leaves the old state in place, is logged, and is retried
		// at the next boot.
		// Publish which key is loaded, so a confirmed off-server copy of an
		// older key no longer silences the "save a copy" caution (#714).
		if err := database.SetSetting(db.ServerKeyFingerprintSetting, crypto.ServerKeyFingerprint(serverKey)); err != nil {
			log.Printf("Warning: recording the server key fingerprint: %v", err)
		}
		database.SetCredentialKey(serverKey)
		if n, sealErr := database.SealSecretsAtRest(); sealErr != nil {
			log.Printf("ERROR: sealing secrets at rest failed, will retry at next start: %v", sealErr)
		} else {
			if n > 0 {
				log.Printf("Sealed secrets at rest in %d row(s)", n)
			}
			if copyErr := database.SealPersistentCopies(cmd.Context(), snapshotMgr, persistentDBCopies(dbPath, actualDBPath, effectiveUSBBackupPath)); copyErr != nil {
				log.Printf("ERROR: sealing older database copies failed, will retry at next start: %v", copyErr)
			}
		}

		log.Println("Starting Vault daemon...")

		cfg := api.ServerConfig{
			CredentialDir:  filepath.Dir(keyPath),
			Addr:           addr,
			TLSCert:        tlsCert,
			TLSKey:         tlsKey,
			ServerKey:      serverKey,
			Version:        version,
			Commit:         commit,
			BuildDate:      buildDate,
			AllowedOrigins: resolveAllowedOrigins(allowedOrigins, cfgPath),
			IconCacheDir:   iconCacheDir,
		}
		if hybridMode && snapshotMgr != nil {
			cfg.RestoreRequestFlush = snapshotMgr.FlushToUSB
		}
		cfg.DrillTargetJournalDir, cfg.DrillTargetJournalEarlier = drillTargetJournalDirs(snapshotPath, dbPath)
		if nativeApproval, _ := cmd.Flags().GetBool("unraid-operator-approval"); nativeApproval {
			proof, err := operatorproof.NewRuntime()
			if err != nil {
				log.Print("Warning: native Restore Request approval is unavailable")
			} else {
				cfg.OperatorProof = proof
			}
		}
		srv := api.NewServer(database, cfg)
		srv.SettingsHandler().SetCfgPath(cfgPath)
		if err := srv.ReconcileRestoreRequests(cmd.Context()); err != nil {
			log.Printf("Warning: startup Restore Request expiry reconciliation failed: %v", err)
		}
		srv.SetStartupDiagnostics(startupDiag)

		// Discover NVMe-backed ZFS pools and wire them into the staging
		// cascade and browse handler for ZFS-aware path browsing.
		zfsH, zfsErr := engine.NewZFSHandler()
		if zfsErr == nil {
			// Prepend NVMe pool mountpoints to the staging cascade so they
			// are preferred over conventional Unraid pools.
			if nvmePools, err := zfsH.ListNVMePools(); err == nil && len(nvmePools) > 0 {
				var paths []string
				for _, p := range nvmePools {
					paths = append(paths, p.Mountpoint)
					log.Printf("NVMe ZFS pool detected: %s → cache base %s", p.Name, p.Mountpoint)
				}
				tempdir.PrependCachePaths(paths)
			} else if err != nil {
				log.Printf("Warning: failed to discover NVMe ZFS pools: %v", err)
			}

			// Wire ZFS mountpoint discovery into the browse handler.
			srv.BrowseHandler().SetZFSLister(&zfsBrowseAdapter{handler: zfsH})
		} else {
			log.Printf("Warning: ZFS support disabled: %v", zfsErr)
		}

		// Restore Drills left running by a previous daemon are recorded as
		// cancelled and their staging removed (on every staging location,
		// NVMe pools included) before any drill can start (#793, ADR 0016).
		srv.Drills().Startup(cmd.Context())

		// Register the snapshot manager with the runner so it can save
		// snapshots after each backup/restore operation.
		if hybridMode && snapshotMgr != nil {
			srv.Runner().SetSnapshotManager(snapshotMgr)
			srv.SettingsHandler().SetSnapshotManager(snapshotMgr)

			// Flush the database to USB flash after any config mutation
			// (job/storage/settings/replication CRUD) so the flash copy
			// always has fresh data and survives reboots. The flush is
			// scheduled (debounced, off the request path) so a burst of
			// mutations — e.g. deleting several jobs — no longer serialises
			// multiple multi-second flash writes on the HTTP handler, which
			// made the daemon appear to hang (issue #143). Shutdown durability
			// is preserved by the synchronous pre-shutdown flush below.
			srv.SetConfigChangeHook(func() {
				snapshotMgr.ScheduleFlush()
			})

			// Pre-drain shutdown flush: ensure the working DB is on
			// flash BEFORE we wait up to 30 s for runner.Drain to
			// complete. Without this, an in-progress backup that
			// straddles a SIGTERM can leave fresh configuration only
			// in RAM, and rc.vault's SIGKILL escalation 15 s later
			// (extended to 45 s in this same fix) would kill the
			// process before snapshotMgr.Close() ran (issue #108).
			// FlushBeforeShutdown cancels queued debounced flushes and
			// records a pre-flush data_version baseline so
			// snapshotMgr.Close() skips a redundant second flush if no
			// database writes commit during drain.
			srv.SetPreShutdownHook(func() {
				if err := snapshotMgr.FlushBeforeShutdown(); err != nil {
					log.Printf("Warning: pre-shutdown USB flush failed: %v", err)
				}
			})
		}

		// Validate configured paths on startup and log warnings.
		validateConfiguredPaths(database)

		// Register the diagnostics collector.
		diagCollector := diagnostics.NewCollector(database, func() diagnostics.RunnerStatus {
			s := srv.Runner().Status()
			return diagnostics.RunnerStatus{
				Active:          s.Active,
				JobID:           s.JobID,
				JobName:         s.JobName,
				RunType:         s.RunType,
				ItemsTotal:      s.ItemsTotal,
				ItemsDone:       s.ItemsDone,
				ItemsFailed:     s.ItemsFailed,
				CurrentItem:     s.CurrentItem,
				CurrentItemType: s.CurrentItemType,
			}
		}, version, logRing)
		// Wire per-destination dedup stats into diagnostics. The
		// runner owns the dedup repos and the serverKey needed to
		// unseal them; passing a closure avoids an import cycle on
		// internal/runner from internal/diagnostics.
		diagCollector.SetDedupStatsFunc(func(dest db.StorageDestination) (chunks, packs, logical, physical, wasted int64, lastGCAt time.Time, lastGCFreed int64, err error) {
			stats, e := srv.Runner().GetDedupStats(dest)
			if e != nil {
				return 0, 0, 0, 0, 0, time.Time{}, 0, e
			}
			return stats.TotalChunks, stats.TotalPacks, stats.LogicalBytes, stats.PhysicalBytes,
				stats.WastedBytesEstimate, stats.LastGCAt, stats.LastGCFreedBytes, nil
		})
		srv.SettingsHandler().SetDiagnosticsCollector(diagCollector)

		// Start the scheduler with the backup runner.
		sched := scheduler.New(database, func(jobID int64) {
			srv.Runner().RunJob(jobID)
		})

		// Create the replication syncer and register it with the scheduler.
		syncer := replication.NewSyncer(database, srv.Hub())
		syncer.SetServerKey(cfg.ServerKey)
		srv.SetReplicationSyncer(syncer)
		sched.SetReplicationRunner(func(sourceID int64) {
			if _, err := syncer.SyncSource(sourceID, nil); err != nil {
				log.Printf("Replication sync failed for source %d: %v", sourceID, err)
			}
		})

		// Daily storage destination health check (Feature F).
		sched.SetHealthChecker(func() {
			srv.Runner().RunHealthChecks()
			// The same daily tick removes Restore Drill containers and
			// staging a crash left behind, when no drill runs (#794).
			srv.Drills().Maintain(context.Background())
		})

		// Per-job scheduled verification (Feature A).
		sched.SetVerifyRunner(func(jobID int64, mode string) {
			srv.Runner().RunScheduledVerify(jobID, mode)
		})

		// Per-Job scheduled Restore Drills (#795): jittered, deferred while
		// the Destination is busy, one at a time through the drill service.
		drillSchedule := drillops.NewSchedule(database, srv.Drills(), drillops.Options{})
		sched.SetDrillRunner(drillSchedule.Trigger)

		// Per-job scheduled FULL backup for incremental/differential
		// chains (issue #322).
		sched.SetFullBackupRunner(func(jobID int64) {
			srv.Runner().RunJobFull(jobID)
		})

		// Retry watcher dispatcher (Task 8): polls job_runs.retry_next_at
		// every minute, atomically claims expired rows, and fires retries.
		sched.SetRetryDispatcher(func(jobID, originalRunID int64, attempt int) {
			srv.Runner().RunJobRetry(jobID, originalRunID, attempt)
		})

		srv.SetScheduleReloader(sched.Reload)
		srv.SetNextRunResolver(sched.NextRun)
		// Diagnostics next-run reporter shares the scheduler resolver
		// so per-job rows in scheduler.json show the same timestamp the
		// /api/v1/jobs/next-runs endpoint returns.
		diagCollector.SetNextRunFunc(sched.NextRun)

		// Anomaly detection evaluator. Gated by the anomaly_detection_enabled
		// setting (default "true") so operators can disable it via Settings.
		// buildAnomalyEvaluator is a testable helper that constructs the
		// evaluator and registers the four built-in detectors.
		// One Notification Channel dispatcher serves Backup Runs, Restore
		// Runs and Anomalies (ADR 0015). It holds no goroutines while idle.
		notifyDispatcher := notify.NewDispatcher(database, notify.Env{})
		srv.Runner().SetNotifier(notifyDispatcher)
		// Dead Man's Switch (#788): per-Job check-ins follow the runner; the
		// Global check-in loop runs as a daemon worker below.
		deadMansSwitch := dms.NewService(database, version, outbound.Options{})
		srv.Runner().SetDeadMansSwitch(deadMansSwitch)
		srv.SetDeadMansSwitchReconfigure(deadMansSwitch.Reconfigure)
		anomalyEvaluator := buildAnomalyEvaluator(database, srv, notifyDispatcher)
		if anomalyEvaluator != nil {
			srv.Runner().SetEvaluator(anomalyEvaluator)
			srv.SetAnomalyEvaluator(anomalyEvaluator)
		}
		// Restore Drill alerts (#795): drill.failure / drill.success and
		// restore_drill_failed Anomalies. Independent of the Dead Man's Switch.
		srv.Drills().AddObserver(drillops.Alerts(database, notifyDispatcher, anomalyEvaluator))

		// Repair containers an interrupted post-backup auto-update left
		// renamed aside or stopped (#801), before the scheduler can start a
		// Backup Run. Bounded; a repair Docker cannot do yet is retried
		// before the next Backup Run with containers.
		srv.Runner().ReconcileContainerUpdates(cmd.Context())

		// Heartbeat for external monitoring. Writes to a RAM-backed dir in
		// hybrid mode so it doesn't wear flash. Cancelled by the signal ctx
		// below so it stops cleanly on SIGTERM.
		var hbDir string
		if hybridMode {
			hbDir = hybridWorkingDir
		} else {
			hbDir = filepath.Dir(dbPath)
		}
		// Listen for OS signals for graceful shutdown.
		ctx, stop := shutdownNotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		workers := daemonWorkers{
			restoreRequestExpiry: srv.ReconcileRestoreRequests,
			scheduler:            sched,
			throttle:             srv.Runner().RunAutoThrottleLoop,
			snapshots:            snapshotMgr,
			evaluator:            anomalyEvaluator,
			notifications:        notifyDispatcher,
			deadMansSwitch:       deadMansSwitch,
			drillSchedule:        drillSchedule,
			icons:                newIconFetcher(iconCacheDir),
			heartbeatPath:        filepath.Join(hbDir, "heartbeat"),
			discovery:            mdns,
			addr:                 addr,
			tls:                  tlsCert != "",
		}
		err = workers.run(ctx, srv)
		if errors.Is(err, http.ErrServerClosed) {
			log.Println("Vault daemon stopped gracefully")
			return nil
		}
		return err
	},
}

func init() {
	daemonCmd.Flags().String("db", "/boot/config/plugins/vault/vault.db", "Database path")
	daemonCmd.Flags().Bool("unraid-operator-approval", false, "Enable native operator approval for the installed Unraid plugin")
	_ = daemonCmd.Flags().MarkHidden("unraid-operator-approval")
	daemonCmd.Flags().String("addr", ":24085", "API listen address")
	daemonCmd.Flags().String("tls-cert", "", "Path to TLS certificate file")
	daemonCmd.Flags().String("tls-key", "", "Path to TLS private key file")
	daemonCmd.Flags().Bool(noMaintenanceLockFlag, false, "Start without the host maintenance lock (development only)")
	daemonCmd.Flags().Bool("mdns", true, mdnsFlagUsage)
	daemonCmd.Flags().StringSlice("allowed-origin", nil, allowedOriginFlagUsage)
	rootCmd.AddCommand(daemonCmd)
}

// mdnsFlagUsage is shared by the daemon and replica --mdns flags.
const mdnsFlagUsage = "Advertise the API over mDNS (_vault._tcp) for LAN discovery; requires a non-loopback --addr"

// detectBootKind classifies the /boot mount on Unraid as "flash"
// (traditional USB FAT32) or "internal" (Unraid 7.3+ internal-boot
// pool, backed by ZFS). Returns "unknown" when the mount can't be
// classified (non-Linux dev hosts, unusual mounts, etc.). Used only
// to enrich the /api/v1/health response and the startup log; the
// vault.db.backup path is /boot/config/plugins/vault/vault.db.backup
// on both kinds, so persistence behaviour is identical either way.
func detectBootKind() string {
	mi, err := os.ReadFile(bootKindMountInfo)
	if err != nil {
		return "unknown"
	}
	// Each line: <id> <parent> <maj:min> <root> <mount-point> ... - <fstype> <source> ...
	for _, line := range splitLines(mi) {
		// Tokenise; mount point is field 5 (1-indexed), separator " - "
		// then fstype follows. Avoid pulling in regexp for a hot path.
		// Coarse but reliable: look for " /boot " followed by " - <fs>".
		idx := indexOfMountPoint(line, "/boot")
		if idx < 0 {
			continue
		}
		fstype := fstypeAfterSep(line)
		if fstype == "" {
			return "unknown"
		}
		switch fstype {
		case "vfat", "msdos":
			return "flash"
		case "zfs", "btrfs", "ext4", "xfs":
			return "internal"
		default:
			return "unknown"
		}
	}
	return "unknown"
}

// splitLines splits a byte slice on '\n' without allocating per-line
// substrings beyond the slice header. Empty trailing line is skipped.
func splitLines(b []byte) []string {
	out := make([]string, 0, 32)
	start := 0
	for i, c := range b {
		if c == '\n' {
			if i > start {
				out = append(out, string(b[start:i]))
			}
			start = i + 1
		}
	}
	if start < len(b) {
		out = append(out, string(b[start:]))
	}
	return out
}

// indexOfMountPoint returns a non-negative offset if the line's
// mount-point field (5th whitespace-separated token) equals target.
// Returns -1 otherwise.
func indexOfMountPoint(line, target string) int {
	fields := splitFields(line)
	if len(fields) < 5 {
		return -1
	}
	if fields[4] == target {
		return 4
	}
	return -1
}

// fstypeAfterSep returns the token immediately after the " - "
// separator that mountinfo uses to delimit per-mount and per-fs
// data. Empty string if absent.
func fstypeAfterSep(line string) string {
	fields := splitFields(line)
	for i, f := range fields {
		if f == "-" && i+1 < len(fields) {
			return fields[i+1]
		}
	}
	return ""
}

// splitFields splits on any whitespace, like strings.Fields but
// allocation-light for the mountinfo hot path. Returns at most 64
// fields, which is well above mountinfo's worst case.
func splitFields(s string) []string {
	out := make([]string, 0, 16)
	start := -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		isSpace := c == ' ' || c == '\t'
		if !isSpace && start == -1 {
			start = i
		} else if isSpace && start != -1 {
			out = append(out, s[start:i])
			start = -1
			if len(out) >= 64 {
				return out
			}
		}
	}
	if start != -1 {
		out = append(out, s[start:])
	}
	return out
}

// copyFile copies src to dst with O_TRUNC+0o600 perms and fsyncs before
// returning. Used by the non-hybrid USB-backup restoration fallback so the
// restored vault.db lands durably on flash before db.Open sees it.
func copyFile(src, dst string) error {
	in, err := os.Open(src) // #nosec G304 — vault-controlled USB backup path
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()                                       // #nosec G104 — best-effort
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) // #nosec G304 — vault-controlled DB path
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close() // #nosec G104 — error path
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close() // #nosec G104 — error path
		return err
	}
	return out.Close()
}

// restoreUSBPrimaryFromBackup materializes the live USB DB from the shadow
// backup, preserving the backup's mtime. The copy must not mint a fresh
// mtime: the boot-time freshest-source selection ranks candidates by raw
// modification time, and a just-copied-but-stale live DB with mtime=now
// would outrank a logically newer cache snapshot on the next hybrid boot
// (issue #241 review). Once the daemon actually writes to the live DB its
// mtime advances honestly.
func restoreUSBPrimaryFromBackup(src, dst string) error {
	// Copy to a sibling temp file and validate BEFORE touching dst: an
	// in-place overwrite (O_TRUNC) would destroy the only valid live DB on a
	// copy failure or when the newer backup turns out to be corrupt.
	tmp := dst + ".restore-tmp"
	defer func() {
		_ = os.Remove(tmp)
		_ = os.Remove(tmp + "-wal")
		_ = os.Remove(tmp + "-shm")
	}()
	if err := copyFile(src, tmp); err != nil {
		return fmt.Errorf("copying USB backup to temp file: %w", err)
	}
	vdb, err := db.OpenWithoutDedup(tmp)
	if err != nil {
		return fmt.Errorf("opening USB backup copy for validation: %w", err)
	}
	integrityErr := vdb.IntegrityCheck()
	_ = vdb.Close()
	if integrityErr != nil {
		return fmt.Errorf("USB backup failed integrity check: %w", integrityErr)
	}
	if fi, statErr := os.Stat(src); statErr == nil {
		if err := os.Chtimes(tmp, fi.ModTime(), fi.ModTime()); err != nil {
			log.Printf("Warning: preserving USB backup mtime on restored DB: %v", err)
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		return fmt.Errorf("activating restored DB: %w", err)
	}
	// Stale sidecars from a previous live session would be replayed over the
	// freshly restored bytes on open — remove them.
	_ = os.Remove(dst + "-wal")
	_ = os.Remove(dst + "-shm")
	return nil
}

// loadSnapshotAuth builds the snapshot authenticator from vault.key, creating the
// key if this is a new install so even the first snapshot is signed.
func loadSnapshotAuth(dbPath, cfgPath string) (*db.SnapshotAuth, error) {
	dir := filepath.Dir(dbPath)
	key, err := crypto.LoadOrCreateServerKey(filepath.Join(dir, "vault.key"))
	if err != nil {
		return nil, fmt.Errorf("loading server key: %w", err)
	}
	allowUnsigned := config.ReadCfgValue(cfgPath, "ALLOW_UNSIGNED_SNAPSHOT", "") == "yes"
	if allowUnsigned {
		log.Printf("Warning: ALLOW_UNSIGNED_SNAPSHOT is set in vault.cfg: snapshots with no envelope may be restored. Remove it once Vault has started")
	}
	return db.NewSnapshotAuth(key, dir, allowUnsigned), nil
}

// persistentDBCopies lists the database files besides the working DB that may
// predate sealing. Snapshots are handled by SealPersistentCopies itself.
func persistentDBCopies(dbPath, workingPath, usbBackupPath string) []string {
	paths := []string{dbPath + ".migrated"}
	if dbPath != workingPath {
		paths = append(paths, dbPath)
	}
	if usbBackupPath != "" && usbBackupPath != workingPath {
		paths = append(paths, usbBackupPath)
	}
	return paths
}

// retireStaleDedupDB removes a pre-existing dedup.db and its SQLite sidecars
// when hybrid startup restores from USB, forcing a fresh rebuild from storage.
func retireStaleDedupDB(dedupPath string) {
	if dedupPath == "" || dedupPath == ":memory:" {
		return
	}
	dir := filepath.Dir(dedupPath)
	base := filepath.Base(dedupPath)
	targets := []string{
		base,
		base + "-wal",
		base + "-shm",
		base + "-journal",
	}
	removed, err := safepath.RemoveAllowlistedFiles(dir, targets)
	if err != nil {
		log.Printf("Warning: removing stale dedup index %s after USB restoration: %v", dedupPath, err)
		return
	}
	if removed > 0 {
		log.Printf("Removed stale dedup index (%d file(s)) at %s after USB restoration so index rebuilds from storage", removed, dir)
	}
}

// retireUSBLiveDB renames the live USB DB aside (vault.db → vault.db.migrated)
// and removes its WAL sidecars after a hybrid boot has absorbed its state into
// the snapshot pipeline. See the call site for why it must not linger.
func retireUSBLiveDB(dbPath string) {
	if _, err := os.Stat(dbPath); err != nil {
		return
	}
	if err := os.Rename(dbPath, dbPath+".migrated"); err != nil {
		log.Printf("Warning: retiring USB live DB %s: %v", dbPath, err)
		return
	}
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")
	log.Printf("Retired USB live DB to %s.migrated after hybrid restoration", dbPath)
}

// seedSnapshotFromUSB is the hybrid first-run migration: it copies the USB
// database to the snapshot path so it becomes the seed. An empty USB database
// the daemon created itself is skipped, so it cannot become a freshly signed
// primary snapshot that outranks surviving rotated copies (#751);
// restoreWithFallback still considers it as a last resort.
func seedSnapshotFromUSB(dbPath, snapshotPath, defaultSnapPath, cfgPath string) error {
	tmpDB, err := db.OpenWithoutDedup(dbPath)
	if err != nil {
		return fmt.Errorf("opening USB database for migration: %w", err)
	}
	defer func() { _ = tmpDB.Close() }()
	if autoEmpty, aeErr := tmpDB.IsUnconfiguredAutoCreated(context.Background()); aeErr == nil && autoEmpty {
		log.Printf("Not seeding snapshot %s from %s: it was started empty and never configured", snapshotPath, dbPath)
		return nil
	}
	log.Printf("Migrating USB database %s → snapshot %s", dbPath, snapshotPath)
	if err := os.MkdirAll(filepath.Dir(snapshotPath), 0o750); err != nil {
		return fmt.Errorf("creating snapshot directory: %w", err)
	}
	migrator := db.NewSnapshotManager(tmpDB, snapshotPath, defaultSnapPath)
	auth, err := loadSnapshotAuth(dbPath, cfgPath)
	if err != nil {
		return err
	}
	migrator.SetSnapshotAuth(auth)
	if err := migrator.SaveSnapshot(); err != nil {
		return fmt.Errorf("migrating USB database to snapshot: %w", err)
	}
	log.Printf("Seeded pool snapshot %s from USB database %s", snapshotPath, dbPath)
	return nil
}

// markAutoCreatedEmpty marks a USB-direct database the daemon just created
// empty. Schema triggers clear the mark once it gains configuration.
func markAutoCreatedEmpty(database *db.DB, startedEmpty bool) {
	if !startedEmpty {
		return
	}
	if err := database.MarkAutoCreatedEmpty(); err != nil {
		log.Printf("Warning: %v", err)
	}
}

// reconcileUSBBackupSetting ensures the SQLite usb_backup_enabled setting
// matches the authoritative boot-time vault.cfg policy.
func reconcileUSBBackupSetting(database *db.DB, enabled bool) {
	if database == nil {
		return
	}
	want := strconv.FormatBool(enabled)
	if cur, err := database.GetSetting("usb_backup_enabled", ""); err == nil && cur == want {
		return
	}
	if err := database.SetSetting("usb_backup_enabled", want); err != nil {
		log.Printf("Warning: reconciling usb_backup_enabled setting: %v", err)
	}
}

func reconcileLastDedupDBPath(database *db.DB) {
	if database == nil {
		return
	}
	want := database.DedupPath()
	if want == "" {
		return
	}
	if cur, err := database.GetSetting(db.SettingLastDedupDBPath, ""); err == nil && cur == want {
		return
	}
	if err := database.SetSetting(db.SettingLastDedupDBPath, want); err != nil {
		log.Printf("Warning: recording %s setting: %v", db.SettingLastDedupDBPath, err)
	}
}

// cleanupMigratedUSBArtifacts removes retired vault.db.migrated and its known
// Vault-owned sibling files from the validated boot config directory.
func cleanupMigratedUSBArtifacts(dbPath string) {
	if dbPath == "" {
		return
	}
	if slices.Contains(strings.Split(filepath.ToSlash(dbPath), "/"), "..") {
		log.Printf("Warning: refusing to clean migrated artifacts for suspicious path %q", dbPath)
		return
	}
	absPath, err := filepath.Abs(filepath.Clean(dbPath))
	if err != nil {
		log.Printf("Warning: resolving %s for migrated artifact cleanup: %v", dbPath, err)
		return
	}
	dir := filepath.Dir(absPath)
	migratedBase := filepath.Base(absPath) + ".migrated"
	targets := []string{
		migratedBase,
		migratedBase + ".auth",
		migratedBase + "-wal",
		migratedBase + "-shm",
		migratedBase + "-journal",
		migratedBase + ".tmp",
		migratedBase + ".auth.tmp",
	}
	removed, err := safepath.RemoveAllowlistedFiles(dir, targets)
	if err != nil {
		log.Printf("Warning: removing retired artifacts in %s: %v", dir, err)
	}
	if removed > 0 {
		log.Printf("Cleaned up %d retired migrated artifact(s) from %s", removed, dir)
	}
}

// buildAnomalyEvaluator constructs and wires the anomaly Evaluator when the
// anomaly_detection_enabled setting is "true" (the default). Returns nil when
// detection is disabled — the caller must treat nil as a no-op.
//
// The helper is extracted from RunE so the gating logic is unit-testable
// without spinning up the full daemon (see daemon_test.go).
func buildAnomalyEvaluator(database *db.DB, srv *api.Server, dispatcher anomaly.Dispatcher) *anomaly.Evaluator {
	enabled, _ := database.GetSetting("anomaly_detection_enabled", docsmeta.DefaultFor("anomaly_detection_enabled"))
	if enabled != "true" {
		return nil
	}

	reg := &anomaly.Registry{}
	reg.Register(anomaly.NewSizeDriftDetector())
	reg.Register(anomaly.NewDurationDriftDetector())
	reg.Register(anomaly.NewReliabilityDetector(database))
	reg.Register(anomaly.NewCapacityTrajectoryDetector(database))
	reg.Register(anomaly.NewDBDumpSizeDropDetector(database))

	ev := anomaly.NewEvaluator(database, srv.Hub(), reg, anomaly.RealClock{})

	// Anomaly raise/escalation events go to every matching Notification
	// Channel. Channels are read at send time, so edits apply immediately.
	ev.SetNotifier(anomaly.NewRealNotifier(dispatcher))

	return ev
}

// runAnomalyTrendTicker fires EvaluateTrendDetectors, ReconcileRestoreDrills
// (#795) and pruneOldAnomalies every
// 5 minutes until ctx is cancelled. The ticker is stopped cleanly on cancellation.
//
// Pruning is piggybacked onto the trend tick (no separate maintenance ticker
// exists in daemon.go); both operations are fast enough to run on every tick.
func runAnomalyTrendTicker(ctx context.Context, ev *anomaly.Evaluator) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ev.EvaluateTrendDetectors()
			ev.ReconcileRestoreDrills()
			ev.PruneOldAnomalies()
		}
	}
}

// zfsBrowseAdapter bridges engine.ZFSHandler to the browse handler's
// ZFSMountpointLister interface.
type zfsBrowseAdapter struct {
	handler *engine.ZFSHandler
}

func (a *zfsBrowseAdapter) ListZFSMountpoints() ([]handlers.ZFSMountInfo, error) {
	pools, err := a.handler.ListZFSMountpoints()
	if err != nil {
		return nil, fmt.Errorf("listing ZFS mountpoints for browse: %w", err)
	}
	result := make([]handlers.ZFSMountInfo, len(pools))
	for i, p := range pools {
		result[i] = handlers.ZFSMountInfo{Name: p.Name, Mountpoint: p.Mountpoint}
	}
	return result, nil
}

// applyMemoryLimit applies the memory_limit_mb setting at start-up (issue
// #500). An invalid stored value is logged and treated as off.
func applyMemoryLimit(database *db.DB) {
	if database == nil {
		return
	}
	v, err := database.GetSetting("memory_limit_mb", docsmeta.DefaultFor("memory_limit_mb"))
	if err != nil {
		log.Printf("Warning: reading memory_limit_mb: %v", err)
		return
	}
	mb, err := memlimit.ParseMB(v)
	if err != nil {
		log.Printf("Warning: %v; memory limit stays off", err)
	}
	memlimit.Apply(mb)
}

// applyLogLevel loads the configured log level from database settings and
// applies it to logx. Extracted for unit testing without spinning up the full daemon.
func applyLogLevel(database *db.DB) {
	if database == nil {
		return
	}
	if lvl, err := database.GetSetting("log_level", docsmeta.DefaultFor("log_level")); err == nil {
		logx.SetLevelString(lvl)
	}
}

// snapshotPathFromCfg returns the snapshot path configured in vault.cfg, or
// fallback when it is unset or fails the location policy. It is revalidated on
// every start because an earlier version or a manual edit may have written it.
func snapshotPathFromCfg(cfgPath, fallback string) string {
	cfgSnapPath := config.ReadCfgValue(cfgPath, "SNAPSHOT_PATH", "")
	if cfgSnapPath == "" {
		return fallback
	}
	checked, err := safepath.CheckSnapshotLocation(cfgSnapPath)
	if err != nil {
		log.Printf("Warning: ignoring SNAPSHOT_PATH from vault.cfg: %v", err)
		return fallback
	}
	log.Printf("Using snapshot path from vault.cfg: %s", checked)
	return checked
}

// drillTargetJournalDirs is where Drill Target recovery records are kept
// (#856): the flash config directory beside vault.db, in every mode. It is
// persistent and, unlike the pool snapshot path, never moves while the
// daemon runs, so a record outlives a crash and is found at the next start.
// The hybrid working database is in RAM and is restored from a snapshot that
// may predate the drill, so the records are never kept in it. A record is a
// few hundred bytes written twice per drill, so the flash wear is
// negligible. earlier is where an earlier build kept them (beside the pool
// snapshot), still scanned at start-up.
func drillTargetJournalDirs(snapshotPath, dbPath string) (dir string, earlier []string) {
	dir = filepath.Dir(dbPath)
	if snapshotPath != "" && filepath.Dir(snapshotPath) != dir {
		earlier = append(earlier, filepath.Dir(snapshotPath))
	}
	return dir, earlier
}
