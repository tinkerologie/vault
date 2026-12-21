package drill

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/docsmeta"
	"github.com/tinkerologie/vault/internal/engine"
)

// Docker drill kinds (#794, ADR 0016): PostgreSQL, MySQL, MariaDB, MongoDB,
// Redis and Valkey Database Dumps are replayed into a throwaway, network-less
// container started from the image the backup recorded. The engine package
// owns the container and its isolation; this file decides what is drilled
// and turns the outcome into a drill row.

// DumpDriller runs one Database Dump drill in a throwaway container.
// *engine.ContainerHandler implements it. Close releases its Docker client.
type DumpDriller interface {
	DrillDatabaseDump(ctx context.Context, req engine.DumpDrillRequest) engine.DumpDrillResult
	Close() error
}

// drillerCache shares one DumpDriller between the Docker kinds for a drill
// run: opened at the first container drill, closed when the run ends.
type drillerCache struct {
	mu   sync.Mutex
	open DrillerFactory
	d    DumpDriller
}

func (c *drillerCache) get() (DumpDriller, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.d != nil {
		return c.d, nil
	}
	d, err := c.open()
	if err != nil {
		return nil, err
	}
	c.d = d
	return d, nil
}

func (c *drillerCache) end() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.d != nil {
		_ = c.d.Close()
		c.d = nil
	}
}

// DrillerFactory returns a DumpDriller, connecting to Docker only when a
// drill needs it.
type DrillerFactory func() (DumpDriller, error)

// Settings that override the throwaway containers' limits, and their bounds.
const (
	SettingContainerMemoryMiB     = "drill_container_memory_mib"
	SettingContainerTimeoutMinute = "drill_container_timeout_minutes"

	MinContainerMemoryMiB = 256
	MaxContainerMemoryMiB = 8192
	MinContainerTimeout   = 2
	MaxContainerTimeout   = 60
)

// ParseContainerMemoryMiB validates a drill_container_memory_mib value.
func ParseContainerMemoryMiB(v string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < MinContainerMemoryMiB || n > MaxContainerMemoryMiB {
		return 0, fmt.Errorf("%s must be a whole number of MiB from %d to %d", SettingContainerMemoryMiB, MinContainerMemoryMiB, MaxContainerMemoryMiB)
	}
	return n, nil
}

// ParseContainerTimeoutMinutes validates a drill_container_timeout_minutes
// value.
func ParseContainerTimeoutMinutes(v string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < MinContainerTimeout || n > MaxContainerTimeout {
		return 0, fmt.Errorf("%s must be a whole number of minutes from %d to %d", SettingContainerTimeoutMinute, MinContainerTimeout, MaxContainerTimeout)
	}
	return n, nil
}

// SettingEnabled turns Restore Drills on and off (#855). Off, no drill runs,
// manual or scheduled; Job drill schedules are kept.
const SettingEnabled = "restore_drills_enabled"

// Enabled reports whether Restore Drills are on: they are unless
// restore_drills_enabled holds a false value. A setting that cannot be read
// leaves them on: a drill only reads backups.
func Enabled(settings SettingsReader) bool {
	if settings == nil {
		return true
	}
	v, err := settings.GetSetting(SettingEnabled, docsmeta.DefaultFor(SettingEnabled))
	if err != nil {
		return true
	}
	on, err := strconv.ParseBool(strings.TrimSpace(v))
	return err != nil || on
}

// SettingsReader reads one setting with a default.
type SettingsReader interface {
	GetSetting(key, def string) (string, error)
}

// ContainerLimits returns the throwaway containers' limits: the defaults
// (1 GiB without swap, 1 CPU, 256 processes, 10 minutes per dump) with the
// Settings overrides applied. A stored value out of bounds is ignored.
func ContainerLimits(settings SettingsReader) engine.DumpDrillLimits {
	l := engine.DumpDrillLimits{
		MemoryBytes: engine.DefaultDrillMemoryBytes, NanoCPUs: engine.DefaultDrillNanoCPUs,
		Pids: engine.DefaultDrillPids, Timeout: engine.DefaultDrillTimeout,
	}
	if settings == nil {
		return l
	}
	if v, err := settings.GetSetting(SettingContainerMemoryMiB, docsmeta.DefaultFor(SettingContainerMemoryMiB)); err == nil {
		if n, err := ParseContainerMemoryMiB(v); err == nil {
			l.MemoryBytes = int64(n) << 20
		}
	}
	if v, err := settings.GetSetting(SettingContainerTimeoutMinute, docsmeta.DefaultFor(SettingContainerTimeoutMinute)); err == nil {
		if n, err := ParseContainerTimeoutMinutes(v); err == nil {
			l.Timeout = time.Duration(n) * time.Minute
		}
	}
	return l
}

// containerKinds are the engines drilled in a container, in drill order.
var containerKinds = []engine.DatabaseKind{
	engine.DatabasePostgres, engine.DatabaseMySQL, engine.DatabaseMariaDB,
	engine.DatabaseMongoDB, engine.DatabaseRedis, engine.DatabaseValkey,
}

// ContainerKinds returns the Docker drill kinds. open connects to Docker
// when a drill needs it; settings supplies the limit overrides at each
// drill.
func ContainerKinds(open DrillerFactory, settings SettingsReader) []Kind {
	cache := &drillerCache{open: open}
	out := make([]Kind, 0, len(containerKinds))
	for _, k := range containerKinds {
		out = append(out, ContainerKind{kind: k, drivers: cache, settings: settings})
	}
	return out
}

// ContainerKind drills one engine's Database Dumps in a throwaway container.
type ContainerKind struct {
	kind     engine.DatabaseKind
	drivers  *drillerCache
	settings SettingsReader
}

// EndRun closes the Docker client the run's container drills shared. The
// kinds share one cache, so the first call closes it and the rest find
// nothing to close.
func (k ContainerKind) EndRun() { k.drivers.end() }

// Engine is the database kind, such as "postgres".
func (k ContainerKind) Engine() string { return string(k.kind) }

// serverHeadroom is the staging a throwaway server needs beyond twice its
// dump: the engine's own system files, journals and logs.
const serverHeadroom = 1 << 30

// Plan applies when the backup recorded a Database Dump of this engine. It
// needs the dump artefact, and staging for the server's data: twice the
// dump's size plus 1 GiB.
func (k ContainerKind) Plan(c Candidate, l Listing) (Plan, bool) {
	if c.DumpKind != string(k.kind) {
		return Plan{}, false
	}
	switch {
	case !c.Captured:
		return Plan{Problem: "The Backup Run could not capture this Database Dump, so there is nothing to replay; the item's report in the run history says why"}, true
	case l.Dump == nil:
		return Plan{Problem: "The backup recorded a Database Dump, but the Restore Point holds none"}, true
	case l.Dump.Kind != "" && l.Dump.Kind != string(k.kind):
		return Plan{Problem: fmt.Sprintf("The Restore Point's Database Dump is %s, not %s", l.Dump.Kind, k.kind)}, true
	}
	return Plan{Dump: true, StageBytes: 2*max(l.Dump.Bytes, 0) + serverHeadroom}, true
}

// Drill checks the dump's structure on the host, then replays it into a
// throwaway container and runs the engine's smoke probe.
func (k ContainerKind) Drill(ctx context.Context, ws Workspace, p Plan) Result {
	if p.Problem != "" {
		return Result{Status: db.DrillItemFailed, Error: p.Problem}
	}
	if ws.DumpPath == "" || ws.Dump == nil {
		return Result{Status: db.DrillItemFailed, Error: "The Database Dump was not restored"}
	}
	if err := checkDumpOnHost(k.kind, ws.DumpPath); err != nil {
		return Result{Status: db.DrillItemFailed, Error: "The Database Dump is damaged: " + err.Error()}
	}
	if ctx.Err() != nil {
		return Result{Status: db.DrillItemCancelled, Error: "Not tested: the Restore Drill stopped first"}
	}
	d, err := k.drivers.get()
	if err != nil {
		return Result{Status: db.DrillItemSkipped, Error: "Docker is not available to run the drill: " + err.Error()}
	}
	req := engine.DumpDrillRequest{
		Kind: k.kind, DumpPath: ws.DumpPath, ServerDir: ws.ServerDir,
		Image: ws.Dump.Image, Oplog: ws.Dump.Oplog, Limits: ContainerLimits(k.settings),
		CustomImage: ws.Item.DrillImage,
	}
	if name := ws.Item.DrillTarget; name != "" {
		if why := targetProblem(ws.Item, k.kind); why != "" {
			return Result{Status: db.DrillItemSkipped, DesignatedContainer: name, Error: why}
		}
		id := ws.Item.target.ContainerID
		req.Target = engine.DrillTargetRequest{Name: name, ID: id, JobContainers: ws.Item.jobContainers, Journal: ws.targetJournal}
		if hold := ws.holdTarget; hold != nil {
			req.Target.Hold = func(ctx context.Context) (engine.BackedUpContainers, func(), error) {
				return hold(ctx, name, id, k.kind)
			}
		}
	}
	res := d.DrillDatabaseDump(ctx, req)
	return Result{
		Status: res.Status, ImageRef: res.ImageRef, UsedTagFallback: res.UsedTagFallback, CustomImage: res.CustomImage,
		DesignatedContainer: res.DesignatedContainer, TargetChanged: res.TargetChanged, TargetCleanupFailed: res.TargetCleanupFailed,
		OOMKilled: res.OOMKilled, ProbeDetail: res.ProbeDetail, Error: res.Error,
	}
}

// targetProblem says why an item's Drill Target cannot be used for a dump
// of kind before Docker is asked: it is no longer designated, or was
// designated for another database.
func targetProblem(c Candidate, kind engine.DatabaseKind) string {
	t := c.target
	switch {
	case t.ContainerID == "":
		return fmt.Sprintf("Not tested: %s is no longer a drill target; designate it again in Disaster Recovery, or clear the item's drill target", c.DrillTarget)
	case !engine.SameDrillFamily(engine.DatabaseKind(t.DBKind), kind):
		return fmt.Sprintf("Not tested: the drill target %s is designated for %s dumps, not %s", c.DrillTarget, t.DBKind, kind)
	}
	return ""
}

// checkDumpOnHost checks the restored artefact's structure before any
// container starts: the MongoDB archive framing and the RDB header and
// checksum with #792's validators; a SQL dump must not be empty.
func checkDumpOnHost(kind engine.DatabaseKind, path string) error {
	f, err := os.Open(path) // #nosec G304 -- the dump the drill restored into its own staging
	if err != nil {
		return err
	}
	defer f.Close()
	switch kind {
	case engine.DatabaseMongoDB:
		_, err = engine.ValidateMongoArchive(f)
	case engine.DatabaseRedis, engine.DatabaseValkey:
		_, err = engine.ValidateRDB(f)
	default:
		var one [1]byte
		if _, rerr := io.ReadFull(f, one[:]); rerr != nil {
			err = fmt.Errorf("the dump is empty")
		}
	}
	return err
}
