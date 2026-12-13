package unraid

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The fixtures in testdata/ follow the byte format Unraid's
// dynamix.docker.manager writes: UserPrefs.php emits `<index>="<name>"` lines
// joined with "\n", and UpdateConfig.php emits `rtrim("$name $wait")` lines.

func TestParseUserPrefsFixture(t *testing.T) {
	f, err := os.Open("testdata/userprefs.cfg")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	prefs, err := ParseUserPrefs(f)
	if err != nil {
		t.Fatalf("ParseUserPrefs: %v", err)
	}
	want := map[string]int{"mariadb": 0, "gluetun": 1, "qbittorrent": 2, "nextcloud": 3, "Plex-Media-Server": 4}
	if len(prefs) != len(want) {
		t.Fatalf("got %v, want %v", prefs, want)
	}
	for k, v := range want {
		if prefs[k] != v {
			t.Errorf("prefs[%q] = %d, want %d", k, prefs[k], v)
		}
	}
}

func TestParseUserPrefsINIEdgeCases(t *testing.T) {
	in := "; comment\n# hash comment\n\n  7 = \"late\"  \n2=early\n5='single'\n3=\"early\"\nbogus line\nx=\"nonnumeric\"\n9=\"\"\n"
	prefs, err := ParseUserPrefs(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	// First occurrence wins, matching PHP array_search over parse_ini_file.
	if prefs["early"] != 2 {
		t.Errorf("early = %d, want 2 (first occurrence)", prefs["early"])
	}
	if prefs["late"] != 7 || prefs["single"] != 5 {
		t.Errorf("got %v", prefs)
	}
	if _, ok := prefs["nonnumeric"]; ok {
		t.Errorf("non-numeric key must be ignored: %v", prefs)
	}
	if _, ok := prefs[""]; ok {
		t.Errorf("empty name must be ignored")
	}
}

func TestParseUserPrefsRejectsOversizedInput(t *testing.T) {
	big := strings.Repeat("0=\"a\"\n", maxDockerFileBytes/5+10)
	if _, err := ParseUserPrefs(strings.NewReader(big)); err == nil {
		t.Fatal("expected an error for input above the size cap")
	}
}

func TestParseAutostartFixture(t *testing.T) {
	f, err := os.Open("testdata/unraid-autostart")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	waits, err := ParseAutostart(f)
	if err != nil {
		t.Fatalf("ParseAutostart: %v", err)
	}
	want := map[string]int{"mariadb": 15, "gluetun": 30, "qbittorrent": 0, "nextcloud": 0, "Plex-Media-Server": 0}
	for k, v := range want {
		got, ok := waits[k]
		if !ok || got != v {
			t.Errorf("waits[%q] = %d (present=%v), want %d", k, got, ok, v)
		}
	}
}

func TestParseAutostartCapsAndIgnoresGarbage(t *testing.T) {
	in := "big 9999\nneg -5\ntext abc\n\n  spaced   12  \n"
	waits, err := ParseAutostart(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if waits["big"] != MaxAutostartWaitSeconds {
		t.Errorf("big = %d, want cap %d", waits["big"], MaxAutostartWaitSeconds)
	}
	if waits["neg"] != 0 || waits["text"] != 0 {
		t.Errorf("non-positive/non-numeric waits must be 0: %v", waits)
	}
	if waits["spaced"] != 12 {
		t.Errorf("spaced = %d, want 12", waits["spaced"])
	}
}

func TestLoadDockerOrderMissingFile(t *testing.T) {
	dir := t.TempDir()
	prefs, ok, err := LoadUserPrefs(filepath.Join(dir, "absent.cfg"))
	if err != nil || ok || prefs != nil {
		t.Fatalf("absent file: prefs=%v ok=%v err=%v; want nil,false,nil", prefs, ok, err)
	}
	waits, err := LoadAutostart(filepath.Join(dir, "absent"))
	if err != nil || len(waits) != 0 {
		t.Fatalf("absent autostart: %v %v", waits, err)
	}
}

func TestLoadDockerOrderPresentFile(t *testing.T) {
	prefs, ok, err := LoadUserPrefs("testdata/userprefs.cfg")
	if err != nil || !ok || prefs["gluetun"] != 1 {
		t.Fatalf("prefs=%v ok=%v err=%v", prefs, ok, err)
	}
	waits, err := LoadAutostart("testdata/unraid-autostart")
	if err != nil || waits["mariadb"] != 15 {
		t.Fatalf("waits=%v err=%v", waits, err)
	}
}

func TestLoadUserPrefsUnreadableIsError(t *testing.T) {
	dir := t.TempDir()
	// A directory where a file is expected cannot be read as one.
	if _, ok, err := LoadUserPrefs(dir); err == nil || ok {
		t.Fatalf("want error for unreadable path, got ok=%v err=%v", ok, err)
	}
	if _, err := LoadAutostart(dir); err == nil {
		t.Fatal("want error for unreadable autostart path")
	}
}

func TestSortByDockerOrder(t *testing.T) {
	prefs := map[string]int{"mariadb": 0, "gluetun": 1, "nextcloud": 3}
	got := SortByDockerOrder([]string{"zeta", "nextcloud", "alpha", "mariadb", "gluetun"}, prefs)
	want := []string{"mariadb", "gluetun", "nextcloud", "alpha", "zeta"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestSleepPostStart(t *testing.T) {
	var slept time.Duration
	fake := func(ctx context.Context, d time.Duration) error { slept = d; return ctx.Err() }
	if err := SleepPostStart(context.Background(), 0, fake); err != nil || slept != 0 {
		t.Fatalf("zero wait must not sleep: slept=%v err=%v", slept, err)
	}
	if err := SleepPostStart(context.Background(), 900, fake); err != nil || slept != 300*time.Second {
		t.Fatalf("wait must cap at 300s: slept=%v err=%v", slept, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := SleepPostStart(ctx, 5, nil); err == nil {
		t.Fatal("cancelled context must abort the wait")
	}
	start := time.Now()
	if err := SleepPostStart(context.Background(), 1, nil); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 900*time.Millisecond {
		t.Fatal("real sleep returned too early")
	}
}

func TestDockerOrderTiesAndDuplicates(t *testing.T) {
	got := SortByDockerOrder([]string{"b", "a", "z"}, map[string]int{"a": 1, "b": 1})
	if strings.Join(got, ",") != "a,b,z" {
		t.Fatalf("equal indexes sort by name, unlisted last: %v", got)
	}
	waits, _ := ParseAutostart(strings.NewReader("dup 5\ndup 9\n"))
	if waits["dup"] != 5 {
		t.Fatalf("first entry wins: %v", waits)
	}
	dir := t.TempDir()
	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, []byte(strings.Repeat("x 1\n", maxDockerFileBytes/4+10)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := LoadUserPrefs(big); err == nil || ok {
		t.Fatal("oversized userprefs must error")
	}
	if _, err := LoadAutostart(big); err == nil {
		t.Fatal("oversized autostart must error")
	}
}
