package engine

import (
	"os"
	"path/filepath"
	"testing"
)

const (
	shaA801 = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB801 = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	shaC801 = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	shaD801 = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
)

// withUnraidStatusFixture801 copies testdata/unraid-update-status.json (the
// format Unraid's DockerUtil::saveJSON writes) to a temp file and points the
// engine at it.
func withUnraidStatusFixture801(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "unraid-update-status.json"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	return withUpdateStatusPath458(t, &content)
}

// After an update Vault records what Unraid's own setUpdateStatus does:
// local == remote, status "true", so the Docker tab stops offering it.
func TestRecordUnraidUpdateStatusAfterUpdate(t *testing.T) {
	path := withUnraidStatusFixture801(t)
	recordUnraidUpdateStatus("lscr.io/linuxserver/plex:latest", shaB801, shaB801)
	got := readStatus458(t, path)
	plex := got["lscr.io/linuxserver/plex:latest"]
	if plex["local"] != shaB801 || plex["remote"] != shaB801 || plex["status"] != "true" {
		t.Fatalf("plex = %v, want local=remote=%s status=true", plex, shaB801)
	}
	if got["library/mariadb:11"]["local"] != shaC801 || got["ghcr.io/home-assistant/home-assistant:stable"]["status"] != "undef" {
		t.Fatalf("other entries changed: %v", got)
	}
}

// After a rollback the container still runs the old digest while the
// registry has a newer one: Unraid must show "update available".
func TestRecordUnraidUpdateStatusAfterRollback(t *testing.T) {
	path := withUnraidStatusFixture801(t)
	recordUnraidUpdateStatus("mariadb:11", shaC801, shaD801)
	db := readStatus458(t, path)["library/mariadb:11"]
	if db["local"] != shaC801 || db["remote"] != shaD801 || db["status"] != "false" {
		t.Fatalf("mariadb = %v, want local=%s remote=%s status=false", db, shaC801, shaD801)
	}
}

func TestRecordUnraidUpdateStatusCreatesEntryAndSkipsNonUnraid(t *testing.T) {
	path := withUnraidStatusFixture801(t)
	recordUnraidUpdateStatus("ghcr.io/example/new:1.2", shaA801, shaA801)
	if e := readStatus458(t, path)["ghcr.io/example/new:1.2"]; e["status"] != "true" {
		t.Fatalf("new entry = %v", e)
	}
	recordUnraidUpdateStatus("", shaA801, shaA801) // no tag: no-op
	recordUnraidUpdateStatus("x:1", "", shaA801)   // no local digest: no-op
	if _, ok := readStatus458(t, path)["library/x:1"]; ok {
		t.Fatal("an entry was written without a local digest")
	}

	missing := withUpdateStatusPath458(t, nil)
	recordUnraidUpdateStatus("nginx", shaA801, shaA801)
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("status file created on a non-Unraid host: %v", err)
	}
}

// Unraid reads the LAST RepoDigests entry (array_key_last).
func TestLastRepoDigestSHA(t *testing.T) {
	if got := lastRepoDigestSHA([]string{"a/b@" + shaA801, "c/b@" + shaB801}); got != shaB801 {
		t.Fatalf("got %q, want the last digest", got)
	}
	if lastRepoDigestSHA(nil) != "" || lastRepoDigestSHA([]string{"nodigest"}) != "" {
		t.Fatal("expected empty")
	}
}
