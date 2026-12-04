package engine

import (
	"path/filepath"
	"testing"
)

func TestKeepsHostBindSource(t *testing.T) {
	cases := []struct {
		dest, typ, source string
		want              bool
	}{
		{"/mnt/user/restore", "bind", "/var/run/docker.sock", true},
		{"/mnt/user/restore", "bind", "/etc/localtime", true},
		{"/mnt/user/restore", "bind", "/", true},
		{"/mnt/user/restore", "bind", "/mnt/user/appdata/app", false},
		{"/mnt/user/restore", "bind", "/mnt/..", false}, // unclean: still rejected later
		{"/mnt/user/restore", "bind", "relative/etc", false},
		{"/mnt/user/restore", "volume", "/var/lib/docker/volumes/x/_data", false},
		{"/mnt/user/restore", "bind", "/var/lib/docker/volumes/db/_data", false}, // named-volume data is backed up and moves
		{"", "bind", "/etc/localtime", false},                                    // in place: nothing is remapped
	}
	for _, tc := range cases {
		if got := keepsHostBindSource(tc.dest, tc.typ, tc.source); got != tc.want {
			t.Errorf("keepsHostBindSource(%q, %q, %q) = %v, want %v", tc.dest, tc.typ, tc.source, got, tc.want)
		}
	}
}

// TestContainerRestoreBindsKeepsProtectedHostSources reproduces #754: a
// custom-destination restore moved every bind under the destination by base
// name, so a / source failed and docker.sock became an empty file.
func TestContainerRestoreBindsKeepsProtectedHostSources(t *testing.T) {
	binds := []string{
		"/mnt/cache/appdata/telegraf/telegraf.conf:/etc/telegraf/telegraf.conf",
		"/:/rootfs:ro",
		"/var/run/docker.sock:/var/run/docker.sock:ro",
	}
	got, rewrites, err := containerRestoreBinds(binds, "/mnt/user/restore")
	if err != nil {
		t.Fatalf("containerRestoreBinds: %v", err)
	}
	want := []string{
		"/mnt/user/restore/telegraf.conf:/etc/telegraf/telegraf.conf",
		"/:/rootfs:ro",
		"/var/run/docker.sock:/var/run/docker.sock:ro",
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("bind %d = %q, want %q", i, got[i], want[i])
		}
	}
	if len(rewrites) != 1 || rewrites[0].Old != "/mnt/cache/appdata/telegraf/telegraf.conf" {
		t.Errorf("template rewrites = %+v, want only the appdata file", rewrites)
	}
}

func TestReviewClassicRestoreToDestinationKeepsProtectedHostBinds(t *testing.T) {
	dest := t.TempDir()
	config := ctrcovConfig(t, "/telegraf", "telegraf:1", false,
		[]string{"/mnt/user/appdata/telegraf:/config", "/:/rootfs:ro", "/var/run/docker.sock:/var/run/docker.sock"},
		ctrcovMount{Type: "bind", Source: "/mnt/user/appdata/telegraf", Destination: "/config"},
		ctrcovMount{Type: "bind", Source: "/", Destination: "/rootfs"},
		ctrcovMount{Type: "bind", Source: "/var/run/docker.sock", Destination: "/var/run/docker.sock"},
	)
	h := &ContainerHandler{cli: &fakeDocker458{}}
	review, err := h.ReviewClassicRestore(trustedCtrcovContext(t), BackupItem{Name: "telegraf"},
		[]ContainerBackupMetadata{{Inspect: config, Files: []string{"image.tar", volumeArchiveBase("/mnt/user/appdata/telegraf")},
			Volumes: ctrcovJSON(t, []volumeManifestEntry{
				{Index: 0, Source: "/mnt/user/appdata/telegraf", BackedUp: true, Archive: volumeArchiveBase("/mnt/user/appdata/telegraf")},
				{Index: 1, Source: "/", SkipReason: "host system path"},
				{Index: 2, Source: "/var/run/docker.sock", SkipReason: "host system path"},
			})}}, dest, false)
	if err != nil {
		t.Fatalf("ReviewClassicRestore: %v", err)
	}
	resolved, err := normalizeRestorePath(dest)
	if err != nil {
		t.Fatal(err)
	}
	targets := map[string]ContainerVolumeEffect{}
	for _, v := range review.Effects.Volumes {
		targets[v.Mount] = v
	}
	if targets["/config"].Target != filepath.Join(resolved, "telegraf") {
		t.Errorf("/config = %+v, want it under the destination", targets["/config"])
	}
	for mount, source := range map[string]string{"/rootfs": "/", "/var/run/docker.sock": "/var/run/docker.sock"} {
		if v := targets[mount]; v.Target != source || v.WriteMode != "configuration_only" {
			t.Errorf("%s = %+v, want host source %s kept as configuration only", mount, v, source)
		}
	}
	if review.Effects.Binds[1] != "/:/rootfs:ro" || review.Effects.Binds[2] != "/var/run/docker.sock:/var/run/docker.sock" {
		t.Errorf("binds = %v, want protected host binds unchanged", review.Effects.Binds)
	}
}
