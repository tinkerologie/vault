package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/fsstat"
	"github.com/tinkerologie/vault/internal/safepath"
)

// Restore Drills into a Drill Target (#856, ADR 0016).
//
// A Drill Target is an existing container the operator designated, with an
// explicit confirmation, to have its data replaced on every drill. Instead of
// a throwaway Drill Container, the drill:
//
//  1. inspects the target and refuses anything ambiguous before touching it:
//     a container any Job backs up, a host or container: network mode, a
//     different database, unknown credentials, data not on exactly one
//     writable mount, a data directory at a share or appdata root or outside
//     the places a restore may write, or one another container also mounts;
//  2. stops it if it runs;
//  3. saves every network's configured endpoint settings (static IPv4/IPv6,
//     aliases, links, driver options, MAC, gateway priority) and disconnects
//     it from each;
//  4. empties the data directory and replays the dump with the target's own
//     credentials (a Redis/Valkey snapshot is placed before it starts);
//  5. starts it with no network, checks that none is attached, and runs the
//     same probe as a Drill Container.
//
// A deferred cleanup with a context detached from the drill's own runs on
// success, failure, cancellation and the time limit: it stops the target if
// the drill started it, reconnects every saved network with its saved
// settings and starts it again if it was running before.

// BackedUpContainers names every container a Job backs up, with the
// exclusions of each Job item that backs it up (one list per item).
type BackedUpContainers map[string][][]string

// BackedUpContainersFromItems collects the container items of the Jobs. An
// item whose settings cannot be read counts as excluding nothing.
func BackedUpContainersFromItems(items []db.JobItem) BackedUpContainers {
	b := BackedUpContainers{}
	for _, it := range items {
		if it.ItemType != "container" {
			continue
		}
		settings, err := it.ParsedSettings()
		if err != nil {
			settings = nil
		}
		b.Add(it.ItemName, settings)
	}
	return b
}

// Add records a Job item that backs up the container name.
func (b BackedUpContainers) Add(name string, settings map[string]any) {
	b[name] = append(b[name], containerExclusions(settings))
}

// Has reports whether a Job backs up the container name.
func (b BackedUpContainers) Has(name string) bool {
	_, ok := b[name]
	return ok
}

// Names lists the backed-up containers, sorted.
func (b BackedUpContainers) Names() []string {
	return slices.Sorted(maps.Keys(b))
}

// Excludes reports whether every Job item backing up name excludes the
// container-side path dest, so no Job backs up what is mounted there.
func (b BackedUpContainers) Excludes(name, dest string) bool {
	lists := b[name]
	if len(lists) == 0 {
		return false
	}
	for _, l := range lists {
		if !shouldExcludeMount(l, dest) {
			return false
		}
	}
	return true
}

// DrillTargetRequest names the Drill Target a drill replays into.
type DrillTargetRequest struct {
	// Name is the container's name.
	Name string
	// ID is the container ID recorded when it was designated; a container
	// recreated since is refused.
	ID string
	// JobContainers are the containers the Jobs back up. None of them may
	// be the target or share its data (checkDrillTargetMountShared).
	JobContainers BackedUpContainers
	// Hold, when set, is called right before the drill looks at the
	// target: it rechecks the target is still designated with ID and holds
	// it, so it cannot be removed as a target (and so claimed by a Job)
	// until release, which runs after the target is put back. It returns
	// the containers the Jobs back up now, which replace JobContainers.
	Hold func(ctx context.Context) (jobContainers BackedUpContainers, release func(), err error)
	// Journal, when set, keeps a record of how to put the target back from
	// before it changes until it is back, so start-up can finish the job
	// after a crash.
	Journal DrillTargetJournal
}

// DrillTargetRecovery is how to put a Drill Target back: the endpoint
// settings of each network it was on, and whether it was running.
type DrillTargetRecovery struct {
	ContainerID   string
	ContainerName string
	Networks      map[string]*network.EndpointSettings
	WasRunning    bool
}

// DrillTargetJournal persists DrillTargetRecovery records.
type DrillTargetJournal interface {
	// BeginDrillTargetRecovery records rec before the target changes. It
	// fails if a record for the container is already kept: an earlier
	// drill did not finish putting it back.
	BeginDrillTargetRecovery(ctx context.Context, rec DrillTargetRecovery) error
	// UpdateDrillTargetRecovery replaces the kept record.
	UpdateDrillTargetRecovery(ctx context.Context, rec DrillTargetRecovery) error
	// EndDrillTargetRecovery drops the record once the target is back.
	EndDrillTargetRecovery(ctx context.Context, containerID string) error
}

// DrillTargetInfo is what CheckDrillTarget found.
type DrillTargetInfo struct {
	ID   string
	Name string
	// Kind is the database the container runs.
	Kind DatabaseKind
}

// drillTargetStopTimeout is how long a target's server is given to stop.
var drillTargetStopTimeout = 60 * time.Second

// drillTargetCleanupTimeout bounds restoring the target's networks and run
// state once the drill ends, cancelled or not.
var drillTargetCleanupTimeout = 3 * time.Minute

// errDrillTargetMissing: the designated container is gone or was recreated.
var errDrillTargetMissing = errors.New("drill target missing")

// drillTargetPlan is everything the drill needs about a checked target.
type drillTargetPlan struct {
	id, name string
	kind     DatabaseKind
	// port is the SQL or MongoDB server's port when it is not the default
	// (0): the drill's clients are pointed at it.
	port    int
	image   string
	running bool
	// endpoints are the network endpoint settings to put back after the
	// drill, read before the target is stopped: Docker 29 reports no MAC
	// address for a stopped container, configured or not.
	endpoints map[string]*network.EndpointSettings
	// unknownMACs names networks of a stopped target with a static address
	// whose MAC address Docker does not report.
	unknownMACs []string
	// dataDir is the server's data directory inside the container and
	// hostDataDir its resolved host path, the only directory emptied.
	dataDir     string
	hostDataDir string
	redis       RedisDataLayout
	sql         dbCredentials
	mongo       MongoConnection
	redisConn   RedisConnection
}

// CheckDrillTarget checks that the container name can be a Drill Target for
// a dump of kind, by the same rules a drill applies before it touches the
// container. It changes nothing.
func (h *ContainerHandler) CheckDrillTarget(ctx context.Context, name string, kind DatabaseKind, jobContainers BackedUpContainers) (DrillTargetInfo, error) {
	if _, ok := drillEngines[kind]; !ok {
		return DrillTargetInfo{}, fmt.Errorf("Restore Drills for %s Database Dumps are not available", kind)
	}
	p, err := h.planDrillTarget(ctx, DrillTargetRequest{Name: name, JobContainers: jobContainers}, kind)
	if errors.Is(err, errDrillTargetMissing) {
		return DrillTargetInfo{}, fmt.Errorf("no container named %s exists", name)
	}
	if err != nil {
		return DrillTargetInfo{}, err
	}
	return DrillTargetInfo{ID: p.id, Name: p.name, Kind: p.kind}, nil
}

// DrillTargetCandidate is a database container the Drill targets picker
// offers, and whether it can be a Drill Target (#856).
type DrillTargetCandidate struct {
	Name     string
	Kind     DatabaseKind
	Eligible bool
	// Reason says why it cannot be one; empty when Eligible.
	Reason string
}

// maxDrillTargetCandidates bounds the containers inspected for the picker.
const maxDrillTargetCandidates = 500

// DrillTargetCandidates lists the database containers a drill can replay
// into, each checked by the rules CheckDrillTarget applies, sorted by name.
// It changes nothing.
func (h *ContainerHandler) DrillTargetCandidates(ctx context.Context, jobContainers BackedUpContainers) ([]DrillTargetCandidate, error) {
	list, err := h.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}
	out := []DrillTargetCandidate{}
	for i, c := range list.Items {
		if i >= maxDrillTargetCandidates || ctx.Err() != nil {
			break
		}
		if len(c.Names) == 0 || IsDrillContainer(c.Names, c.Labels) {
			continue
		}
		name := strings.TrimPrefix(c.Names[0], "/")
		res, err := h.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
		if err != nil || res.Container.Config == nil {
			continue
		}
		kind := DetectDatabase(res.Container.Config.Image, res.Container.Config.Env)
		if _, ok := drillEngines[kind]; !ok {
			continue
		}
		cand := DrillTargetCandidate{Name: name, Kind: kind, Eligible: true}
		if _, err := h.planDrillTarget(ctx, DrillTargetRequest{Name: name, JobContainers: jobContainers}, kind); err != nil {
			cand.Eligible, cand.Reason = false, err.Error()
			if errors.Is(err, errDrillTargetMissing) {
				cand.Reason = "it was removed or recreated while Vault checked it"
			}
		}
		out = append(out, cand)
	}
	if err := ctx.Err(); err != nil {
		// A shorter list would hide containers: the caller can retry.
		return nil, fmt.Errorf("checking the containers: Docker did not answer in time: %w", err)
	}
	slices.SortFunc(out, func(a, b DrillTargetCandidate) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// drillFamily maps MySQL/MariaDB and Redis/Valkey to one family each: they
// read each other's dumps.
func drillFamily(k DatabaseKind) DatabaseKind {
	switch k {
	case DatabaseMariaDB:
		return DatabaseMySQL
	case DatabaseValkey:
		return DatabaseRedis
	}
	return k
}

// SameDrillFamily reports whether dumps of a replay into servers of b: the
// same engine, or MySQL and MariaDB, or Redis and Valkey.
func SameDrillFamily(a, b DatabaseKind) bool { return drillFamily(a) == drillFamily(b) }

// planDrillTarget inspects the target and applies every rule that must hold
// before the drill touches it. It fails closed: anything it cannot confirm
// is refused.
func (h *ContainerHandler) planDrillTarget(ctx context.Context, t DrillTargetRequest, kind DatabaseKind) (drillTargetPlan, error) {
	if t.Name == "" {
		return drillTargetPlan{}, errDrillTargetMissing
	}
	res, err := h.cli.ContainerInspect(ctx, t.Name, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return drillTargetPlan{}, errDrillTargetMissing
	}
	if err != nil {
		return drillTargetPlan{}, fmt.Errorf("inspecting %s: %w", t.Name, err)
	}
	c := res.Container
	if c.Config == nil || c.HostConfig == nil || c.State == nil {
		return drillTargetPlan{}, fmt.Errorf("the description Docker returned of %s is incomplete", t.Name)
	}
	name := strings.TrimPrefix(c.Name, "/")
	if name != t.Name || (t.ID != "" && c.ID != t.ID) {
		return drillTargetPlan{}, errDrillTargetMissing
	}
	p := drillTargetPlan{id: c.ID, name: name, image: c.Config.Image, running: c.State.Running}
	p.endpoints, p.unknownMACs = drillTargetEndpoints(c.ID, c.NetworkSettings, c.HostConfig.NetworkMode.NetworkName(), res.Raw, c.State.Running)
	if IsDrillContainer([]string{c.Name}, c.Config.Labels) {
		return p, errors.New("it is a throwaway Drill Container")
	}
	if t.JobContainers.Has(name) {
		return p, errors.New("a Job backs it up; a drill would replace data that is being backed up")
	}
	if c.HostConfig.AutoRemove {
		return p, errors.New("it was created with --rm: Docker removes it when it stops, and a drill stops it")
	}
	if mode := c.HostConfig.NetworkMode; mode.IsHost() || mode.IsContainer() {
		return p, fmt.Errorf("it uses the %s network mode, which cannot be detached for a drill", string(mode))
	}
	if why := hostControlProblem(c.HostConfig, c.Mounts); why != "" {
		return p, errors.New(why)
	}
	env := c.Config.Env
	args := containerArgs(c.Config.Entrypoint, c.Config.Cmd)
	p.kind = DetectDatabase(c.Config.Image, env)
	if _, ok := drillEngines[p.kind]; !ok || drillFamily(p.kind) != drillFamily(kind) {
		return p, fmt.Errorf("it does not run a %s server (its image is %s)", drillEngines[kind].label, c.Config.Image)
	}

	var mounts []hostMount
	for _, m := range c.Mounts {
		if (m.Type == mounttypes.TypeBind || m.Type == mounttypes.TypeVolume) && filepath.IsAbs(m.Source) && m.Destination != "" {
			mounts = append(mounts, hostMount{Source: m.Source, Target: m.Destination})
		}
	}
	switch p.kind {
	case DatabasePostgres, DatabaseMySQL, DatabaseMariaDB:
		p.sql = databaseCredentials(p.kind, env)
		if p.sql.User == "" {
			return p, errors.New("its environment does not name a database user")
		}
		if p.kind != DatabasePostgres && !p.sql.IsRoot {
			return p, errors.New("it has no root password Vault can read (a random root password cannot be used)")
		}
		dir, why := targetDataDir(p.kind, env, args)
		if why != "" {
			return p, errors.New(why)
		}
		p.dataDir = dir
		if p.kind != DatabasePostgres {
			if why := mysqlConfigMount(c.Mounts); why != "" {
				return p, errors.New(why)
			}
		}
		if p.port, why = targetServerPort(p.kind, env, args); why != "" {
			return p, errors.New(why)
		}
	case DatabaseMongoDB:
		p.mongo = MongoConnectionFor(env, args)
		dir, why := targetDataDir(p.kind, env, args)
		if why != "" {
			return p, errors.New(why)
		}
		p.dataDir = dir
		port, why := targetServerPort(p.kind, env, args)
		if why != "" {
			return p, errors.New(why)
		}
		if port != 0 {
			p.mongo.Port = port
		}
	default:
		p.redisConn = RedisConnectionFor(p.kind, env, args)
		layout, why := redisPlacementLayout(dumpReplay{Kind: p.kind, Image: c.Config.Image, Env: env, Args: args, WorkingDir: c.Config.WorkingDir}, nil, mounts)
		switch {
		case why != "":
			return p, errors.New(why)
		case layout.AppendOnly:
			return p, errors.New("it runs with AOF persistence (appendonly yes) and would ignore the replayed snapshot")
		case !validRedisFileName(layout.DBFilename):
			return p, fmt.Errorf("its RDB file name %q is not a plain file name", layout.DBFilename)
		}
		p.redis, p.dataDir = layout, layout.Dir
		// The drill empties the data directory: a config file the server
		// is started with must not be in it. (A relative one was refused
		// above: Vault cannot read it.)
		files, _ := redisConfigFiles(p.kind, c.Config.Image, env, args)
		for _, f := range files {
			if _, inside := pathOverlaps(p.dataDir, path.Clean(f)); inside {
				return p, fmt.Errorf("its configuration %s is inside its data directory %s, which a drill empties", path.Clean(f), p.dataDir)
			}
		}
	}

	_, source, dest, ok := matchContainerMount(p.dataDir, nil, mounts)
	if !ok {
		return p, fmt.Errorf("its data directory %s is not on a mount, so Vault cannot replace it", p.dataDir)
	}
	for _, m := range c.Mounts {
		d := path.Clean(m.Destination)
		if d == dest && !m.RW {
			return p, fmt.Errorf("its data mount %s is read-only", dest)
		}
		// A second mount inside the data directory (a separate pg_wal, say)
		// would keep its old files through the wipe.
		if d != dest && strings.HasPrefix(d, strings.TrimSuffix(p.dataDir, "/")+"/") {
			return p, fmt.Errorf("%s is mounted separately inside its data directory %s; a drill empties only one mount, so use a single data mount", d, p.dataDir)
		}
		// The replay runs a stored dump's commands inside the container:
		// nothing outside its data may be writable there.
		if d != dest && m.RW && (m.Type == mounttypes.TypeBind || m.Type == mounttypes.TypeVolume) {
			return p, fmt.Errorf("it has another writable mount (%s); a replayed dump runs commands inside it, so mount that read-only or remove it", d)
		}
	}
	host, why := restoredHostPath(p.dataDir, nil, mounts)
	if why != "" {
		return p, fmt.Errorf("its data directory %s: %s", p.dataDir, why)
	}
	resolvedSource, err := evalExistingPrefix(source)
	if err != nil {
		return p, fmt.Errorf("resolving its data mount %s: %w", source, err)
	}
	for _, q := range []string{source, resolvedSource, host} {
		if why := drillTargetPathProblem(q); why != "" {
			return p, fmt.Errorf("its data mount %s %s", q, why)
		}
	}
	p.hostDataDir = host
	if err := h.checkDrillTargetMountShared(ctx, p.id, []string{filepath.Clean(source), resolvedSource}, t.JobContainers); err != nil {
		return p, err
	}
	return p, nil
}

// drillTargetPathProblem refuses a data path that is a share, pool or disk
// root, or a folder directly in one (such as /mnt/user/appdata): a drill
// empties only a container's own data directory, never a whole share.
func drillTargetPathProblem(p string) string {
	clean := filepath.Clean(p)
	if clean == "/" {
		return "is the filesystem root"
	}
	parts := strings.Split(strings.TrimPrefix(filepath.ToSlash(clean), "/"), "/")
	if parts[0] == "mnt" && len(parts) < 4 {
		return "is a share, pool or appdata root; a Drill Target needs its own data folder, such as /mnt/user/appdata/<name>"
	}
	if len(parts) < 3 {
		return "is too close to the filesystem root"
	}
	return ""
}

// unraidShareSpecial are the /mnt folders that are not user-share views:
// Unassigned Devices, remote mounts, add-ons and the root share.
var unraidShareSpecial = map[string]bool{"disks": true, "remotes": true, "addons": true, "rootshare": true}

// unraidShareView maps an Unraid path onto the user-share view of the same
// files: /mnt/user0/X, /mnt/diskN/X and a pool's /mnt/<pool>/X hold the same
// share folder as /mnt/user/X, and a pool or disk root covers every share.
// Other paths are returned cleaned.
func unraidShareView(p string) string {
	clean := path.Clean(filepath.ToSlash(p))
	rest, ok := strings.CutPrefix(clean, "/mnt/")
	if !ok {
		return clean
	}
	first, tail, _ := strings.Cut(rest, "/")
	if first == "" || first == "user" || unraidShareSpecial[first] {
		return clean
	}
	if tail == "" {
		return "/mnt/user"
	}
	return "/mnt/user/" + tail
}

// targetDataDir is the data directory a target's server uses: set on its
// command line (PostgreSQL -D, --data_directory or -c data_directory=; MySQL
// and MariaDB --datadir; MongoDB --dbpath) or in its environment (PGDATA),
// else the image default. A server pointed at a config file is refused:
// Vault does not read it, and it may move the data elsewhere.
func targetDataDir(kind DatabaseKind, env, args []string) (string, string) {
	dir := ""
	var configFlags, dirFlags []string
	switch kind {
	case DatabasePostgres:
		configFlags, dirFlags = []string{"--config-file", "--config_file", "config_file"}, []string{"-D", "--data-directory", "--data_directory", "data_directory"}
	case DatabaseMongoDB:
		configFlags, dirFlags = []string{"--config", "-f"}, []string{"--dbpath"}
	default:
		configFlags, dirFlags = []string{"--defaults-file", "--defaults-extra-file"}, []string{"--datadir"}
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if kind == DatabasePostgres && a == "-c" && i+1 < len(args) {
			i++
			a = args[i]
		}
		name, value, hasValue := strings.Cut(a, "=")
		if !hasValue && kind == DatabasePostgres && strings.HasPrefix(a, "-D") && len(a) > 2 {
			name, value, hasValue = "-D", a[2:], true
		}
		isConfig, isDir := slices.Contains(configFlags, name), slices.Contains(dirFlags, name)
		if !isConfig && !isDir {
			continue
		}
		if !hasValue {
			if i+1 >= len(args) {
				break
			}
			i++
			value = args[i]
		}
		if isConfig {
			return "", "its server reads a config file (" + value + ") that may set where its data is, which Vault does not check"
		}
		dir = value
	}
	if dir == "" {
		return drillDataDir(kind, env), ""
	}
	if !path.IsAbs(dir) {
		return "", fmt.Sprintf("its data directory %q is not an absolute path", dir)
	}
	return path.Clean(dir), ""
}

// targetServerPort returns the port a target's database server listens on
// (0 for the image default), read from its command line, which wins, and its
// environment, or why Vault cannot be sure how to reach it: a port it cannot
// parse, a server that does not listen on loopback, or (PostgreSQL) a moved
// socket. Ports in a config file need no reading: PostgreSQL's is in the data
// directory the drill empties (the entrypoint writes a fresh one), and a
// MySQL, MariaDB or MongoDB server pointed at a config file is refused.
func targetServerPort(kind DatabaseKind, env, args []string) (int, string) {
	tokens := serverArgTokens(args)
	var portText, listen string
	var hasPort, hasListen bool
	envNames := []string{"MONGODB_PORT_NUMBER"}
	switch kind {
	case DatabasePostgres:
		envNames = []string{"PGPORT", "POSTGRESQL_PORT_NUMBER"}
		for i := 0; i < len(tokens); i++ {
			tok := tokens[i]
			var setting string
			switch {
			case tok == "-c" || tok == "-p" || tok == "-h" || tok == "-k":
				if i+1 >= len(tokens) {
					continue
				}
				i++
				if tok == "-c" {
					setting = tokens[i]
				} else {
					setting = map[string]string{"-p": "port", "-h": "listen_addresses", "-k": "unix_socket_directories"}[tok] + "=" + tokens[i]
				}
			case strings.HasPrefix(tok, "-c") && len(tok) > 2:
				setting = tok[2:]
			case strings.HasPrefix(tok, "-p") && len(tok) > 2:
				setting = "port=" + tok[2:]
			case strings.HasPrefix(tok, "-h") && len(tok) > 2:
				setting = "listen_addresses=" + tok[2:]
			case strings.HasPrefix(tok, "-k") && len(tok) > 2:
				setting = "unix_socket_directories=" + tok[2:]
			case strings.HasPrefix(tok, "--"):
				setting = tok[2:]
			default:
				continue
			}
			name, value, _ := strings.Cut(setting, "=")
			value = strings.Trim(value, `'"`)
			switch strings.ReplaceAll(strings.ToLower(name), "-", "_") {
			case "port":
				portText, hasPort = value, true
			case "listen_addresses":
				listen, hasListen = value, true
			case "unix_socket_directories":
				return 0, "its server's socket is moved (" + value + "), so Vault cannot reach it"
			}
		}
	case DatabaseMySQL, DatabaseMariaDB:
		envNames = []string{"MYSQL_TCP_PORT", "MARIADB_PORT_NUMBER", "MYSQL_PORT_NUMBER"}
		for i := 0; i < len(tokens); i++ {
			tok := tokens[i]
			name, value, hasValue := strings.Cut(tok, "=")
			if strings.HasPrefix(name, "--") {
				name = "--" + strings.ReplaceAll(name[2:], "_", "-")
			}
			switch {
			case name == "--skip-networking":
				switch strings.ToUpper(value) {
				case "0", "OFF", "FALSE":
					// Networking stays on.
				default:
					return 0, "its server does not listen on TCP (--skip-networking), so Vault cannot reach it"
				}
			case name == "-P" || name == "--port" || name == "--bind-address":
				if !hasValue {
					if i+1 >= len(tokens) {
						continue
					}
					i++
					value = tokens[i]
				}
				if name == "--bind-address" {
					listen, hasListen = value, true
				} else {
					portText, hasPort = value, true
				}
			case strings.HasPrefix(tok, "-P") && len(tok) > 2:
				portText, hasPort = tok[2:], true
			}
		}
	default:
		portText, hasPort = flagValue(tokens, "--port")
		listen, hasListen = flagValue(tokens, "--bind_ip")
		if slices.Contains(tokens, "--bind_ip_all") {
			hasListen = false
		}
	}
	if !hasPort {
		for _, n := range envNames {
			if v := envValue(env, n); v != "" {
				portText, hasPort = v, true
				break
			}
		}
	}
	if hasListen && !listensOnLoopback(listen) {
		return 0, "its server listens only on " + listen + ", not on 127.0.0.1, so Vault cannot reach it"
	}
	if !hasPort {
		return 0, ""
	}
	port := portValue(strings.Trim(portText, `'"`))
	if port == 0 {
		return 0, fmt.Sprintf("Vault cannot tell which port its server listens on (%q)", portText)
	}
	return port, ""
}

// serverArgTokens splits a container's arguments into server options while
// keeping Docker's boundaries for option values: an argument that is a
// value ("listen_addresses=a, b") stays whole, spaces included, and one
// holding an option and its value ("-c port=5433") is split once. The
// command a shell runs (sh -c '...', bash -ec '...') is split into words as
// the shell would, quotes included, so an assignment or exec before the
// server ("TZ=UTC exec postgres -p 5433") does not hide its options.
func serverArgTokens(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if isShell(a) && i+2 < len(args) && shellCommandFlag.MatchString(args[i+1]) {
			out = append(out, a, args[i+1])
			out = append(out, shellWords(args[i+2])...)
			i += 2
			continue
		}
		sp := strings.IndexAny(a, " \t")
		if sp >= 0 && strings.HasPrefix(a, "-") && !strings.Contains(a[:sp], "=") {
			out = append(out, a[:sp], strings.TrimSpace(a[sp+1:]))
			continue
		}
		out = append(out, a)
	}
	return out
}

// shellCommandFlag matches a shell's option cluster that takes a command
// string: -c, -ec, -xec and the like.
var shellCommandFlag = regexp.MustCompile(`^-[A-Za-z]*c[A-Za-z]*$`)

// isShell reports whether a program is a POSIX shell.
func isShell(prog string) bool {
	switch path.Base(prog) {
	case "sh", "bash", "ash", "dash", "zsh":
		return true
	}
	return false
}

// shellWords splits a shell command line into words: whitespace separates
// them, single quotes keep text as it is, double quotes and a backslash
// escape. Expansions stay as written ($PORT), so a port Vault cannot know is
// refused rather than guessed. An unterminated quote falls back to fields.
func shellWords(line string) []string {
	var words []string
	var cur strings.Builder
	inWord := false
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
		case quote == '"':
			switch {
			case c == '"':
				quote = 0
			case c == '\\' && i+1 < len(line):
				i++
				cur.WriteByte(line[i])
			default:
				cur.WriteByte(c)
			}
		case c == '\'' || c == '"':
			quote, inWord = c, true
		case c == '\\' && i+1 < len(line):
			i++
			cur.WriteByte(line[i])
			inWord = true
		case c == ' ' || c == '\t' || c == '\n':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if quote != 0 {
		return strings.Fields(line)
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words
}

// hostControlSockets are host paths whose mount lets a container drive the
// host: Docker, containerd and libvirt.
var hostControlSockets = []string{
	"/var/run/docker.sock", "/run/docker.sock",
	"/var/run/containerd", "/run/containerd",
	"/var/run/libvirt", "/run/libvirt",
}

// hostControlProblem refuses a target that could control the host: a
// replay runs the dump's commands through the database client inside it
// (psql's \!, say), and a modified dump must not reach Docker or the host.
func hostControlProblem(hc *container.HostConfig, mounts []container.MountPoint) string {
	switch {
	case hc.Privileged:
		return "it runs privileged, so commands in a replayed dump could control the host"
	case hc.PidMode.IsHost():
		return "it shares the host's processes (pid: host), so commands in a replayed dump could reach them"
	}
	for _, c := range hc.CapAdd {
		switch strings.TrimPrefix(strings.ToUpper(c), "CAP_") {
		case "ALL", "SYS_ADMIN", "SYS_MODULE", "SYS_PTRACE", "SYS_RAWIO":
			return "it is given " + strings.ToUpper(c) + ", so commands in a replayed dump could control the host"
		}
	}
	for _, m := range mounts {
		if !filepath.IsAbs(m.Source) {
			continue
		}
		src := filepath.Clean(m.Source)
		for _, sock := range hostControlSockets {
			if _, inside := pathOverlaps(src, sock); inside {
				return "it mounts " + src + ", which reaches " + sock + ", so commands in a replayed dump could control the host"
			}
		}
	}
	return ""
}

// listensOnLoopback reports whether a listen-address list includes 127.0.0.1.
func listensOnLoopback(list string) bool {
	for _, a := range strings.Split(list, ",") {
		switch strings.Trim(strings.TrimSpace(a), `'"`) {
		// Vault reaches the server on 127.0.0.1, so an IPv6-only listener
		// (::1, or :: with IPV6_V6ONLY, as PostgreSQL sets) does not count.
		case "*", "0.0.0.0", "localhost", "127.0.0.1":
			return true
		}
	}
	return false
}

// mysqlConfigMount refuses a MySQL or MariaDB target with configuration
// mounted in: its port or data directory may be set there, which Vault does
// not read.
func mysqlConfigMount(mounts []container.MountPoint) string {
	for _, m := range mounts {
		d := path.Clean(m.Destination)
		if d == "/etc/mysql" || strings.HasPrefix(d, "/etc/mysql/") || strings.HasPrefix(d, "/etc/my.cnf") {
			return "it has configuration mounted at " + d + ", which may set its port or where its data is, and Vault does not read it"
		}
	}
	return ""
}

// pathOverlaps reports whether a and b are the same path or one contains the
// other, and whether b is a or inside it.
func pathOverlaps(a, b string) (overlap, inside bool) {
	sep := string(filepath.Separator)
	switch {
	case a == b:
		return true, true
	case a == sep:
		// The host root contains every absolute path.
		return true, true
	case b == sep:
		return true, false
	case strings.HasPrefix(b, a+string(filepath.Separator)):
		return true, true
	case strings.HasPrefix(a, b+string(filepath.Separator)):
		return true, false
	}
	return false, false
}

// checkDrillTargetMountShared refuses a target whose data another container
// shares (#856). Any container mounting the data, or a folder inside it,
// blocks it. A container a Job backs up also blocks it when it mounts a
// folder holding the data writable: it could change the data, and its backup
// would take in what the drill writes. A read-only mount of a folder holding
// the data (a monitor's ro "/", say) owns nothing there and does not block.
// A read-only mount every Job backing that container up excludes is ignored;
// a writable one never is, since the container can still write through it.
// Paths are compared through their Unraid share view, / included.
func (h *ContainerHandler) checkDrillTargetMountShared(ctx context.Context, id string, sources []string, jobContainers BackedUpContainers) error {
	list, err := h.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return fmt.Errorf("listing containers to check its data mount is not shared: %w", err)
	}
	for _, other := range list.Items {
		if other.ID == id {
			continue
		}
		name, backedUpAs := "", ""
		if len(other.Names) > 0 {
			name = strings.TrimPrefix(other.Names[0], "/")
		}
		for _, n := range other.Names {
			if jobContainers.Has(strings.TrimPrefix(n, "/")) {
				backedUpAs = strings.TrimPrefix(n, "/")
			}
		}
		labelExcludes := parseLabelExclusions(other.Labels)
		for _, m := range other.Mounts {
			if !filepath.IsAbs(m.Source) {
				continue
			}
			src := filepath.Clean(m.Source)
			access := "read-only"
			if m.RW {
				access = "writable"
			}
			excluded := !m.RW && backedUpAs != "" && m.Destination != "" &&
				(jobContainers.Excludes(backedUpAs, m.Destination) || shouldExcludeMount(labelExcludes, m.Destination))
			for _, s := range sources {
				overlap, inside := pathOverlaps(unraidShareView(s), unraidShareView(src))
				switch {
				case !overlap || excluded:
					continue
				case backedUpAs == "" && inside:
					return fmt.Errorf("its data mount %s is also mounted by the container %s", s, name)
				case backedUpAs == "":
					continue
				case inside && src == s:
					return fmt.Errorf("its data mount %s is shared: the backed-up container %s mounts it %s at %s", s, name, access, m.Destination)
				case inside:
					return fmt.Errorf("its data mount %s is shared: the backed-up container %s mounts %s %s at %s", s, name, src, access, m.Destination)
				case m.RW:
					return fmt.Errorf("its data mount %s is inside %s, which the backed-up container %s mounts writable at %s", s, src, name, m.Destination)
				}
			}
		}
	}
	return nil
}

// wipeDrillTargetData empties dir, the target's resolved data directory,
// through a root pinned on it, so a link inside cannot lead the removal
// elsewhere. The directory itself is kept with its owner and mode.
func wipeDrillTargetData(dir string) error {
	if why := drillTargetPathProblem(dir); why != "" {
		return fmt.Errorf("refusing to empty %s: it %s", dir, why)
	}
	root, err := safepath.OpenPinnedDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("opening the data directory: %w", err)
	}
	defer root.Close()
	f, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("reading the data directory: %w", err)
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		return fmt.Errorf("reading the data directory: %w", err)
	}
	for _, n := range names {
		if err := root.RemoveAll(n); err != nil {
			return fmt.Errorf("emptying the data directory: %w", err)
		}
	}
	return nil
}

// savedEndpoint keeps only the configured endpoint settings of a stopped
// container: Docker clears the operational ones (and any address it
// assigned) when a container stops, so what remains is what was set.
func savedEndpoint(id string, ep *network.EndpointSettings) *network.EndpointSettings {
	out := &network.EndpointSettings{GwPriority: ep.GwPriority, MacAddress: slices.Clone(ep.MacAddress)}
	if ep.IPAMConfig != nil {
		ipam := *ep.IPAMConfig
		ipam.LinkLocalIPs = slices.Clone(ep.IPAMConfig.LinkLocalIPs)
		out.IPAMConfig = &ipam
	}
	out.Aliases = slices.DeleteFunc(slices.Clone(ep.Aliases), func(a string) bool { return a == id || a == ShortID(id) })
	out.Links = slices.Clone(ep.Links)
	if len(ep.DriverOpts) > 0 {
		out.DriverOpts = maps.Clone(ep.DriverOpts)
	}
	return out
}

// drillTargetEndpoints saves each network endpoint of the target for its
// reconnect. A running container reports every endpoint's MAC address. A
// stopped one does not on Docker 29, so the legacy Config.MacAddress (from
// the raw inspect) stands in for the primary network's; an endpoint with a
// static address whose MAC is still unknown is listed in unknown, since its
// MAC may be configured and a reconnect without it would get a random one.
func drillTargetEndpoints(id string, ns *container.NetworkSettings, primary string, raw []byte, running bool) (map[string]*network.EndpointSettings, []string) {
	saved := map[string]*network.EndpointSettings{}
	if ns == nil {
		return saved, nil
	}
	var legacy network.HardwareAddr
	if !running && len(raw) > 0 {
		var cfg struct {
			Config struct {
				MacAddress string `json:"MacAddress"`
			} `json:"Config"`
		}
		if json.Unmarshal(raw, &cfg) == nil && cfg.Config.MacAddress != "" {
			if mac, err := net.ParseMAC(cfg.Config.MacAddress); err == nil {
				legacy = network.HardwareAddr(mac)
			}
		}
	}
	var unknown []string
	for n, ep := range ns.Networks {
		if ep == nil {
			continue
		}
		s := savedEndpoint(id, ep)
		if len(s.MacAddress) == 0 && n == primary && legacy != nil {
			s.MacAddress = slices.Clone(legacy)
		}
		static := s.IPAMConfig != nil && (s.IPAMConfig.IPv4Address.IsValid() || s.IPAMConfig.IPv6Address.IsValid())
		if !running && static && len(s.MacAddress) == 0 {
			unknown = append(unknown, n)
		}
		saved[n] = s
	}
	slices.Sort(unknown)
	return saved, unknown
}

// drillTargetState is what the deferred cleanup restores.
type drillTargetState struct {
	wasRunning bool
	// started: the drill started the target, so cleanup stops it first.
	started bool
	// networks are the saved endpoint settings, nil until saved.
	networks map[string]*network.EndpointSettings
}

// restoreDrillTarget puts the target back: stopped if the drill started it,
// every saved network reconnected with its saved settings, and running
// again if it was before. It tries every step and reports every failure.
func (h *ContainerHandler) restoreDrillTarget(ctx context.Context, p drillTargetPlan, st *drillTargetState) error {
	ctx, cancel := context.WithTimeout(ctx, drillTargetCleanupTimeout)
	defer cancel()
	var errs []error
	if st.started {
		if err := h.stopDrillTarget(ctx, p.id); err != nil {
			errs = append(errs, fmt.Errorf("stopping it after the drill: %w", err))
			// A replay may still run inside it: it must not get its
			// networks back until it has stopped.
			if res, ierr := h.cli.ContainerInspect(ctx, p.id, client.ContainerInspectOptions{}); ierr != nil || res.Container.State == nil || res.Container.State.Running {
				err := fmt.Errorf("%w; it may still be running the drill, so Vault left it disconnected", errors.Join(errs...))
				log.Printf("engine: restore drill: restoring drill target %s: %v", p.name, err)
				return err
			}
		}
	}
	if st.networks != nil {
		attached := map[string]bool{}
		if res, err := h.cli.ContainerInspect(ctx, p.id, client.ContainerInspectOptions{}); err == nil && res.Container.NetworkSettings != nil {
			for n := range res.Container.NetworkSettings.Networks {
				attached[n] = true
			}
		}
		for _, n := range slices.Sorted(maps.Keys(st.networks)) {
			if attached[n] {
				continue
			}
			if _, err := h.cli.NetworkConnect(ctx, n, client.NetworkConnectOptions{Container: p.id, EndpointConfig: st.networks[n]}); err != nil {
				errs = append(errs, fmt.Errorf("reconnecting network %s: %w", n, err))
			}
		}
	}
	if st.wasRunning {
		if res, err := h.cli.ContainerInspect(ctx, p.id, client.ContainerInspectOptions{}); err != nil || res.Container.State == nil || !res.Container.State.Running {
			if _, err := h.cli.ContainerStart(ctx, p.id, client.ContainerStartOptions{}); err != nil {
				errs = append(errs, fmt.Errorf("starting it again: %w", err))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		log.Printf("engine: restore drill: restoring drill target %s: %v", p.name, err)
		return err
	}
	log.Printf("engine: restore drill: drill target %s restored (networks %d, running %t)", p.name, len(st.networks), st.wasRunning)
	return nil
}

// RestoreInterruptedDrillTarget puts back a Drill Target a crash left
// mid-drill, from its recovery record, so the record can be cleared when it
// returns nil. A container removed or recreated since needs nothing. For
// the recorded container (same full ID): if it runs with none of its saved
// networks attached it may be the drill's server, so it is stopped first;
// every saved network not attached is reconnected (a crash between two
// disconnects or reconnects leaves only some); and it is started if it was
// running before. A container already back is left as it is. A target that
// will not stop stays disconnected and the error keeps the record.
func (h *ContainerHandler) RestoreInterruptedDrillTarget(ctx context.Context, rec DrillTargetRecovery) error {
	res, err := h.cli.ContainerInspect(ctx, rec.ContainerID, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		log.Printf("engine: restore drill: drill target %s is gone; nothing to put back", rec.ContainerName)
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspecting drill target %s: %w", rec.ContainerName, err)
	}
	c := res.Container
	if c.ID != rec.ContainerID {
		log.Printf("engine: restore drill: %s was recreated since its drill; nothing to put back", rec.ContainerName)
		return nil
	}
	attached := 0
	if c.NetworkSettings != nil {
		for n := range c.NetworkSettings.Networks {
			if _, ok := rec.Networks[n]; ok {
				attached++
			}
		}
	}
	running := c.State != nil && c.State.Running
	st := &drillTargetState{wasRunning: rec.WasRunning, started: running && attached == 0 && len(rec.Networks) > 0, networks: rec.Networks}
	return h.restoreDrillTarget(ctx, drillTargetPlan{id: rec.ContainerID, name: rec.ContainerName}, st)
}

func (h *ContainerHandler) stopDrillTarget(ctx context.Context, id string) error {
	secs := int(drillTargetStopTimeout / time.Second)
	_, err := h.cli.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &secs})
	return err
}

// drillIntoTarget runs the drill in the designated container req.Target
// (see the comment at the top of this file).
func (h *ContainerHandler) drillIntoTarget(ctx context.Context, req DumpDrillRequest, limits DumpDrillLimits, res *DumpDrillResult,
	secrets *drillSecrets, finish func(status, msg string) DumpDrillResult) (out DumpDrillResult) {
	res.DesignatedContainer = req.Target.Name
	label := drillEngines[req.Kind].label
	if req.Target.Hold != nil {
		jobContainers, release, err := req.Target.Hold(ctx)
		if err != nil {
			return finish(DumpDrillSkipped, fmt.Sprintf("Not tested: the drill target %s cannot be used: %s", req.Target.Name, err.Error()))
		}
		// Registered first, so it runs after the target is put back.
		defer release()
		req.Target.JobContainers = jobContainers
	}
	p, err := h.planDrillTarget(ctx, req.Target, req.Kind)
	switch {
	case errors.Is(err, errDrillTargetMissing):
		return finish(DumpDrillSkipped, fmt.Sprintf("The drill target %s is gone or was recreated since it was designated; designate it again in Disaster Recovery", req.Target.Name))
	case err != nil:
		if ctx.Err() != nil {
			return finish(DumpDrillFailed, "Checking the drill target timed out: "+err.Error())
		}
		return finish(DumpDrillSkipped, fmt.Sprintf("Not tested: the drill target %s cannot be used: %s", req.Target.Name, err.Error()))
	}
	if len(p.unknownMACs) > 0 {
		return finish(DumpDrillSkipped, fmt.Sprintf("Not tested: the drill target %s is stopped, and Docker does not report the MAC address of its static address on %s, "+
			"which reconnecting it after the drill could change; start %s before the drill so Vault can read it", p.name, strings.Join(p.unknownMACs, ", "), p.name))
	}
	if p.kind == DatabaseMongoDB && req.Oplog {
		// mongorestore refuses --oplogReplay with the namespace filters that
		// keep the target's own users, and without them its login would be
		// the source's, which Vault does not know.
		return finish(DumpDrillSkipped, fmt.Sprintf("Not tested: this MongoDB dump was taken from a replica set with its oplog, which cannot be replayed into the drill target %s while it keeps its own users; "+
			"clear the item's drill target to drill it in a throwaway container", p.name))
	}
	if why := targetSpaceProblem(p.hostDataDir, req.DumpPath); why != "" {
		return finish(DumpDrillSkipped, fmt.Sprintf("Not tested: the drill target %s %s", p.name, why))
	}
	eng := targetDrillEngine(p, drillEngines[p.kind].label)
	res.ImageRef = p.image
	switch p.kind {
	case DatabasePostgres, DatabaseMySQL, DatabaseMariaDB:
		secrets.Password = p.sql.Password
	case DatabaseMongoDB:
		secrets.Password = p.mongo.Password
	default:
		secrets.Password = p.redisConn.Password
	}
	secrets.DataDir = p.dataDir

	journal := req.Target.Journal
	rec := DrillTargetRecovery{ContainerID: p.id, ContainerName: p.name, Networks: p.endpoints, WasRunning: p.running}
	if journal != nil {
		if err := journal.BeginDrillTargetRecovery(ctx, rec); err != nil {
			return finish(DumpDrillSkipped, fmt.Sprintf("Not tested: Vault could not record how to put the drill target %s back, so it was not changed: %s", p.name, err.Error()))
		}
	}
	st := &drillTargetState{wasRunning: p.running}
	defer func() {
		out.TargetChanged = res.TargetChanged
		bg := context.WithoutCancel(ctx)
		err := h.restoreDrillTarget(bg, p, st)
		if err == nil {
			if journal != nil {
				if err := journal.EndDrillTargetRecovery(bg, p.id); err != nil {
					log.Printf("engine: restore drill: clearing the recovery record of drill target %s: %v", p.name, err)
				}
			}
			return
		}
		// The record stays, so start-up tries again. The warning leads, so
		// shortening the message never drops it.
		out.Status = DumpDrillFailed
		out.TargetCleanupFailed = true
		msg := "Putting the drill target " + p.name + " back failed (" + err.Error() + "); check its networks and state"
		if out.Error != "" {
			msg += ". " + out.Error
		}
		out.Error = summarizeDrillError(redactDrillSecret(msg, secrets.Password))
	}()
	log.Printf("engine: restore drill: replaying a %s dump into drill target %s", label, p.name)

	if p.running {
		if err := h.stopDrillTarget(ctx, p.id); err != nil {
			return finish(DumpDrillFailed, "Stopping the drill target failed: "+err.Error())
		}
	}
	stopped, err := h.cli.ContainerInspect(ctx, p.id, client.ContainerInspectOptions{})
	if err != nil {
		return finish(DumpDrillFailed, "Inspecting the stopped drill target failed: "+err.Error())
	}
	if stopped.Container.State != nil && stopped.Container.State.Running {
		return finish(DumpDrillFailed, "The drill target is still running after it was stopped")
	}
	// Put back the settings read before the stop (with their MAC addresses);
	// a network attached since then is saved as it is now.
	saved := maps.Clone(p.endpoints)
	if ns := stopped.Container.NetworkSettings; ns != nil {
		for n, ep := range ns.Networks {
			if _, ok := saved[n]; !ok && ep != nil {
				saved[n] = savedEndpoint(p.id, ep)
			}
		}
	}
	st.networks = saved
	if journal != nil && len(saved) != len(p.endpoints) {
		rec.Networks = saved
		if err := journal.UpdateDrillTargetRecovery(ctx, rec); err != nil {
			return finish(DumpDrillFailed, "Recording the drill target's networks failed: "+err.Error())
		}
	}
	for _, n := range slices.Sorted(maps.Keys(saved)) {
		if _, err := h.cli.NetworkDisconnect(ctx, n, client.NetworkDisconnectOptions{Container: p.id}); err != nil {
			return finish(DumpDrillFailed, fmt.Sprintf("Disconnecting the drill target from network %s failed: %v", n, err))
		}
	}
	res.TargetChanged = true
	if err := wipeDrillTargetData(p.hostDataDir); err != nil {
		return finish(DumpDrillFailed, err.Error())
	}
	if eng.placeDump {
		f, err := os.Open(req.DumpPath) // #nosec G304 -- the dump the drill restored into its own staging
		if err != nil {
			return finish(DumpDrillFailed, "Opening the restored dump failed: "+err.Error())
		}
		placed, err := PlaceRedisRDB(p.hostDataDir, p.redis, bounded.WithContext(ctx, f))
		_ = f.Close()
		switch {
		case err != nil:
			return finish(DumpDrillFailed, "Placing the snapshot in the drill target failed: "+err.Error())
		case !placed.Placed:
			return finish(DumpDrillFailed, "Placing the snapshot in the drill target failed: "+placed.Reason)
		}
	}
	st.started = true
	guarded, stopGuard := watchTargetSpace(ctx, p.hostDataDir)
	out = h.runDrillServer(guarded, p.id, req, eng, limits, res, secrets, finish)
	if stopGuard() {
		return finish(DumpDrillFailed, "Stopped: the drill target's filesystem ran low on free space; "+targetSpaceAdvice)
	}
	return out
}

// Free space on a Drill Target's filesystem (#856). A replay writes there,
// outside the drill's staging and its guard: the target must have room for
// twice the dump plus headroom (what it holds now is freed first), and the
// drill stops if the free space falls below targetSpaceFloor.
const (
	targetSpaceHeadroom = 1 << 30
	targetSpaceFloor    = 512 << 20
	targetSpaceAdvice   = "free space on the filesystem holding its data, or give it a data folder on a larger one"
)

// Seams for tests.
var (
	targetFreeSpace = defaultTargetFreeSpace
	targetSpacePoll = 5 * time.Second
)

func defaultTargetFreeSpace(path string) (uint64, error) {
	u, err := fsstat.Stat(path)
	return u.Free, err
}

// targetSpaceProblem says why the target's filesystem lacks room for the
// replay, or "".
func targetSpaceProblem(dataDir, dumpPath string) string {
	free, err := targetFreeSpace(dataDir)
	if err != nil {
		return "was not changed: Vault could not read the free space on its filesystem (" + err.Error() + ")"
	}
	var dump int64
	if fi, err := os.Stat(dumpPath); err == nil {
		dump = fi.Size()
	}
	var held int64
	_ = filepath.WalkDir(dataDir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, ierr := d.Info(); ierr == nil {
				held += fi.Size()
			}
		}
		return nil
	})
	need := uint64(2*max(dump, 0)) + targetSpaceHeadroom
	if free+uint64(max(held, 0)) < need {
		return fmt.Sprintf("was not changed: its filesystem has %s free (%s more once its data is emptied), and the replay needs about %s; %s",
			humanizeBytes(float64(free)), humanizeBytes(float64(held)), humanizeBytes(float64(need)), targetSpaceAdvice)
	}
	return ""
}

// watchTargetSpace cancels the returned context when the free space on the
// target's filesystem falls below targetSpaceFloor. stop ends the watch
// and reports whether it cancelled.
func watchTargetSpace(ctx context.Context, dataDir string) (context.Context, func() bool) {
	ctx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	var low atomic.Bool
	go func() {
		t := time.NewTicker(targetSpacePoll)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				if free, err := targetFreeSpace(dataDir); err == nil && free < targetSpaceFloor {
					low.Store(true)
					cancel(errTargetLowSpace)
					return
				}
			}
		}
	}()
	return ctx, func() bool {
		close(done)
		cancel(nil)
		return low.Load()
	}
}

var errTargetLowSpace = errors.New("the drill target's filesystem ran low on free space")

// mongoTargetKeptNamespaces are left out of a replay into a MongoDB Drill
// Target: its admin users, roles and auth schema version stay its own.
var mongoTargetKeptNamespaces = []string{"admin.system.users", "admin.system.roles", "admin.system.version"}

// mongoPasswordEnv carries a Drill Target's MongoDB password to the shell
// through the exec environment, never the command line.
const mongoPasswordEnv = "VAULT_MONGO_PASSWORD"

// mongoShellLoginJS logs the shell in as c's user, reading the password from
// mongoPasswordEnv: process.env in mongosh, _getEnv in the legacy shell. The
// shell exits 2 when the login fails. JSON string literals are valid
// JavaScript ones, so the names cannot break out of the script.
func mongoShellLoginJS(c MongoConnection) string {
	authDB := c.AuthDB
	if authDB == "" {
		authDB = "admin"
	}
	user, _ := json.Marshal(c.User) // a string always marshals
	src, _ := json.Marshal(authDB)
	return `var vaultPw = (typeof process !== "undefined" && process.env) ? process.env.` + mongoPasswordEnv +
		` : (typeof _getEnv === "function" ? _getEnv("` + mongoPasswordEnv + `") : undefined);` +
		` if (!vaultPw || !db.getSiblingDB(` + string(src) + `).auth(` + string(user) + `, vaultPw)) { quit(2); } `
}

// targetDrillEngine probes and replays into a Drill Target with its own
// credentials.
func targetDrillEngine(p drillTargetPlan, label string) drillEngine {
	eng := drillEngine{label: label, server: "drill target's " + label}
	eng.afterStart = func(ctx context.Context, h *ContainerHandler, id string) error {
		names, err := h.drillTargetNetworks(ctx, id)
		if err != nil {
			return fmt.Errorf("checking it has no network: %w", err)
		}
		if len(names) > 0 {
			return fmt.Errorf("it started with a network attached (%s), so the drill stopped", strings.Join(names, ", "))
		}
		return nil
	}
	switch p.kind {
	case DatabasePostgres:
		creds := p.sql
		env := []string{}
		if creds.Password != "" {
			env = append(env, "PGPASSWORD="+creds.Password)
		}
		if p.port != 0 {
			// psql and pg_isready use it for the socket and TCP alike.
			env = append(env, "PGPORT="+strconv.Itoa(p.port))
		}
		eng.ready = func(ctx context.Context, h *ContainerHandler, id string, _ drillSecrets) error {
			return h.execInContainer(ctx, id, []string{"sh", "-c", pgDrillReadyScript, "sh", creds.User}, env, nil, io.Discard)
		}
		eng.replay = func(ctx context.Context, h *ContainerHandler, id string, _ drillSecrets, dump io.Reader, _ bool) error {
			// The local socket, like the probe: the dump's ALTER ROLE may give
			// the target's own user the source's password mid-replay, and a
			// later \connect over TCP would then be refused.
			cmd := []string{"psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-U", creds.User, "-d", "postgres"}
			return h.execInContainer(ctx, id, cmd, env, newPGBootstrapFilter(dump, creds.User, pgBootstrapDatabase(creds)), io.Discard)
		}
		eng.probe = func(ctx context.Context, h *ContainerHandler, id string, _ drillSecrets) (string, error) {
			// The local socket: the dump's ALTER ROLE may have given the
			// target's own user the source's password.
			cmd := []string{"psql", "-X", "-A", "-t", "-U", creds.User, "-d", "postgres",
				"-c", "SELECT count(*) FROM pg_database WHERE NOT datistemplate"}
			out, err := h.execOutput(ctx, id, cmd, env, nil, execProbeLimit)
			if err != nil {
				return "", fmt.Errorf("counting databases: %w", err)
			}
			n, err := strconv.Atoi(strings.TrimSpace(out))
			if err != nil || n < 1 {
				return "", fmt.Errorf("counting databases: unexpected reply %q", firstLine(out))
			}
			return fmt.Sprintf("pg_database lists %d databases (postgres included)", n), nil
		}
	case DatabaseMySQL, DatabaseMariaDB:
		creds := p.sql
		env := []string{"MYSQL_PWD=" + creds.Password}
		tcp := []string{"-h", "127.0.0.1", "--protocol=tcp", "-u", creds.User}
		if p.port != 0 {
			tcp = append(tcp, "--port="+strconv.Itoa(p.port))
		}
		eng.ready = func(ctx context.Context, h *ContainerHandler, id string, _ drillSecrets) error {
			return h.execInContainer(ctx, id, append([]string{"sh", "-c", mysqlAdminScript, "sh", "ping"}, tcp...), env, nil, io.Discard)
		}
		eng.replay = func(ctx context.Context, h *ContainerHandler, id string, _ drillSecrets, dump io.Reader, _ bool) error {
			return h.execInContainer(ctx, id, append([]string{"sh", "-c", mysqlClientScript, "sh"}, tcp...), env, dump, io.Discard)
		}
		eng.probe = func(ctx context.Context, h *ContainerHandler, id string, s drillSecrets) (string, error) {
			cmd := append(append([]string{"sh", "-c", mysqlClientScript, "sh"}, tcp...), "-N", "-B", "-e", "SHOW DATABASES")
			out, err := h.execOutput(ctx, id, cmd, env, nil, execProbeLimit)
			if err != nil {
				return "", fmt.Errorf("SHOW DATABASES: %w", err)
			}
			n := 0
			for _, line := range strings.Split(out, "\n") {
				if strings.TrimSpace(line) != "" {
					n++
				}
			}
			if n == 0 {
				return "", errors.New("SHOW DATABASES returned nothing")
			}
			return fmt.Sprintf("SHOW DATABASES lists %d databases", n), nil
		}
	case DatabaseMongoDB:
		conn := p.mongo
		eng.ready = func(ctx context.Context, h *ContainerHandler, id string, _ drillSecrets) error {
			out, err := h.execOutput(ctx, id, mongoShellCommand(conn, mongoReadyJS), nil, nil, execProbeLimit)
			if err == nil && !strings.Contains(out, "vault-ready") {
				err = errors.New("the server did not report ready")
			}
			return err
		}
		eng.replay = func(ctx context.Context, h *ContainerHandler, id string, _ drillSecrets, dump io.Reader, oplog bool) error {
			// The target keeps its own users, roles and auth schema, so its
			// own login still works after the replay (#856).
			tool := []string{"mongorestore", "--archive", "--drop"}
			for _, ns := range mongoTargetKeptNamespaces {
				tool = append(tool, "--nsExclude="+ns)
			}
			if oplog {
				tool = append(tool, "--oplogReplay")
			}
			return h.runMongoTool(ctx, id, conn, tool, dump, io.Discard)
		}
		eng.probe = func(ctx context.Context, h *ContainerHandler, id string, s drillSecrets) (string, error) {
			js := `var r = db.adminCommand({listDatabases: 1}); if (!r.ok) { quit(1); } print("vault-dbs:" + r.databases.length);`
			var env []string
			if conn.Authenticated() {
				js, env = mongoShellLoginJS(conn)+js, []string{mongoPasswordEnv + "=" + conn.Password}
			}
			out, err := h.execOutput(ctx, id, mongoShellCommand(conn, js), env, nil, execProbeLimit)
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
		}
	default:
		conn := p.redisConn
		checker, alt := "redis-check-rdb", "valkey-check-rdb"
		if p.kind == DatabaseValkey {
			checker, alt = alt, checker
		}
		rdb := path.Join(p.redis.Dir, p.redis.DBFilename)
		eng.placeDump = true
		eng.ready = func(ctx context.Context, h *ContainerHandler, id string, _ drillSecrets) error {
			out, err := h.redisReply(ctx, id, conn, "PING")
			if err == nil && strings.TrimSpace(out) != "PONG" {
				err = fmt.Errorf("PING answered %q", firstLine(out))
			}
			return err
		}
		eng.check = func(ctx context.Context, h *ContainerHandler, id string, _ drillSecrets) (string, error) {
			if _, err := h.execOutput(ctx, id, []string{"sh", "-c", redisCheckScript, "sh", checker, alt, rdb}, nil, nil, execProbeLimit); err != nil {
				return "", fmt.Errorf("%s: %w", checker, err)
			}
			return checker + " passed", nil
		}
		eng.probe = func(ctx context.Context, h *ContainerHandler, id string, _ drillSecrets) (string, error) {
			out, err := h.redisReply(ctx, id, conn, "DBSIZE")
			if err != nil {
				return "", fmt.Errorf("DBSIZE: %w", err)
			}
			n, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
			if err != nil || n < 0 {
				return "", fmt.Errorf("DBSIZE: unexpected reply %q", firstLine(out))
			}
			return fmt.Sprintf("PING answered PONG; DBSIZE %d keys", n), nil
		}
	}
	return eng
}

// pgBootstrapDatabase is the database the postgres image's entrypoint
// creates on an empty data directory: POSTGRES_DB, else the user's name.
func pgBootstrapDatabase(c dbCredentials) string {
	if c.Database != "" {
		return c.Database
	}
	return c.User
}

// pgSimpleIdent is an identifier pg_dump writes without quotes.
var pgSimpleIdent = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// pgIdentForms are the ways pg_dumpall may write name: quoted, and bare
// when it needs no quotes.
func pgIdentForms(name string) []string {
	forms := []string{`"` + strings.ReplaceAll(name, `"`, `""`) + `"`}
	if pgSimpleIdent.MatchString(name) {
		forms = append(forms, name)
	}
	return forms
}

// pgBootstrapFilter drops the statements of a pg_dumpall script that collide
// with what the target's entrypoint created on its empty data directory:
// CREATE ROLE for the target's own user, ALTER ROLE ... WITH for it (which
// would give it the source's password and attributes), and CREATE DATABASE
// for its bootstrap database. Every other line, COPY data included, passes
// unchanged, so the replay still stops at the first real error.
type pgBootstrapFilter struct {
	src      *bufio.Reader
	lines    [][]byte // whole lines dropped
	prefixes [][]byte // line prefixes dropped
	members  []string // roles whose grants to each other are dropped
	pending  []byte
	midLine  bool
	inCopy   bool
	// SQL quoting carried across lines: a dollar-quoted body (its tag) or
	// a single-quoted string. A line that starts inside one is data, never
	// a statement.
	inDollar bool
	tag      string
	inSingle bool
	err      error
	// statement, when set, sees each line that can start a statement.
	statement func(line string)
	// dropTemplate1 leaves out the part of the script that fills template1.
	dropTemplate1 bool
	inTemplate1   bool
	// dropping is set inside a value that a dropped statement opened.
	dropping bool
}

// pgDollarTag matches a dollar-quote delimiter: $$ or $tag$.
var pgDollarTag = regexp.MustCompile(`^\$([A-Za-z_][A-Za-z0-9_]*)?\$`)

// scan tracks the quoting state through one line of SQL.
func (f *pgBootstrapFilter) scan(line []byte) {
	inDouble := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case f.inDollar:
			if end := "$" + f.tag + "$"; bytes.HasPrefix(line[i:], []byte(end)) {
				f.inDollar = false
				i += len(end) - 1
			}
		case f.inSingle:
			if c == '\'' {
				if i+1 < len(line) && line[i+1] == '\'' {
					i++
				} else {
					f.inSingle = false
				}
			}
		case inDouble:
			if c == '"' {
				inDouble = false
			}
		case c == '-' && i+1 < len(line) && line[i+1] == '-':
			return
		case c == '\'':
			f.inSingle = true
		case c == '"':
			inDouble = true
		case c == '$' && (i == 0 || !isPGIdentByte(line[i-1])):
			if m := pgDollarTag.FindSubmatch(line[i:]); m != nil {
				f.inDollar, f.tag = true, string(m[1])
				i += len(m[0]) - 1
			}
		}
	}
}

func isPGIdentByte(c byte) bool {
	return c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func newPGBootstrapFilter(r io.Reader, user, database string) *pgBootstrapFilter {
	f := &pgBootstrapFilter{src: bufio.NewReaderSize(r, 64<<10)}
	for _, u := range pgIdentForms(user) {
		f.lines = append(f.lines, []byte("CREATE ROLE "+u+";"))
		// The target's own role keeps its password and attributes, so its
		// login is unchanged by the drill.
		f.prefixes = append(f.prefixes, []byte("ALTER ROLE "+u+" WITH "))
	}
	if database != "" && database != "postgres" && database != "template0" && database != "template1" {
		for _, d := range pgIdentForms(database) {
			f.prefixes = append(f.prefixes, []byte("CREATE DATABASE "+d+" "), []byte("CREATE DATABASE "+d+";"))
		}
	}
	return f
}

// newPGReloadFilter drops what a restored cluster already has from a pg_dumpall
// script: CREATE ROLE and CREATE TABLESPACE for the given names. The roles also
// keep their settings and memberships, which can be newer than the dump. Settings
// for one database stay in the script, because they go with that database.
func newPGReloadFilter(r io.Reader, roles, tablespaces []string) *pgBootstrapFilter {
	f := &pgBootstrapFilter{src: bufio.NewReaderSize(r, 64<<10)}
	for _, role := range roles {
		for _, form := range pgIdentForms(role) {
			f.lines = append(f.lines, []byte("CREATE ROLE "+form+";"))
			f.prefixes = append(f.prefixes, []byte("ALTER ROLE "+form+" WITH "), []byte("ALTER ROLE "+form+" SET "))
			f.members = append(f.members, form)
		}
	}
	for _, space := range tablespaces {
		for _, form := range pgIdentForms(space) {
			f.prefixes = append(f.prefixes, []byte("CREATE TABLESPACE "+form+" "))
		}
	}
	return f
}

func (f *pgBootstrapFilter) Read(p []byte) (int, error) {
	for len(f.pending) == 0 {
		if f.err != nil {
			return 0, f.err
		}
		chunk, err := f.src.ReadSlice('\n')
		lineStart := !f.midLine
		if errors.Is(err, bufio.ErrBufferFull) {
			// A line longer than the buffer is never one of the short
			// statements dropped; it passes in pieces.
			f.midLine = true
			if f.scanPiece(chunk) {
				continue
			}
			f.pending = append(f.pending[:0], chunk...)
			continue
		}
		f.midLine = false
		if !lineStart && f.scanPiece(chunk) {
			f.err = err
			continue
		}
		if err != nil {
			f.err = err
		}
		if lineStart && f.drop(chunk) {
			continue
		}
		f.pending = append(f.pending[:0], chunk...)
	}
	n := copy(p, f.pending)
	f.pending = f.pending[n:]
	return n, nil
}

// scanPiece scans a part of a line that is longer than the buffer, and reports
// whether it is dropped.
func (f *pgBootstrapFilter) scanPiece(chunk []byte) bool {
	skip := f.inTemplate1 || f.dropping
	if !f.inCopy {
		f.scan(chunk)
	}
	f.dropping = f.dropping && (f.inDollar || f.inSingle)
	return skip
}

// drop reports whether a whole line is dropped, tracking COPY data blocks,
// whose rows are never statements.
func (f *pgBootstrapFilter) drop(chunk []byte) bool {
	line := bytes.TrimRight(chunk, "\r\n")
	if f.inCopy {
		if bytes.Equal(line, []byte(`\.`)) {
			f.inCopy = false
		}
		return f.inTemplate1
	}
	if f.inDollar || f.inSingle {
		return f.scanPiece(line)
	}
	if bytes.HasPrefix(line, []byte("COPY ")) && bytes.HasSuffix(line, []byte(" FROM stdin;")) {
		f.inCopy = true
		return f.inTemplate1
	}
	if f.dropTemplate1 && string(line) == `\connect template1` {
		f.inTemplate1 = true
	}
	if f.inTemplate1 {
		if string(line) == pgDatabaseEnd {
			f.inTemplate1 = false
		}
		f.scan(line)
		// psql pairs these two itself, so both stay.
		return !bytes.HasPrefix(line, []byte(`\restrict `)) && !bytes.HasPrefix(line, []byte(`\unrestrict `))
	}
	if f.statement != nil {
		f.statement(string(line))
	}
	dropped := slices.ContainsFunc(f.lines, func(l []byte) bool { return bytes.Equal(line, l) }) ||
		slices.ContainsFunc(f.prefixes, func(pre []byte) bool {
			return bytes.HasPrefix(line, pre) || bytes.Equal(line, bytes.TrimSuffix(pre, []byte(" ")))
		}) || f.grantsMember(string(line))
	f.scan(line)
	// A value can go on over the next lines.
	f.dropping = dropped && (f.inDollar || f.inSingle)
	return dropped
}

// grantsMember reports whether a line makes one of members a member of another,
// as in GRANT a TO b GRANTED BY c;
func (f *pgBootstrapFilter) grantsMember(line string) bool {
	rest, ok := strings.CutPrefix(line, "GRANT ")
	if !ok {
		return false
	}
	for _, group := range f.members {
		if to, ok := strings.CutPrefix(rest, group+" TO "); ok {
			return slices.ContainsFunc(f.members, func(m string) bool {
				end, ok := strings.CutPrefix(to, m)
				return ok && end != "" && (end[0] == ' ' || end[0] == ';')
			})
		}
	}
	return false
}

// drillTargetNetworks lists the networks attached to the container.
func (h *ContainerHandler) drillTargetNetworks(ctx context.Context, id string) ([]string, error) {
	res, err := h.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return nil, err
	}
	var names []string
	if ns := res.Container.NetworkSettings; ns != nil {
		for n := range ns.Networks {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	return names, nil
}
