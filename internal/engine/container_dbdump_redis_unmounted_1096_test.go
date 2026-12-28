package engine

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// copyDocker1096 records what is copied into a container, and when.
type copyDocker1096 struct {
	*fakeDocker458
	daemon  *restoreDaemon458
	err     error
	links   map[string]bool
	dir     string
	name    string
	mode    int64
	content string
	copies  int
	late    bool // copied after the container started
}

func (c *copyDocker1096) ContainerStatPath(_ context.Context, _ string, o client.ContainerStatPathOptions) (client.ContainerStatPathResult, error) {
	switch {
	case o.Path == "/missing":
		return client.ContainerStatPathResult{}, errors.New("no such directory")
	case c.links[o.Path]:
		return client.ContainerStatPathResult{Stat: containertypes.PathStat{Mode: os.ModeSymlink | 0o777}}, nil
	}
	return client.ContainerStatPathResult{Stat: containertypes.PathStat{Mode: os.ModeDir | 0o755}}, nil
}

func (c *copyDocker1096) CopyToContainer(_ context.Context, _ string, o client.CopyToContainerOptions) (client.CopyToContainerResult, error) {
	c.copies++
	c.late = len(c.daemon.started) > 0
	if c.err != nil {
		return client.CopyToContainerResult{}, c.err
	}
	tr := tar.NewReader(o.Content)
	h, err := tr.Next()
	if err != nil {
		return client.CopyToContainerResult{}, err
	}
	b, err := io.ReadAll(tr)
	if err != nil {
		return client.CopyToContainerResult{}, err
	}
	if _, err := tr.Next(); !errors.Is(err, io.EOF) {
		return client.CopyToContainerResult{}, errors.New("more than one file")
	}
	c.dir, c.name, c.mode, c.content = o.DestinationPath, h.Name, h.Mode, string(b)
	return client.CopyToContainerResult{}, nil
}

// Redis data that no restored mount holds exists only in the Database Dump. The
// restore copies it into the container before the start (#1096).
func TestRestoreOfRedisWithoutADataMount(t *testing.T) {
	t.Parallel()
	anonymous := strings.Repeat("ab", 32)
	bind := func(dir string) []any {
		return []any{map[string]any{"Type": "bind", "Source": dir, "Destination": "/config"}}
	}
	for _, tc := range []struct {
		name    string
		change  func(m map[string]any, volDir string)
		replay  bool
		files   []string
		dump    string
		copyErr error
		copied  bool
		warning string
	}{
		{name: "stopped for the backup", change: func(m map[string]any, dir string) { m["Mounts"] = bind(dir) }, copied: true},
		{name: "kept running", replay: true, change: func(m map[string]any, dir string) { m["Mounts"] = bind(dir) }, copied: true},
		{name: "no mount at all", change: func(m map[string]any, _ string) { m["Mounts"] = []any{} }, copied: true},
		{name: "anonymous volume", change: func(m map[string]any, dir string) {
			m["Mounts"] = append(bind(dir), map[string]any{"Type": "volume", "Name": anonymous, "Source": "/var/lib/docker/volumes/" + anonymous + "/_data", "Destination": "/data"})
		}, copied: true},
		{name: "in memory only", change: func(m map[string]any, dir string) {
			m["Mounts"] = bind(dir)
			m["HostConfig"].(map[string]any)["Tmpfs"] = map[string]string{"/data": ""}
		}, warning: "kept in memory"},
		{name: "with AOF", change: func(m map[string]any, dir string) {
			m["Mounts"] = bind(dir)
			m["Config"].(map[string]any)["Cmd"] = []string{"valkey-server", "--appendonly", "yes"}
		}, warning: "AOF"},
		{name: "Docker refuses", change: func(m map[string]any, _ string) { m["Mounts"] = []any{} }, copyErr: errors.New("no space left"), warning: "no space left"},
		{name: "data directory behind a link", change: func(m map[string]any, _ string) {
			m["Mounts"] = []any{}
			m["Config"].(map[string]any)["Cmd"] = []string{"valkey-server", "--dir", "/link/redis"}
		}, warning: "/link in the container is a link"},
		{name: "no data directory", change: func(m map[string]any, _ string) {
			m["Mounts"] = []any{}
			m["Config"].(map[string]any)["Cmd"] = []string{"valkey-server", "--dir", "/missing"}
		}, warning: "no such directory"},
		{name: "damaged dump", change: func(m map[string]any, _ string) { m["Mounts"] = []any{} }, dump: "REDIS0011 not a snapshot", warning: "was not loaded"},
		{name: "configuration only in the image", change: func(m map[string]any, dir string) {
			m["Mounts"] = bind(dir)
			m["Config"].(map[string]any)["Cmd"] = []string{"valkey-server", "/etc/valkey.conf"}
		}, warning: "/etc/valkey.conf"},
		{name: "volume named in the binds alone", change: func(m map[string]any, dir string) {
			m["Mounts"] = bind(dir)
			m["HostConfig"].(map[string]any)["Binds"] = []string{dir + ":/config", "other-app:/data"}
		}, warning: "was not loaded"},
		{name: "unnamed volume reattached by the binds", replay: true, change: func(m map[string]any, dir string) {
			m["Mounts"] = append(bind(dir), map[string]any{"Type": "volume", "Name": anonymous, "Source": "/var/lib/docker/volumes/" + anonymous + "/_data", "Destination": "/data"})
			m["HostConfig"].(map[string]any)["Binds"] = []string{dir + ":/config", anonymous + ":/data"}
		}, warning: "did not write the mount /data"},
		{name: "the snapshot file itself is mounted", change: func(m map[string]any, dir string) {
			m["Mounts"] = append(bind(dir), map[string]any{"Type": "bind", "Source": filepath.Join(dir, "gone.rdb"), "Destination": "/data/dump.rdb"})
		}, warning: "was not loaded"},
		{name: "selected files", change: func(m map[string]any, dir string) { m["Mounts"] = bind(dir) }, files: []string{"/config/a.txt"}},
		{name: "selected files and no folder", change: func(m map[string]any, _ string) { m["Mounts"] = []any{} }, files: []string{"/config/a.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dump := string(rdbFixture("VALKEY080"))
			if tc.dump != "" {
				dump = tc.dump
			}
			fx := restoreWithDump792(t, "valkey/valkey:9", nil, RedisDumpFile+".zst", compressed792(t, []byte(dump)), DatabaseDumpMeta{Kind: DatabaseValkey, Validated: true}, tc.replay)
			rewriteConfig458(t, fx.sourceDir, func(m map[string]any) {
				m["HostConfig"].(map[string]any)["Binds"] = []string{fx.volDir + ":/config"}
				tc.change(m, fx.volDir)
			})
			f, d := newRestoreDaemon458()
			c := &copyDocker1096{fakeDocker458: f, daemon: d, err: tc.copyErr, links: map[string]bool{"/link": true}}
			warnings := &RestoreWarnings{}
			item := BackupItem{Name: "valkey", Settings: map[string]any{}}
			ctx := WithRestoreWarnings(sameServerRestore(t), warnings)
			if tc.files != nil {
				ctx = WithRestoreSelection(ctx, tc.files)
				item.Settings["restore_file_paths"] = tc.files
			}
			if err := (&ContainerHandler{cli: c}).Restore(ctx, item, fx.sourceDir, noopProgress); err != nil {
				t.Fatalf("Restore: %v", err)
			}
			if len(d.started) != 1 {
				t.Errorf("started = %v", d.started)
			}
			if tc.copied {
				if c.dir != "/data" || c.name != "dump.rdb" || c.content != dump || c.mode != 0o644 || c.late {
					t.Errorf("copied %q to %s/%s mode %o, after the start: %v", c.content, c.dir, c.name, c.mode, c.late)
				}
			} else if c.content != "" {
				t.Errorf("copied %q", c.content)
			}
			got := strings.Join(warnings.List(), " | ")
			if tc.warning == "" && strings.Contains(got, "Database Dump") || !strings.Contains(got, tc.warning) {
				t.Errorf("warnings = %q, want %q", got, tc.warning)
			}
		})
	}
}

// A mount that holds the data directory keeps its own rules: nothing is copied
// into the container.
func TestRestoreOfRedisWithADataMountCopiesNothing(t *testing.T) {
	t.Parallel()
	rdb := rdbFixture("REDIS0011")
	fx := restoreWithDump792(t, "redis:7", nil, RedisDumpFile, rdb, DatabaseDumpMeta{Kind: DatabaseRedis, Validated: true}, false)
	f, d := newRestoreDaemon458()
	c := &copyDocker1096{fakeDocker458: f, daemon: d}
	if err := (&ContainerHandler{cli: c}).Restore(sameServerRestore(t), BackupItem{Name: "redis"}, fx.sourceDir, noopProgress); err != nil {
		t.Fatal(err)
	}
	if c.copies != 0 {
		t.Error("copied a snapshot over a restored volume")
	}
	if _, err := os.Stat(filepath.Join(fx.namedDir, "dump.rdb")); !os.IsNotExist(err) {
		t.Errorf("snapshot in the restored volume: %v", err)
	}
}

// A reviewed restore announces that it loads the dump, also for a container that
// was stopped for its backup.
func TestReviewAnnouncesTheReplayOfUnmountedRedisData(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, config string
		dump, want   bool
	}{
		{"no mount", `{"Name":"/r","Config":{"Image":"redis:7"}}`, true, true},
		{"no dump", `{"Name":"/r","Config":{"Image":"redis:7"}}`, false, false},
		{"data mount", `{"Name":"/r","Config":{"Image":"redis:7"},"HostConfig":{"Binds":["data:/data"]}}`, true, false},
		{"configuration in a mount", `{"Name":"/r","Config":{"Image":"redis:7","Cmd":["redis-server","/config/redis.conf"]},"HostConfig":{"Binds":["data:/data","conf:/config"]}}`, true, true},
		{"configuration only in the image", `{"Name":"/r","Config":{"Image":"redis:7","Cmd":["redis-server","/etc/redis.conf"]},"HostConfig":{"Binds":["data:/data"]}}`, true, false},
		{"another server", `{"Name":"/r","Config":{"Image":"nginx:1"}}`, true, false},
	} {
		review, err := (&ContainerHandler{cli: &mockDockerClient{}}).reviewContainerRestore(sameServerRestore(t), BackupItem{Name: "r"}, []byte(tc.config), nil, nil, "", false, tc.dump, false,
			func(mountInfo, int) (string, error) { return "merge", nil })
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if review.Effects.DatabaseReplay != tc.want {
			t.Errorf("%s: replay = %v, want %v", tc.name, review.Effects.DatabaseReplay, tc.want)
		}
	}
}
