package migration

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/tinkerologie/vault/internal/db"
)

func openTestDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "vault.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// writeTarFixture writes a real tar (.tar, .tar.gz, .tar.zst) archive with the given member map.
func writeTarFixture(t *testing.T, destPath, compression string, files map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	var tw *tar.Writer
	var closeComp func() error

	switch compression {
	case "none":
		tw = tar.NewWriter(&buf)
		closeComp = func() error { return nil }
	case "gzip":
		gw := gzip.NewWriter(&buf)
		tw = tar.NewWriter(gw)
		closeComp = gw.Close
	case "zstd":
		zw, err := zstd.NewWriter(&buf)
		if err != nil {
			t.Fatalf("zstd.NewWriter: %v", err)
		}
		tw = tar.NewWriter(zw)
		closeComp = zw.Close
	default:
		t.Fatalf("unsupported test compression: %s", compression)
	}

	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, name := range keys {
		body := []byte(files[name])
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(body)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader %s: %v", name, err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("Write %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar.Close: %v", err)
	}
	if err := closeComp(); err != nil {
		t.Fatalf("comp.Close: %v", err)
	}
	if err := os.WriteFile(destPath, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", destPath, err)
	}
}

func writeZipFixture(t *testing.T, destPath string, files map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip.Create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatalf("zip.Write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip.Close: %v", err)
	}
	if err := os.WriteFile(destPath, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", destPath, err)
	}
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile %s: %v", path, err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// snapshotTree hashes every regular file under root to prove read-only immutability.
func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out[rel] = sha256File(t, path)
		return nil
	})
	if err != nil {
		t.Fatalf("snapshotTree %s: %v", root, err)
	}
	return out
}

type upstreamFixturePaths struct {
	RootDir      string
	ConfigPath   string
	MainDest     string
	ExtraDest    string
	HookSecret   string
	ConfigSecret string
}

// buildUpstreamFixture creates a realistic AppData Backup installation matching
// Commifreak/unraid-appdata.backup settingsVersion 3, including:
//   - Main + extra schedules with string/int quirks, \r\n path lists, hook scripts, and extra secret keys
//   - OK set with .tar, .tar.gz, .tar.zst container archives (leading /), my-*.xml template,
//     extra_files.tar.gz, vm_meta.tgz (relative paths), flash .zip, backup.log, config.json,
//     checksums.sha256 (with 1 malformed line + 1 missing file entry), and 1 unknown file
//   - Failed set (-failed) with backup.debug.log
//   - Incomplete set (no backup.log)
//   - Flash-only set (.flash-only + flash zip + backup.log)
func buildUpstreamFixture(t *testing.T) upstreamFixturePaths {
	t.Helper()
	root := t.TempDir()
	pluginDir := filepath.Join(root, "boot", "config", "plugins", "appdata.backup")
	mainDest := filepath.Join(root, "mnt", "user", "appdatabackups")
	extraDest := filepath.Join(root, "mnt", "user", "appdatabackups-extra")

	for _, dir := range []string{pluginDir, mainDest, extraDest} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll %s: %v", dir, err)
		}
	}

	hookSecret := "/boot/config/scripts/SUPER_SECRET_HOOK_TOKEN_999.sh"
	configSecret := "DO_NOT_PERSIST_SECRET_API_TOKEN_XYZ"

	cfgMap := map[string]any{
		"settingsVersion":           "3",
		"destination":               mainDest + "/",
		"allowedSources":            "/mnt/user/appdata\r\n/mnt/cache/appdata",
		"backupMethod":              "oneAfterTheOther",
		"snapshotMode":              "no",
		"compression":               "yesMulticore",
		"compressionCpuLimit":       "4",
		"flashBackup":               "yes",
		"flashBackupCopy":           "/mnt/user/flash-copy",
		"backupVMMeta":              "yes",
		"includeFiles":              []string{"/boot/config/custom.cfg"},
		"globalExclusions":          "*.log\r\n/mnt/user/appdata/cache",
		"ignoreExclusionCase":       "yes",
		"backupFrequency":           "weekly",
		"backupFrequencyWeekday":    "0",
		"backupFrequencyHour":       3,
		"backupFrequencyMinute":     "30",
		"retentionMode":             "gfs",
		"keepDaily":                 "7",
		"keepWeekly":                4,
		"keepMonthly":               "6",
		"keepYearly":                1,
		"notification":              "error",
		"successLogWanted":          "yes",
		"containerOrderMode":        "custom",
		"containerOrder":            []string{"mosquitto", "grafana", "postgres"},
		"preRunScript":              hookSecret,
		"postRunScript":             "/boot/config/scripts/post_secret_hook.sh",
		"unknownSecretWebhookToken": configSecret,
		"defaults": map[string]any{
			"skip":               "no",
			"dontStop":           "no",
			"verifyBackup":       "yes",
			"ignoreBackupErrors": "no",
			"updateContainer":    "yes",
			"backupExtVolumes":   "no",
		},
		"containerSettings": map[string]any{
			"mosquitto": map[string]any{
				"dontStop": "yes",
				"exclude":  "*.tmp\r\nlogs/",
			},
		},
		"extraSchedule":               "yes",
		"extraDestination":            extraDest,
		"extraFrequency":              "custom",
		"extraFrequencyCustom":        "0 2 * * * ID=ab-extra",
		"extraRetentionMode":          "age",
		"extraDeleteBackupsOlderThan": "14",
		"extraKeepMinBackups":         2,
		"extraContainers":             []string{"postgres"},
		"extraScripts":                "own",
		"extraPreBackupScript":        "/boot/config/scripts/extra_secret_hook.sh",
	}
	cfgBytes, err := json.MarshalIndent(cfgMap, "", "  ")
	if err != nil {
		t.Fatalf("Marshal config: %v", err)
	}
	configPath := filepath.Join(pluginDir, "config.json")
	if err := os.WriteFile(configPath, cfgBytes, 0o644); err != nil {
		t.Fatalf("WriteFile config.json: %v", err)
	}

	// Set 1: OK set with all documented artifact formats + unknown file + checksums quirks.
	okSetDir := filepath.Join(mainDest, "ab_20261206_153052")
	if err := os.MkdirAll(okSetDir, 0o755); err != nil {
		t.Fatalf("MkdirAll okSetDir: %v", err)
	}
	writeTarFixture(t, filepath.Join(okSetDir, "mosquitto.tar"), "none", map[string]string{
		"/mnt/user/appdata/mosquitto/mosquitto.conf": "listener 1883\n",
	})
	writeTarFixture(t, filepath.Join(okSetDir, "grafana.tar.gz"), "gzip", map[string]string{
		"/mnt/user/appdata/grafana/grafana.ini": "[server]\nhttp_port = 3000\n",
	})
	writeTarFixture(t, filepath.Join(okSetDir, "postgres.tar.zst"), "zstd", map[string]string{
		"/mnt/user/appdata/postgres/PG_VERSION": "16\n",
	})
	writeTarFixture(t, filepath.Join(okSetDir, "extra_files.tar.gz"), "gzip", map[string]string{
		"/boot/config/custom.cfg": "key=val\n",
	})
	writeTarFixture(t, filepath.Join(okSetDir, "vm_meta.tgz"), "gzip", map[string]string{
		"etc/libvirt/qemu/win11.xml": "<domain><name>win11</name></domain>",
	})
	flashName := "tower-v7.4.1-boot-backup-20261206-1531.zip"
	writeZipFixture(t, filepath.Join(okSetDir, flashName), map[string]string{
		"config/ident.cfg": "NAME=tower\n",
	})
	if err := os.WriteFile(filepath.Join(okSetDir, "my-grafana.xml"), []byte("<Container><Name>grafana</Name></Container>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(okSetDir, "backup.log"), []byte("[06.12.2026 15:30:52][i][Main] Done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(okSetDir, "config.json"), cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(okSetDir, "my-romm.xml.bak-20261121"), []byte("bak"), 0o644); err != nil {
		t.Fatal(err)
	}

	checksumLines := []string{
		fmt.Sprintf("%s  mosquitto.tar", sha256File(t, filepath.Join(okSetDir, "mosquitto.tar"))),
		fmt.Sprintf("%s  grafana.tar.gz", sha256File(t, filepath.Join(okSetDir, "grafana.tar.gz"))),
		fmt.Sprintf("%s *postgres.tar.zst", sha256File(t, filepath.Join(okSetDir, "postgres.tar.zst"))),
		fmt.Sprintf("%s  %s", sha256File(t, filepath.Join(okSetDir, flashName)), flashName),
		"not-a-valid-checksum-line",
		strings.Repeat("a", 64) + "  ../escape.tar.gz",
		strings.Repeat("b", 64) + "  missing_container.tar.gz",
	}
	if err := os.WriteFile(filepath.Join(okSetDir, "checksums.sha256"), []byte(strings.Join(checksumLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Set 2: Failed set (-failed) with debug log.
	failedSetDir := filepath.Join(mainDest, "ab_20261205_030000-failed")
	if err := os.MkdirAll(failedSetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTarFixture(t, filepath.Join(failedSetDir, "mosquitto.tar.gz"), "gzip", map[string]string{
		"/mnt/user/appdata/mosquitto/mosquitto.conf": "listener 1883\n",
	})
	if err := os.WriteFile(filepath.Join(failedSetDir, "backup.log"), []byte("failed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(failedSetDir, "backup.debug.log"), []byte("debug\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Set 3: Incomplete set (no backup.log).
	incSetDir := filepath.Join(mainDest, "ab_20261204_030000")
	if err := os.MkdirAll(incSetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTarFixture(t, filepath.Join(incSetDir, "grafana.tar.gz"), "gzip", map[string]string{
		"/mnt/user/appdata/grafana/grafana.ini": "partial",
	})

	// Set 4: Flash-only set in extra schedule.
	flashSetDir := filepath.Join(extraDest, "ab_20261206_020000")
	if err := os.MkdirAll(flashSetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(flashSetDir, ".flash-only"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	writeZipFixture(t, filepath.Join(flashSetDir, "tower-flash-backup-20261206.zip"), map[string]string{
		"config/go": "#!/bin/bash\n",
	})
	if err := os.WriteFile(filepath.Join(flashSetDir, "backup.log"), []byte("flash done\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	return upstreamFixturePaths{
		RootDir:      root,
		ConfigPath:   configPath,
		MainDest:     mainDest,
		ExtraDest:    extraDest,
		HookSecret:   hookSecret,
		ConfigSecret: configSecret,
	}
}
