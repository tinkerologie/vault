package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
	"github.com/tinkerologie/vault/internal/format"
)

// Docker Restore Drills (#794, ADR 0016).
//
// A Database Dump of PostgreSQL, MySQL/MariaDB, MongoDB or Redis/Valkey is
// proven restorable by replaying it into a throwaway server started from the
// image the backup recorded. The throwaway container is Vault's own and is
// isolated from everything else on the host:
//
//   - it is created from a local image only: the recorded image ID, then the
//     recorded digest, then the recorded tag (used_tag_fallback). Vault never
//     pulls an image for a drill;
//   - it has no network at all (NetworkMode "none"), no published ports, no
//     devices, no VolumesFrom and no restart policy;
//   - it is not privileged, cannot gain privileges (no-new-privileges), and
//     keeps only the capabilities the official images' entrypoints need to
//     hand their data directory to the database user;
//   - its only mounts are directories Vault created inside the drill's own
//     staging, one for every volume the image declares, so the server's data
//     never lands in an anonymous Docker volume or in docker.img;
//   - it is bounded in memory (swap off), CPU, processes and time;
//   - it is labelled vault.restore_drill=true, named vault-drill-*, and
//     removed with its volumes on every path; a reaper removes any left by a
//     crash, and only containers carrying the label;
//   - its credentials are generated for the drill and never logged; nothing
//     of the production container's environment is copied.

// DrillLabel marks a throwaway Restore Drill container. The reaper removes
// only containers carrying it with the value "true".
const DrillLabel = "vault.restore_drill"

// drillLabelKind records the engine a drill container tests.
const drillLabelKind = "vault.restore_drill.kind"

// DrillContainerPrefix starts every drill container's name.
const DrillContainerPrefix = "vault-drill-"

// Outcomes of DrillDatabaseDump. They match the Restore Drill item statuses.
const (
	DumpDrillPassed       = "passed"
	DumpDrillFailed       = "failed"
	DumpDrillSkipped      = "skipped"
	DumpDrillImageMissing = "skipped_image_missing"
	DumpDrillCancelled    = "cancelled"
)

// DumpDrillLimits bound one throwaway database container.
type DumpDrillLimits struct {
	// MemoryBytes is the memory limit; swap is the same, so the container
	// gets no swap.
	MemoryBytes int64
	// NanoCPUs is the CPU limit in 1e-9 CPUs.
	NanoCPUs int64
	// Pids bounds the processes and threads in the container.
	Pids int64
	// Timeout bounds the whole drill of one Database Dump: start, replay and
	// probes.
	Timeout time.Duration
}

// Default drill limits (#781): 1 GiB without swap, one CPU, 256 processes,
// 10 minutes per Database Dump.
const (
	DefaultDrillMemoryBytes = 1 << 30
	DefaultDrillNanoCPUs    = 1_000_000_000
	DefaultDrillPids        = 256
	DefaultDrillTimeout     = 10 * time.Minute
)

func (l DumpDrillLimits) withDefaults() DumpDrillLimits {
	if l.MemoryBytes <= 0 {
		l.MemoryBytes = DefaultDrillMemoryBytes
	}
	if l.NanoCPUs <= 0 {
		l.NanoCPUs = DefaultDrillNanoCPUs
	}
	if l.Pids <= 0 {
		l.Pids = DefaultDrillPids
	}
	if l.Timeout <= 0 {
		l.Timeout = DefaultDrillTimeout
	}
	return l
}

// DrillImage is the image the backup recorded for the container.
type DrillImage struct {
	// Ref is the container's Config.Image, usually a tag ("postgres:16").
	Ref string `json:"ref"`
	// ID is the image ID the container ran ("sha256:…").
	ID string `json:"id"`
	// RepoDigests are the image's registry digests at backup time.
	RepoDigests []string `json:"repo_digests,omitempty"`
}

// DumpDrillRequest asks for one Database Dump to be drilled.
type DumpDrillRequest struct {
	Kind DatabaseKind
	// DumpPath is the uncompressed dump, inside the drill staging.
	DumpPath string
	// ServerDir is an empty, Vault-created directory inside the drill
	// staging. The throwaway server's data directories are made under it,
	// and nothing else is mounted into the container.
	ServerDir string
	Image     DrillImage
	// Oplog replays a MongoDB archive's oplog (--oplogReplay).
	Oplog  bool
	Limits DumpDrillLimits
	// CustomImage is the drill image the operator chose for the Backup Item
	// (#855), used instead of the recorded one. It must already be on this
	// server and be an image of the dump's engine; it runs with the same
	// isolation as any drill container.
	CustomImage string
	// Target, when its Name is set, replays the dump into the operator's
	// Drill Target (#856) instead of a throwaway Drill Container. It is
	// exclusive with CustomImage.
	Target DrillTargetRequest
}

// DumpDrillResult is the outcome of one drill.
type DumpDrillResult struct {
	Status string
	// ImageRef names the local image the throwaway container ran.
	ImageRef        string
	UsedTagFallback bool
	// CustomImage: the drill ran, or tried, the operator's drill image.
	CustomImage bool
	OOMKilled   bool
	ProbeDetail string
	Error       string
	// DesignatedContainer names the Drill Target the drill ran, or tried to
	// run, in (#856).
	DesignatedContainer string
	// TargetChanged: the drill emptied the Drill Target's data (and
	// replayed into it, unless it failed first).
	TargetChanged bool
	// TargetCleanupFailed: putting the Drill Target's networks or run state
	// back failed; the result is failed whatever else happened.
	TargetCleanupFailed bool
}

// errDrillImageMissing: no local copy of the recorded image exists.
var errDrillImageMissing = errors.New("image not on this server")

// errDrillImageMismatch: only a local tag stood in for the recorded image,
// and its name is not one of the dump's engine.
var errDrillImageMismatch = errors.New("the local image with the recorded tag is not this engine's")

// drillImageMatchesKind reports whether an image name belongs to the dump's
// engine, by the same image-name detection the backup used. MySQL and
// MariaDB, and Redis and Valkey, read each other's dumps.
func drillImageMatchesKind(kind DatabaseKind, ref string) bool {
	family := func(k DatabaseKind) DatabaseKind {
		switch k {
		case DatabaseMariaDB:
			return DatabaseMySQL
		case DatabaseValkey:
			return DatabaseRedis
		}
		return k
	}
	got := DetectDatabaseByImage(ref)
	return got != DatabaseNone && family(got) == family(kind)
}

// drillPoll is how often a starting server is probed. A variable so tests
// can shorten it.
var drillPoll = time.Second

// drillRemoveTimeout bounds removing a drill container once the drill ends,
// cancelled or not.
var drillRemoveTimeout = time.Minute

// drillLogBytes bounds the container log kept for a failed drill.
const drillLogBytes = 4 << 10

// drillMaxVolumes bounds the volumes an image may declare.
const drillMaxVolumes = 16

// drillCaps are the only capabilities a drill container keeps: the official
// database images start as root, hand their data directory to the database
// user (chown, chmod, reading a directory it does not own) and drop to that
// user (setuid, setgid). Everything else Docker grants by default is dropped.
var drillCaps = []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "SETGID", "SETUID"}

// drillEngine is how one database engine is started, replayed and probed.
type drillEngine struct {
	label string
	// env is the throwaway server's environment, built from the drill's own
	// generated secret only.
	env func(s drillSecrets) []string
	// cmd overrides the image's command; nil keeps it.
	cmd func(dataDir string) []string
	// ready reports whether the server accepts work (one attempt).
	ready func(ctx context.Context, h *ContainerHandler, id string, s drillSecrets) error
	// replay loads the dump into the running server; nil for an engine that
	// loads it at start-up.
	replay func(ctx context.Context, h *ContainerHandler, id string, s drillSecrets, dump io.Reader, oplog bool) error
	// check runs after start-up and before the probe; nil for none.
	check func(ctx context.Context, h *ContainerHandler, id string, s drillSecrets) (string, error)
	// probe is the smoke query; it returns the probe detail.
	probe func(ctx context.Context, h *ContainerHandler, id string, s drillSecrets) (string, error)
	// placeDump puts the dump where the server reads it at start-up;
	// false for an engine replayed over exec.
	placeDump bool
	// afterStart, when set, runs once the server container has started and
	// before it is probed; a Drill Target (#856) checks there that no
	// network is attached.
	afterStart func(ctx context.Context, h *ContainerHandler, id string) error
	// server names the server in errors: "throwaway PostgreSQL" for a Drill
	// Container; empty means "throwaway " + label.
	server string
}

// drillSecrets are generated for one drill and never leave it.
type drillSecrets struct {
	User     string
	Password string
	// DataDir is the server's data directory inside the container (Redis).
	DataDir string
	Kind    DatabaseKind
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

const pgDrillReadyScript = `exec pg_isready -q -h 127.0.0.1 -U "$1" -d postgres`

// mysqlClientScript runs the mariadb client, or mysql on images without it.
const mysqlClientScript = `if command -v mariadb >/dev/null 2>&1; then exec mariadb "$@"; fi; exec mysql "$@"`

// mysqlAdminScript runs mariadb-admin, or mysqladmin on images without it.
const mysqlAdminScript = `if command -v mariadb-admin >/dev/null 2>&1; then exec mariadb-admin "$@"; fi; exec mysqladmin "$@"`

// The SQL servers are reached over loopback TCP, never the socket: the
// official entrypoints start a socket-only temporary server while they
// initialise, so a socket probe would answer before the real server runs.
var mysqlTCP = []string{"-h", "127.0.0.1", "--protocol=tcp", "-u", "root"}

func mysqlDrillEngine(label string) drillEngine {
	return drillEngine{
		label: label,
		env: func(s drillSecrets) []string {
			// The mariadb image reads both names; the mysql image the first.
			return []string{"MYSQL_ROOT_PASSWORD=" + s.Password, "MARIADB_ROOT_PASSWORD=" + s.Password}
		},
		ready: func(ctx context.Context, h *ContainerHandler, id string, s drillSecrets) error {
			cmd := append([]string{"sh", "-c", mysqlAdminScript, "sh", "ping"}, mysqlTCP...)
			return h.execInContainer(ctx, id, cmd, []string{"MYSQL_PWD=" + s.Password}, nil, io.Discard)
		},
		replay: func(ctx context.Context, h *ContainerHandler, id string, s drillSecrets, dump io.Reader, _ bool) error {
			// The client stops at the first error unless --force is given.
			cmd := append([]string{"sh", "-c", mysqlClientScript, "sh"}, mysqlTCP...)
			return h.execInContainer(ctx, id, cmd, []string{"MYSQL_PWD=" + s.Password}, dump, io.Discard)
		},
		probe: func(ctx context.Context, h *ContainerHandler, id string, s drillSecrets) (string, error) {
			cmd := append(append([]string{"sh", "-c", mysqlClientScript, "sh"}, mysqlTCP...), "-N", "-B", "-e", "SHOW DATABASES")
			out, err := h.execOutput(ctx, id, cmd, []string{"MYSQL_PWD=" + s.Password}, nil, execProbeLimit)
			if err != nil {
				return "", fmt.Errorf("SHOW DATABASES: %w", err)
			}
			var names []string
			for _, line := range strings.Split(out, "\n") {
				if n := strings.TrimSpace(line); n != "" {
					names = append(names, n)
				}
			}
			if len(names) == 0 {
				return "", errors.New("SHOW DATABASES returned nothing")
			}
			return fmt.Sprintf("SHOW DATABASES lists %d databases", len(names)), nil
		},
	}
}

var drillEngines = map[DatabaseKind]drillEngine{
	DatabasePostgres: {
		label: "PostgreSQL",
		env: func(s drillSecrets) []string {
			// A bootstrap superuser no dump can hold, so pg_dumpall's
			// CREATE ROLE statements never collide with it, and no extra
			// database (POSTGRES_DB defaults to the user's name).
			return []string{"POSTGRES_PASSWORD=" + s.Password, "POSTGRES_USER=" + s.User, "POSTGRES_DB=postgres"}
		},
		ready: func(ctx context.Context, h *ContainerHandler, id string, s drillSecrets) error {
			return h.execInContainer(ctx, id, []string{"sh", "-c", pgDrillReadyScript, "sh", s.User}, []string{"PGPASSWORD=" + s.Password}, nil, io.Discard)
		},
		replay: func(ctx context.Context, h *ContainerHandler, id string, s drillSecrets, dump io.Reader, _ bool) error {
			cmd := []string{"psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-h", "127.0.0.1", "-U", s.User, "-d", "postgres"}
			return h.execInContainer(ctx, id, cmd, []string{"PGPASSWORD=" + s.Password}, dump, io.Discard)
		},
		probe: func(ctx context.Context, h *ContainerHandler, id string, s drillSecrets) (string, error) {
			cmd := []string{"psql", "-X", "-A", "-t", "-h", "127.0.0.1", "-U", s.User, "-d", "postgres",
				"-c", "SELECT count(*) FROM pg_database WHERE NOT datistemplate"}
			out, err := h.execOutput(ctx, id, cmd, []string{"PGPASSWORD=" + s.Password}, nil, execProbeLimit)
			if err != nil {
				return "", fmt.Errorf("counting databases: %w", err)
			}
			n, err := strconv.Atoi(strings.TrimSpace(out))
			if err != nil || n < 1 {
				return "", fmt.Errorf("counting databases: unexpected reply %q", firstLine(out))
			}
			return fmt.Sprintf("pg_database lists %d databases (postgres included)", n), nil
		},
	},
	DatabaseMySQL:   mysqlDrillEngine("MySQL"),
	DatabaseMariaDB: mysqlDrillEngine("MariaDB"),
	DatabaseMongoDB: {
		label: "MongoDB",
		// No credentials: the server runs without authentication and is
		// reachable only on the container's own loopback.
		env: func(drillSecrets) []string { return nil },
		ready: func(ctx context.Context, h *ContainerHandler, id string, _ drillSecrets) error {
			out, err := h.execOutput(ctx, id, mongoShellCommand(MongoConnection{}, mongoReadyJS), nil, nil, execProbeLimit)
			if err == nil && !strings.Contains(out, "vault-ready") {
				err = errors.New("the server did not report ready")
			}
			return err
		},
		replay: func(ctx context.Context, h *ContainerHandler, id string, _ drillSecrets, dump io.Reader, oplog bool) error {
			return h.ReplayMongoArchive(ctx, id, MongoConnection{}, dump, oplog)
		},
		probe: func(ctx context.Context, h *ContainerHandler, id string, _ drillSecrets) (string, error) {
			js := `var r = db.adminCommand({listDatabases: 1}); if (!r.ok) { quit(1); } print("vault-dbs:" + r.databases.length);`
			out, err := h.execOutput(ctx, id, mongoShellCommand(MongoConnection{}, js), nil, nil, execProbeLimit)
			if err != nil {
				return "", fmt.Errorf("listDatabases: %w", err)
			}
			for _, line := range strings.Split(out, "\n") {
				if v, ok := strings.CutPrefix(strings.TrimSpace(line), "vault-dbs:"); ok {
					if n, err := strconv.Atoi(v); err == nil {
						return fmt.Sprintf("listDatabases lists %d databases", n), nil
					}
				}
			}
			return "", fmt.Errorf("listDatabases: unexpected reply %q", firstLine(out))
		},
	},
	DatabaseRedis:  redisDrillEngine(DatabaseRedis),
	DatabaseValkey: redisDrillEngine(DatabaseValkey),
}

// redisCheckScript runs the engine's RDB checker, or the other engine's on
// images that ship only one.
const redisCheckScript = `c="$1"; command -v "$c" >/dev/null 2>&1 || c="$2"; exec "$c" "$3"`

func redisDrillEngine(kind DatabaseKind) drillEngine {
	server, checker, alt, cli, label := "redis-server", "redis-check-rdb", "valkey-check-rdb", "redis-cli", "Redis"
	if kind == DatabaseValkey {
		server, checker, alt, cli, label = "valkey-server", "valkey-check-rdb", "redis-check-rdb", "valkey-cli", "Valkey"
	}
	conn := RedisConnection{CLI: cli, Port: 6379}
	return drillEngine{
		label:     label,
		placeDump: true,
		env:       func(drillSecrets) []string { return nil },
		cmd: func(dataDir string) []string {
			// Load dump.rdb from the drill's data directory, with AOF off
			// (an AOF would be loaded instead of the snapshot) and no saving,
			// on loopback only.
			return []string{server, "--dir", dataDir, "--dbfilename", "dump.rdb", "--appendonly", "no",
				"--save", "", "--bind", "127.0.0.1", "--port", "6379", "--protected-mode", "yes"}
		},
		ready: func(ctx context.Context, h *ContainerHandler, id string, _ drillSecrets) error {
			out, err := h.redisReply(ctx, id, conn, "PING")
			if err == nil && strings.TrimSpace(out) != "PONG" {
				err = fmt.Errorf("PING answered %q", firstLine(out))
			}
			return err
		},
		check: func(ctx context.Context, h *ContainerHandler, id string, s drillSecrets) (string, error) {
			cmd := []string{"sh", "-c", redisCheckScript, "sh", checker, alt, path.Join(s.DataDir, "dump.rdb")}
			if _, err := h.execOutput(ctx, id, cmd, nil, nil, execProbeLimit); err != nil {
				return "", fmt.Errorf("%s: %w", checker, err)
			}
			return checker + " passed", nil
		},
		probe: func(ctx context.Context, h *ContainerHandler, id string, _ drillSecrets) (string, error) {
			out, err := h.redisReply(ctx, id, conn, "DBSIZE")
			if err != nil {
				return "", fmt.Errorf("DBSIZE: %w", err)
			}
			n, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
			if err != nil || n < 0 {
				return "", fmt.Errorf("DBSIZE: unexpected reply %q", firstLine(out))
			}
			return fmt.Sprintf("PING answered PONG; DBSIZE %d keys", n), nil
		},
	}
}

// DrillsDatabaseKind reports whether kind's dumps are drilled in a container.
func DrillsDatabaseKind(kind DatabaseKind) bool {
	_, ok := drillEngines[kind]
	return ok
}

// resolveDrillImage finds a local copy of the recorded image, never pulling:
// the recorded image ID first, then a recorded digest of the same
// repository, then the tag (a fallback that may be newer code).
func (h *ContainerHandler) resolveDrillImage(ctx context.Context, kind DatabaseKind, img DrillImage) (id, ref string, tagFallback bool, err error) {
	try := func(r string) (string, bool, error) {
		res, err := h.cli.ImageInspect(ctx, r)
		if cerrdefs.IsNotFound(err) {
			return "", false, nil
		}
		if err != nil {
			return "", false, fmt.Errorf("checking for image %s: %w", r, err)
		}
		if res.ID == "" {
			return "", false, nil
		}
		return res.ID, true, nil
	}
	if strings.HasPrefix(img.ID, "sha256:") {
		if got, ok, err := try(img.ID); err != nil {
			return "", "", false, err
		} else if ok && got == img.ID {
			return got, describeDrillImage(img.Ref, got), false, nil
		}
	}
	if img.Ref != "" {
		if digestRef, derr := backupImageRef(img.Ref, img.RepoDigests); derr == nil {
			if got, ok, err := try(digestRef); err != nil {
				return "", "", false, err
			} else if ok {
				return got, digestRef, false, nil
			}
			if isDigestReference(img.Ref) {
				return "", "", false, errDrillImageMissing
			}
		}
		if got, ok, err := try(img.Ref); err != nil {
			return "", "", false, err
		} else if ok {
			// A tag is only a name: an imported or replicated point can
			// record any one. Run it only when it names the dump's engine.
			if !drillImageMatchesKind(kind, img.Ref) {
				return "", "", false, errDrillImageMismatch
			}
			return got, describeDrillImage(img.Ref, got), true, nil
		}
	}
	return "", "", false, errDrillImageMissing
}

// maxDrillImageRef bounds a custom drill image reference (#855).
const maxDrillImageRef = 255

// ValidateDrillImageRef checks the shape of a custom drill image reference
// (#855): a name[:tag][@digest] or an image ID, at most 255 characters of
// the characters Docker allows in one. Whether it exists and matches the
// dump's engine is checked when the drill runs.
func ValidateDrillImageRef(ref string) error {
	if ref == "" || len(ref) > maxDrillImageRef {
		return fmt.Errorf("a drill image must be an image name or ID of at most %d characters", maxDrillImageRef)
	}
	for i, r := range ref {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			strings.ContainsRune("._-/:@", r)
		if !ok || (i == 0 && !unicode.IsLetter(r) && !unicode.IsDigit(r)) {
			return fmt.Errorf("a drill image must be an image name such as postgres:16, or an image ID")
		}
	}
	return nil
}

// resolveCustomDrillImage finds the operator's drill image on this server,
// never pulling it, and checks it is an image of the dump's engine by its
// name or one of its local tags.
func (h *ContainerHandler) resolveCustomDrillImage(ctx context.Context, kind DatabaseKind, ref string) (id, display string, imageKind DatabaseKind, err error) {
	res, err := h.cli.ImageInspect(ctx, ref)
	if cerrdefs.IsNotFound(err) {
		return "", "", "", errDrillImageMissing
	}
	if err != nil {
		return "", "", "", fmt.Errorf("checking for image %s: %w", ref, err)
	}
	if res.ID == "" {
		return "", "", "", errDrillImageMissing
	}
	// The image's own engine, which may be the dump's sibling (Valkey for
	// Redis, MariaDB for MySQL); the dump's own engine wins when both match.
	for _, r := range append([]string{ref}, res.RepoTags...) {
		if !drillImageMatchesKind(kind, r) {
			continue
		}
		if got := DetectDatabaseByImage(r); imageKind == "" || got == kind {
			imageKind = got
		}
	}
	if imageKind == "" {
		return "", "", "", errDrillImageMismatch
	}
	return res.ID, describeDrillImage(ref, res.ID), imageKind, nil
}

func isDigestReference(ref string) bool { return strings.Contains(ref, "@sha256:") }

// describeDrillImage renders the image a drill ran: its tag and short ID.
func describeDrillImage(ref, id string) string {
	short := strings.TrimPrefix(id, "sha256:")
	if len(short) > 12 {
		short = short[:12]
	}
	if ref == "" {
		return "sha256:" + short
	}
	return fmt.Sprintf("%s (image %s)", ref, short)
}

// drillMount is one directory Vault mounts into a drill container.
type drillMount struct{ host, target string }

// drillDataDir is where an engine keeps its data inside the container:
// PGDATA from the image (the official default otherwise), /var/lib/mysql or
// /data/db.
func drillDataDir(kind DatabaseKind, imageEnv []string) string {
	switch kind {
	case DatabasePostgres:
		for _, e := range imageEnv {
			if v, ok := strings.CutPrefix(e, "PGDATA="); ok && path.IsAbs(v) && path.Clean(v) != "/" {
				return path.Clean(v)
			}
		}
		return "/var/lib/postgresql/data"
	case DatabaseMongoDB:
		return "/data/db"
	}
	return "/var/lib/mysql"
}

// coveredByVolume reports whether dir is a declared volume or inside one.
func coveredByVolume(volumes map[string]struct{}, dir string) bool {
	for v := range volumes {
		if dir == v || strings.HasPrefix(dir, strings.TrimSuffix(v, "/")+"/") {
			return true
		}
	}
	return false
}

// drillMounts creates one directory under serverDir for every volume the
// image declares (plus extra container paths), so the server writes only
// into the drill's staging. Ownership follows the image's user: root-run
// images get root-owned directories, whose data directory their entrypoint
// hands to the database user. They are 0711, because that user has to pass
// through one to a data directory further down, as in the PostgreSQL images
// from version 18 (#1095). An image with a numeric user gets them owned by it; an
// image with a named non-root user gets 0777 (the drill directory around
// them is 0700, so nothing else on the host can reach them).
func drillMounts(serverDir string, volumes map[string]struct{}, extra []string, user string) ([]drillMount, error) {
	want := map[string]bool{}
	for v := range volumes {
		want[v] = true
	}
	for _, e := range extra {
		want[e] = true
	}
	targets := make([]string, 0, len(want))
	for t := range want {
		if !path.IsAbs(t) || path.Clean(t) != t || t == "/" {
			return nil, fmt.Errorf("the image declares an unusable volume path %q", t)
		}
		targets = append(targets, t)
	}
	if len(targets) > drillMaxVolumes {
		return nil, fmt.Errorf("the image declares %d volumes; a Restore Drill mounts at most %d", len(targets), drillMaxVolumes)
	}
	sort.Strings(targets)
	uid, gid, numeric := numericImageUser(user)
	var out []drillMount
	for i, t := range targets {
		dir := filepath.Join(serverDir, fmt.Sprintf("vol-%d", i))
		if err := os.Mkdir(dir, 0o700); err != nil {
			return nil, fmt.Errorf("creating the drill server's data directory: %w", err)
		}
		switch {
		case numeric && uid != 0:
			if err := os.Chown(dir, uid, gid); err != nil {
				return nil, fmt.Errorf("handing the drill server's data directory to user %d: %w", uid, err)
			}
		case rootImageUser(user):
			if err := os.Chmod(dir, 0o711); err != nil { // #nosec G302 -- inside the 0700 drill directory
				return nil, fmt.Errorf("opening the drill server's data directory: %w", err)
			}
		case !numeric:
			if err := os.Chmod(dir, 0o777); err != nil { // #nosec G302 -- inside the 0700 drill directory; the image runs as a named user Vault cannot map
				return nil, fmt.Errorf("opening the drill server's data directory: %w", err)
			}
		}
		out = append(out, drillMount{host: dir, target: t})
	}
	return out, nil
}

// rootImageUser reports whether an image's User runs as root.
func rootImageUser(user string) bool {
	name, _, _ := strings.Cut(strings.TrimSpace(user), ":")
	return name == "" || name == "root" || name == "0"
}

// numericImageUser parses "uid[:gid]".
func numericImageUser(user string) (uid, gid int, ok bool) {
	u, g, hasGroup := strings.Cut(strings.TrimSpace(user), ":")
	uid, err := strconv.Atoi(u)
	if err != nil || uid < 0 {
		return 0, 0, false
	}
	gid = uid
	if hasGroup {
		if gid, err = strconv.Atoi(g); err != nil || gid < 0 {
			gid = 0
		}
	}
	return uid, gid, true
}

// mountFor returns the host directory mounted at the container path p or
// its nearest mounted parent.
func mountFor(mounts []drillMount, p string) (drillMount, bool) {
	best, found := drillMount{}, false
	for _, m := range mounts {
		if (p == m.target || strings.HasPrefix(p, m.target+"/")) && len(m.target) > len(best.target) {
			best, found = m, true
		}
	}
	return best, found
}

// drillHostConfig is the isolation every drill container runs with.
func drillHostConfig(mounts []drillMount, l DumpDrillLimits) *container.HostConfig {
	pids := l.Pids
	hc := &container.HostConfig{
		NetworkMode:   "none",
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled},
		// Kept so the exit code, OOM kill and log can be read; Vault
		// removes it itself.
		AutoRemove:  false,
		Privileged:  false,
		CapDrop:     []string{"ALL"},
		CapAdd:      append([]string(nil), drillCaps...),
		SecurityOpt: []string{"no-new-privileges:true"},
		IpcMode:     "private",
		// Under host memory pressure the kernel kills the drill first.
		OomScoreAdj: 500,
		LogConfig:   container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "1m", "max-file": "1"}},
		Resources: container.Resources{
			Memory:     l.MemoryBytes,
			MemorySwap: l.MemoryBytes,
			NanoCPUs:   l.NanoCPUs,
			PidsLimit:  &pids,
		},
	}
	for _, m := range mounts {
		hc.Mounts = append(hc.Mounts, mounttypes.Mount{
			Type: mounttypes.TypeBind, Source: m.host, Target: m.target,
			BindOptions: &mounttypes.BindOptions{Propagation: mounttypes.PropagationRPrivate},
		})
	}
	return hc
}

// DrillDatabaseDump proves one Database Dump restorable in a throwaway
// container (see the comment at the top of this file). It never returns an
// error: every outcome is in the result. The container and its volumes are
// removed before it returns, whatever happens, even after ctx is cancelled.
func (h *ContainerHandler) DrillDatabaseDump(ctx context.Context, req DumpDrillRequest) DumpDrillResult {
	eng, ok := drillEngines[req.Kind]
	if !ok {
		return DumpDrillResult{Status: DumpDrillSkipped, Error: fmt.Sprintf("Restore Drills for %s Database Dumps are not available", req.Kind)}
	}
	limits := req.Limits.withDefaults()
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, limits.Timeout)
	defer cancel()
	res := DumpDrillResult{}
	secrets := drillSecrets{Kind: req.Kind}
	// finish classifies an error: the caller stopping the drill, the drill's
	// own time limit, or a failure.
	finish := func(status, msg string) DumpDrillResult {
		switch {
		case parent.Err() != nil:
			res.Status, res.Error = DumpDrillCancelled, "Cancelled while the "+eng.label+" drill ran"
		case ctx.Err() != nil && status == DumpDrillFailed:
			res.Status, res.Error = DumpDrillFailed, fmt.Sprintf("The %s drill did not finish within %s: %s", eng.label, limits.Timeout, msg)
		default:
			res.Status, res.Error = status, msg
		}
		res.Error = summarizeDrillError(redactDrillSecret(res.Error, secrets.Password))
		return res
	}

	// dockerDown reports a Docker error while looking up the image: the
	// drill's own time limit running out (or the caller stopping it) is said
	// as such, never as Docker being unavailable.
	dockerDown := func(err error) DumpDrillResult {
		if ctx.Err() != nil {
			return finish(DumpDrillFailed, "Looking up the image timed out: "+err.Error())
		}
		return finish(DumpDrillSkipped, "Docker is not available to run the drill: "+err.Error())
	}
	if req.Target.Name != "" {
		if req.CustomImage != "" {
			return finish(DumpDrillSkipped, "Not tested: an item has either a drill image or a drill target, not both")
		}
		return h.drillIntoTarget(ctx, req, limits, &res, &secrets, finish)
	}
	if req.CustomImage != "" {
		res.CustomImage = true
		imageID, ref, imageKind, err := h.resolveCustomDrillImage(ctx, req.Kind, req.CustomImage)
		switch {
		case errors.Is(err, errDrillImageMismatch):
			res.ImageRef = req.CustomImage
			return finish(DumpDrillImageMissing, fmt.Sprintf("The drill image %s chosen for this item does not look like a %s image, so it was not used; choose an image of the dump's database", req.CustomImage, eng.label))
		case errors.Is(err, errDrillImageMissing):
			res.ImageRef = req.CustomImage
			return finish(DumpDrillImageMissing, fmt.Sprintf("The drill image %s chosen for this item is not on this server, and a Restore Drill never downloads one; pull it, then drill again", req.CustomImage))
		case err != nil:
			return dockerDown(err)
		}
		res.ImageRef = ref
		// Run the selected image's own server: a Redis image has no
		// valkey-server, and the reverse (#855).
		if own, ok := drillEngines[imageKind]; ok {
			eng = own
		}
		return h.drillWithImage(ctx, req, eng, limits, imageID, req.CustomImage, &res, &secrets, finish)
	}
	imageID, ref, tagFallback, err := h.resolveDrillImage(ctx, req.Kind, req.Image)
	switch {
	case errors.Is(err, errDrillImageMismatch):
		res.ImageRef = req.Image.Ref
		return finish(DumpDrillImageMissing, fmt.Sprintf("The image the backup recorded is gone, and the local image %s does not look like a %s image, so it was not used", displayRef(req.Image), eng.label))
	case errors.Is(err, errDrillImageMissing):
		res.ImageRef = req.Image.Ref
		return finish(DumpDrillImageMissing, fmt.Sprintf("The image %s is not on this server, and a Restore Drill never downloads one; pull it, or run the container once, then drill again", displayRef(req.Image)))
	case err != nil:
		return dockerDown(err)
	}
	res.ImageRef, res.UsedTagFallback = ref, tagFallback
	return h.drillWithImage(ctx, req, eng, limits, imageID, req.Image.Ref, &res, &secrets, finish)
}

// drillWithImage runs the drill in a throwaway container created from the
// local image imageID, isolated as the comment at the top of this file says.
// imageRef names the image, for the engine's data layout. res and secrets
// are the ones finish reports with.
func (h *ContainerHandler) drillWithImage(ctx context.Context, req DumpDrillRequest, eng drillEngine, limits DumpDrillLimits,
	imageID, imageRef string, res *DumpDrillResult, secrets *drillSecrets, finish func(status, msg string) DumpDrillResult) DumpDrillResult {
	dockerDown := func(err error) DumpDrillResult {
		if ctx.Err() != nil {
			return finish(DumpDrillFailed, "Looking up the image timed out: "+err.Error())
		}
		return finish(DumpDrillSkipped, "Docker is not available to run the drill: "+err.Error())
	}
	inspected, err := h.cli.ImageInspect(ctx, imageID)
	if err != nil {
		return dockerDown(err)
	}
	var volumes map[string]struct{}
	var user string
	var imageEnv []string
	if inspected.Config != nil {
		volumes, user, imageEnv = inspected.Config.Volumes, inspected.Config.User, inspected.Config.Env
	}

	pw, err := randomHex(24)
	if err != nil {
		return finish(DumpDrillFailed, "Could not generate the drill's credentials")
	}
	suffix, err := randomHex(6)
	if err != nil {
		return finish(DumpDrillFailed, "Could not generate the drill's credentials")
	}
	secrets.Password, secrets.User = pw, "vault_drill_"+suffix

	// The engine's data directory is always on a drill mount, so the
	// replayed data lands in the drill's staging, where the disk guard
	// watches it, never in the container's writable layer (docker.img).
	var extra []string
	if eng.placeDump {
		secrets.DataDir = RedisDataLayoutFor(req.Kind, imageRef, nil, nil).Dir
	} else {
		secrets.DataDir = drillDataDir(req.Kind, imageEnv)
	}
	if !coveredByVolume(volumes, secrets.DataDir) {
		extra = append(extra, secrets.DataDir)
	}
	mounts, err := drillMounts(req.ServerDir, volumes, extra, user)
	if err != nil {
		return finish(DumpDrillFailed, err.Error())
	}
	if eng.placeDump {
		m, _ := mountFor(mounts, secrets.DataDir)
		rel := strings.TrimPrefix(strings.TrimPrefix(secrets.DataDir, m.target), "/")
		if err := placeDrillDump(req.DumpPath, filepath.Join(m.host, filepath.FromSlash(rel)), user); err != nil {
			return finish(DumpDrillFailed, err.Error())
		}
	}

	cfg := &container.Config{
		Image:    imageID,
		Env:      eng.env(*secrets),
		Hostname: "vault-drill",
		// vault.exclude keeps the container out of every Job, even one that
		// adds new containers automatically, besides IsDrillContainer.
		Labels: map[string]string{DrillLabel: "true", drillLabelKind: string(req.Kind), VaultExcludeLabel: "true"},
	}
	if eng.cmd != nil {
		cfg.Cmd = eng.cmd(secrets.DataDir)
	}
	name := DrillContainerPrefix + string(req.Kind) + "-" + suffix
	created, err := h.cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: cfg, HostConfig: drillHostConfig(mounts, limits), Name: name})
	if err != nil {
		return finish(DumpDrillFailed, "Could not create the throwaway "+eng.label+" container: "+err.Error())
	}
	id := created.ID
	defer h.removeDrillContainer(context.WithoutCancel(ctx), id)
	log.Printf("engine: restore drill: started throwaway %s container %s from %s", eng.label, name, res.ImageRef)

	return h.runDrillServer(ctx, id, req, eng, limits, res, secrets, finish)
}

// runDrillServer starts the drill's server container id, waits for it,
// then runs the engine's snapshot check, replay and smoke probe. A failure
// reads the container's exit state and log for the error. Both the
// throwaway Drill Container and a Drill Target (#856) run through it.
func (h *ContainerHandler) runDrillServer(ctx context.Context, id string, req DumpDrillRequest, eng drillEngine, limits DumpDrillLimits,
	res *DumpDrillResult, secrets *drillSecrets, finish func(status, msg string) DumpDrillResult) DumpDrillResult {
	fail := func(stage string, err error) DumpDrillResult {
		st := h.drillContainerState(context.WithoutCancel(ctx), id)
		res.OOMKilled = st.OOMKilled
		msg := fmt.Sprintf("%s: %s", stage, summarizeDrillError(err.Error()))
		if st.OOMKilled {
			msg = fmt.Sprintf("%s: the database server ran out of its %s memory limit and was killed", stage, humanizeBytes(float64(limits.MemoryBytes)))
		} else if st.exited {
			msg = fmt.Sprintf("%s: the database server stopped (exit code %d)", stage, st.ExitCode)
		}
		if line := h.drillContainerLog(context.WithoutCancel(ctx), id); line != "" {
			msg += ". Server log: " + line
		}
		return finish(DumpDrillFailed, redactDrillSecret(msg, secrets.Password))
	}

	server := eng.server
	if server == "" {
		server = "throwaway " + eng.label
	}
	if _, err := h.cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return fail("Starting the "+server+" server failed", err)
	}
	if eng.afterStart != nil {
		if err := eng.afterStart(ctx, h, id); err != nil {
			return fail("The "+server+" server was stopped", err)
		}
	}
	if err := h.waitDrillReady(ctx, id, eng, *secrets); err != nil {
		return fail("The "+eng.label+" server did not start", err)
	}
	var details []string
	if eng.check != nil {
		d, err := eng.check(ctx, h, id, *secrets)
		if err != nil {
			return fail("Checking the snapshot failed", err)
		}
		details = append(details, d)
	}
	if eng.replay != nil {
		f, err := os.Open(req.DumpPath) // #nosec G304 -- the dump the drill restored into its own staging
		if err != nil {
			return finish(DumpDrillFailed, "Opening the restored dump failed: "+err.Error())
		}
		err = eng.replay(ctx, h, id, *secrets, f, req.Oplog)
		_ = f.Close()
		if err != nil {
			return fail("Replaying the dump failed", err)
		}
		details = append(details, "dump replayed")
	}
	d, err := eng.probe(ctx, h, id, *secrets)
	if err != nil {
		return fail("The smoke probe failed", err)
	}
	details = append(details, d)
	if st := h.drillContainerState(ctx, id); st.OOMKilled || st.exited {
		return fail("The database server stopped during the drill", errors.New("it is no longer running"))
	}
	res.ProbeDetail = redactDrillSecret(eng.label+": "+strings.Join(details, "; "), secrets.Password)
	res.Status = DumpDrillPassed
	return *res
}

func displayRef(img DrillImage) string {
	if img.Ref != "" {
		return img.Ref
	}
	if img.ID != "" {
		return img.ID
	}
	return "recorded by the backup"
}

// placeDrillDump moves the restored dump into the server's data directory
// as dump.rdb, readable by the image's user. Both are inside the drill's
// staging.
func placeDrillDump(dumpPath, dataDir, user string) error {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return fmt.Errorf("creating the drill server's data directory: %w", err)
	}
	dest := filepath.Join(dataDir, "dump.rdb")
	if err := os.Rename(dumpPath, dest); err != nil {
		return fmt.Errorf("placing the snapshot for the drill server: %w", err)
	}
	if uid, gid, ok := numericImageUser(user); ok && uid != 0 {
		return os.Chown(dest, uid, gid)
	}
	if !rootImageUser(user) {
		return os.Chmod(dest, 0o644) // #nosec G302 -- inside the 0700 drill directory
	}
	return nil
}

// waitDrillReady probes the server until it is ready, it stops, or ctx ends.
func (h *ContainerHandler) waitDrillReady(ctx context.Context, id string, eng drillEngine, s drillSecrets) error {
	var lastErr error
	for {
		if st := h.drillContainerState(ctx, id); st.exited {
			return errors.New("it stopped during start-up")
		}
		err := eng.ready(ctx, h, id, s)
		if err == nil {
			return nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return fmt.Errorf("not ready: %w", lastErr)
		case <-time.After(drillPoll):
		}
	}
}

type drillState struct {
	container.State
	exited bool
}

// drillContainerState reads the container's state; an unreadable state is
// treated as running so the caller's own error stands.
func (h *ContainerHandler) drillContainerState(ctx context.Context, id string) drillState {
	res, err := h.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil || res.Container.State == nil {
		return drillState{}
	}
	st := *res.Container.State
	return drillState{State: st, exited: !st.Running && (st.Status == container.StateExited || st.Status == container.StateDead || st.OOMKilled)}
}

// drillContainerLog returns the bounded, single-line tail of the container's
// log.
func (h *ContainerHandler) drillContainerLog(ctx context.Context, id string) string {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	rc, err := h.cli.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "40"})
	if err != nil || rc == nil {
		return ""
	}
	defer rc.Close()
	var buf bytes.Buffer
	w := limitWriter(&buf, drillLogBytes)
	if _, err := stdcopy.StdCopy(w, w, io.LimitReader(rc, 1<<20)); err != nil && buf.Len() == 0 {
		return ""
	}
	return lastDrillLogError(buf.String())
}

// drillDataLines mark server log and client error lines that quote the
// dump's own statements or row values; a drill row never keeps them.
var drillDataLines = []string{"STATEMENT:", "DETAIL:", "CONTEXT:", "QUERY:", "HINT:", "LINE ", "Failing row"}

func quotesDumpData(line string) bool {
	for _, m := range drillDataLines {
		if strings.Contains(line, m) {
			return true
		}
	}
	return false
}

// lastDrillLogError returns the server log's last error line (one naming an
// error, fatal or panic, MongoDB "s":"E"/"F", Redis "#"), never
// one quoting the dump's data, or "" when there is none.
func lastDrillLogError(logs string) string {
	lines := strings.Split(logs, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" || quotesDumpData(l) {
			continue
		}
		low := strings.ToLower(l)
		if strings.Contains(low, "error") || strings.Contains(low, "fatal") || strings.Contains(low, "panic") ||
			strings.Contains(l, `"s":"E"`) || strings.Contains(l, `"s":"F"`) || strings.Contains(l, " # ") {
			return strings.Join(strings.Fields(l), " ")
		}
	}
	return ""
}

// maxDrillErrorBytes caps a drill's stored error summary.
const maxDrillErrorBytes = 512

// summarizeDrillError keeps a drill's error short and free of dump data:
// lines quoting statements or row values are dropped, whitespace is folded
// and the text is cut at 512 bytes on a rune boundary.
func summarizeDrillError(msg string) string {
	var kept []string
	for _, l := range strings.Split(msg, "\n") {
		if quotesDumpData(l) {
			continue
		}
		kept = append(kept, l)
	}
	joined := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.Join(kept, " "))
	return format.Truncate(strings.Join(strings.Fields(joined), " "), maxDrillErrorBytes, "…")
}

// removeDrillContainer force-removes a drill container and its anonymous
// volumes, bounded by drillRemoveTimeout.
func (h *ContainerHandler) removeDrillContainer(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(ctx, drillRemoveTimeout)
	defer cancel()
	if _, err := h.cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !cerrdefs.IsNotFound(err) {
		log.Printf("engine: restore drill: removing throwaway container %s: %v (the reaper removes it later)", ShortID(id), err)
	}
}

// IsDrillContainer reports whether a container is a throwaway Restore Drill
// container Vault started: labelled vault.restore_drill=true with a drill
// kind Vault knows, and named vault-drill-<kind>-. A container that only
// copied the label is not one.
func IsDrillContainer(names []string, labels map[string]string) bool {
	if labels[DrillLabel] != "true" {
		return false
	}
	kind := DatabaseKind(labels[drillLabelKind])
	if _, ok := drillEngines[kind]; !ok {
		return false
	}
	for _, n := range names {
		if strings.HasPrefix(strings.TrimPrefix(n, "/"), DrillContainerPrefix+string(kind)+"-") {
			return true
		}
	}
	return false
}

// ReapDrillContainers removes every throwaway Restore Drill container
// (IsDrillContainer), with its anonymous volumes: ones a crashed or killed
// daemon left behind. No other container is touched. Call it only while no
// drill runs.
func (h *ContainerHandler) ReapDrillContainers(ctx context.Context) (int, error) {
	list, err := h.cli.ContainerList(ctx, client.ContainerListOptions{
		All: true, Filters: client.Filters{}.Add("label", DrillLabel+"=true"),
	})
	if err != nil {
		return 0, fmt.Errorf("listing Restore Drill containers: %w", err)
	}
	removed := 0
	var errs []error
	for _, c := range list.Items {
		// The daemon filtered by label; check the label, kind and name
		// again, so nothing Vault did not start is ever removed.
		if !IsDrillContainer(c.Names, c.Labels) {
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, drillRemoveTimeout)
		_, err := h.cli.ContainerRemove(rctx, c.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		cancel()
		if err != nil && !cerrdefs.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("removing %s: %w", ShortID(c.ID), err))
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

// redactDrillSecret removes the drill's generated password from text.
func redactDrillSecret(text, secret string) string {
	if secret == "" {
		return text
	}
	return strings.ReplaceAll(text, secret, "<redacted>")
}
