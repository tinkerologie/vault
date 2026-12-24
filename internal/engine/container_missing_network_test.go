package engine

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/vault/internal/dedup"
)

// networkDocker adds Docker's network and container lists to a fake daemon.
type networkDocker struct {
	*fakeDocker458
	networks        []string
	netErr, listErr error
}

func (d *networkDocker) NetworkList(context.Context, client.NetworkListOptions) (client.NetworkListResult, error) {
	var res client.NetworkListResult
	for _, n := range d.networks {
		res.Items = append(res.Items, network.Summary{Network: network.Network{Name: n, ID: "id-" + n}})
	}
	return res, d.netErr
}

func (d *networkDocker) ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error) {
	return client.ContainerListResult{Items: []containertypes.Summary{{ID: "0123456789abcdef", Names: []string{"/vpn"}}}}, d.listErr
}

// Docker creates a container on a missing network without a word, so the
// restore has to say it, in both formats (#1004).
func TestRestoreWarnsAboutMissingNetwork(t *testing.T) {
	withTestTemplatesDir(t)
	withUpdateStatusPath458(t, nil)
	const hexID = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	for _, tc := range []struct {
		name, mode, network string
		running             bool
		netErr, listErr     error
		want                string // "" means no warning
	}{
		{name: "missing", mode: "media", network: "media", want: `Docker network "media" does not exist`},
		{name: "present", mode: "lan", network: "lan"},
		{name: "network ID", mode: "id-lan", network: "lan"},
		{name: "bridge", mode: "bridge", network: "bridge"},
		{name: "missing container", mode: "container:" + hexID, want: `container "ffffffffffff"`},
		{name: "short container ID", mode: "container:0123456789ab"},
		{name: "Docker lists no networks", mode: "media", network: "media", netErr: errors.New("boom"), want: "could not ask Docker"},
		{name: "Docker lists no containers", mode: "media", network: "media", listErr: errors.New("boom"), want: "could not ask Docker"},
		{name: "started", mode: "lan", network: "lan", running: true, netErr: errors.New("must not be asked")},
	} {
		for _, format := range []string{"classic", "chunked"} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				state, networks := "false", ""
				if tc.running {
					state = "true"
				}
				if tc.network != "" {
					networks = `"` + tc.network + `":{}`
				}
				inspect := `{"Name":"/fixture","Config":{"Image":"fixture:1","Hostname":"0123456789ab","Domainname":"lan","ExposedPorts":{"80/tcp":{}}},"State":{"Running":` + state + `},"HostConfig":{"NetworkMode":"` + tc.mode + `"},"NetworkSettings":{"Networks":{` + networks + `}}}`
				fake, recorded := newRestoreDaemon458()
				h := &ContainerHandler{cli: &networkDocker{fakeDocker458: fake, networks: []string{"bridge", "lan"}, netErr: tc.netErr, listErr: tc.listErr}}
				warnings := &RestoreWarnings{}
				ctx := WithRestoreWarnings(sameServerRestore(t), warnings)
				restoreNetworkFixture(ctx, t, h, format, inspect)
				if len(recorded.created) != 1 {
					t.Fatalf("created %d containers, want 1", len(recorded.created))
				}
				// Docker refuses these three for a shared container network.
				cfg, shared := recorded.created[0].Config, strings.HasPrefix(tc.mode, "container:")
				if (cfg.Hostname == "") != shared || (cfg.Domainname == "") != shared || (len(cfg.ExposedPorts) == 0) != shared {
					t.Errorf("mode %s: created with %q, %q and ports %v", tc.mode, cfg.Hostname, cfg.Domainname, cfg.ExposedPorts)
				}
				got := warnings.List()
				if tc.want == "" && len(got) != 0 || tc.want != "" && (len(got) != 1 || !strings.Contains(got[0], tc.want)) {
					t.Errorf("warnings = %q, want %q", got, tc.want)
				}
			})
		}
	}
}

func restoreNetworkFixture(ctx context.Context, t *testing.T, h *ContainerHandler, format, inspect string) {
	t.Helper()
	item := BackupItem{Name: "fixture", Type: "container"}
	dir := t.TempDir()
	if format == "classic" {
		writeFile458(t, filepath.Join(dir, "config.json"), inspect)
		writeFile458(t, filepath.Join(dir, "image.tar"), "fixture image")
		if err := h.Restore(ctx, item, dir, noopProgress); err != nil {
			t.Fatal(err)
		}
		return
	}
	repo, _, closeRepo := dedup.NewTestRepoForEngine(t)
	defer closeRepo()
	id, err := repo.PutManifest(item.Name, dedup.Manifest{Files: map[string]dedup.ManifestEntry{
		containerInspectKey: chunkTestFile(t, repo, filepath.Join(dir, "inspect.json"), inspect),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := h.RestoreChunked(ctx, item, repo, id, "", noopProgress); err != nil {
		t.Fatal(err)
	}
}

// A container that ran at backup time is started, and Docker's own error names
// the network.
func TestRestoreOfRunningContainerNamesMissingNetwork(t *testing.T) {
	withTestTemplatesDir(t)
	withUpdateStatusPath458(t, nil)
	fake, _ := newRestoreDaemon458()
	fake.containerStart = func(context.Context, string) (client.ContainerStartResult, error) {
		return client.ContainerStartResult{}, errors.New("failed to set up container networking: network media not found")
	}
	dir := t.TempDir()
	writeFile458(t, filepath.Join(dir, "config.json"), `{"Name":"/fixture","Config":{"Image":"fixture:1"},"State":{"Running":true},"HostConfig":{"NetworkMode":"media"}}`)
	writeFile458(t, filepath.Join(dir, "image.tar"), "fixture image")
	err := (&ContainerHandler{cli: fake}).Restore(sameServerRestore(t), BackupItem{Name: "fixture", Type: "container"}, dir, noopProgress)
	if err == nil || !strings.Contains(err.Error(), "network media not found") {
		t.Fatalf("err = %v, want Docker's missing network error", err)
	}
}

func TestSavedNetworkNeeds(t *testing.T) {
	needs, err := SavedContainerNetworkNeeds([]byte(`{"HostConfig":{"NetworkMode":"b"},"NetworkSettings":{"Networks":{"b":{},"a":{},"bridge":{}}}}`))
	if err != nil || !slices.Equal(needs.Networks, []string{"a", "b"}) || needs.Container != "" {
		t.Errorf("needs = %+v, %v", needs, err)
	}
	if _, err := SavedContainerNetworkNeeds(nil); err == nil {
		t.Error("missing settings must be an error, not an empty need")
	}
	repo, _, closeRepo := dedup.NewTestRepoForEngine(t)
	defer closeRepo()
	if _, err := ChunkedContainerNetworkNeeds(repo, dedup.ID{}); err == nil {
		t.Error("unknown manifest accepted")
	}
	// Without a collector there is nobody to tell.
	RestoreWarningsFrom(t.Context()).add("dropped")
	if got := RestoreWarningsFrom(t.Context()).List(); got != nil {
		t.Errorf("list = %v", got)
	}
}
