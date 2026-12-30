package drkit

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/db"
)

func openTestDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "kit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// sentinel makes a unique, greppable stand-in for one secret.
func sentinel(name string) string { return "SENTINEL-" + name + "-7f3a" }

// seedSecrets fills every secret-bearing place Vault stores: each storage
// backend's secret fields (and URLs with logins or tokens in them), settings,
// replication sources, Notification Channels, job scripts, item settings and
// Restore Point metadata.
// It returns the sentinels, none of which may appear in a kit.
func seedSecrets(t *testing.T, d *db.DB) []string {
	t.Helper()
	var all []string
	s := func(name string) string { v := sentinel(name); all = append(all, v); return v }
	mustJSON := func(m map[string]any) string {
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	dests := []db.StorageDestination{
		{Name: "Local", Type: "local", Config: mustJSON(map[string]any{"path": "/mnt/user/backups", "password": s("local-password")})},
		{Name: "Offsite S3", Type: "s3", DedupEnabled: true, Config: mustJSON(map[string]any{
			"bucket": "vault-bucket", "region": "eu-west-2", "base_path": "unraid",
			"access_key": s("s3-access-key"), "secret_key": s("s3-secret-key"),
			"endpoint":          "https://" + s("s3-endpoint-user") + ":" + s("s3-endpoint-pass") + "@s3.example.com/?X-Amz-Signature=" + s("s3-endpoint-query"),
			"secret_access_key": s("s3-secret-access-key"), "session_token": s("s3-session-token"),
		})},
		{Name: "Backup Server", Type: "pbs", Config: mustJSON(map[string]any{
			"host": "pbs.example.com", "port": 8007, "datastore": "store", "namespace": "unraid", "fingerprint": "ab:cd",
			"token_id": "vault@pbs!unraid", "token_secret": s("pbs-token-secret"),
		})},
		{Name: "Backup box", Type: "sftp", Config: mustJSON(map[string]any{
			"host": "sftp.example.com", "port": 2222, "user": "vault", "base_path": "/backups",
			"password": s("sftp-password"), "key_file": s("sftp-key-file"), "passphrase": s("sftp-passphrase"),
			"private_key": s("sftp-private-key"), "host_key": "SHA256:public-fingerprint",
		})},
		{Name: "NAS share", Type: "smb", Config: mustJSON(map[string]any{
			"host": "nas.lan", "port": 445, "user": "backup", "share": "vault", "base_path": "unraid",
			"password": s("smb-password"),
		})},
		{Name: "NAS export", Type: "nfs", Config: mustJSON(map[string]any{
			"host": "nas.lan", "export": "/mnt/user/backups", "base_path": "vault", "version": "4",
			"options": "nolock,soft,password=" + s("nfs-option-password"),
		})},
		{Name: "Cloud drive", Type: "webdav", Config: mustJSON(map[string]any{
			"url":      "https://" + s("webdav-url-user") + ":" + s("webdav-url-pass") + "@dav.example.com/remote.php?token=" + s("webdav-url-token"),
			"username": "vault", "password": s("webdav-password"), "base_path": "backups",
			"token": s("webdav-token"), "api_key": s("webdav-api-key"), "refresh_token": s("webdav-refresh"), "client_secret": s("webdav-client-secret"),
		})},
	}
	destIDs := map[string]int64{}
	for _, dest := range dests {
		id, err := d.CreateStorageDestination(dest)
		if err != nil {
			t.Fatalf("create %s: %v", dest.Name, err)
		}
		destIDs[dest.Name] = id
	}

	settings := map[string]string{
		"encryption_passphrase":                   s("legacy-passphrase"),
		"encryption_passphrase_hash":              s("passphrase-hash"),
		"encryption_passphrase_sealed":            s("passphrase-sealed"),
		"api_key_hash":                            s("api-key-hash"),
		"api_key_sealed":                          s("api-key-sealed"),
		"discord_webhook_url":                     "https://discord.com/api/webhooks/1/" + s("discord-webhook-token"),
		"sftp_host_key_pin:sftp.example.com:2222": s("sftp-pin"),
	}
	for k, v := range settings {
		if err := d.SetSetting(k, v); err != nil {
			t.Fatal(err)
		}
	}
	// Notification Channel secrets (#783, #847): seed every provider's secrets
	// and secret-equivalent fields (including ntfy topic, webhook URLs, auth
	// headers, HMAC secrets, tokens, user keys, SMTP password, and URL userinfo/query).
	channels := []db.NotificationChannel{
		{Name: "Ops Discord", Type: "discord", Enabled: true, Events: []string{"backup.failure"}, Config: mustJSON(map[string]any{
			"webhook_url":    "https://discord.com/api/webhooks/2/" + s("channel-webhook-token"),
			"bot_username":   "Vault",
			"bot_avatar_url": "https://" + s("discord-avatar-user") + ":" + s("discord-avatar-pass") + "@cdn.example.com/avatar.png?sig=" + s("discord-avatar-query"),
			"mention_on":     "failure", "mention_role_id": "123456789012345678",
			"unclassified": s("discord-unclassified"),
		})},
		{Name: "SMTP Alerts", Type: "email", Enabled: true, Events: []string{"backup.failure", "anomaly"}, MinAnomalySeverity: "critical", Config: mustJSON(map[string]any{
			"host": "smtp.example.com", "port": 587, "tls_mode": "starttls", "username": "vault-mailer",
			"from": "vault@example.com", "to": "ops@example.com", "password": s("email-password"),
		})},
		{Name: "Gotify Alerts", Type: "gotify", Enabled: true, Events: []string{"backup.failure"}, Config: mustJSON(map[string]any{
			"server_url": "https://" + s("gotify-url-user") + ":" + s("gotify-url-pass") + "@gotify.example.com/app?k=" + s("gotify-url-query"),
			"priority":   7, "token": s("gotify-token"),
		})},
		{Name: "ntfy Token", Type: "ntfy", Enabled: true, Events: []string{"backup.failure"}, Config: mustJSON(map[string]any{
			"server_url": "https://" + s("ntfy-url-user") + ":" + s("ntfy-url-pass") + "@ntfy.example.com/custom?auth=" + s("ntfy-url-query"),
			"priority":   4, "topic": s("ntfy-token-topic"), "token": s("ntfy-token"),
		})},
		{Name: "ntfy Basic", Type: "ntfy", Enabled: true, Events: []string{"anomaly"}, Config: mustJSON(map[string]any{
			"server_url": "https://ntfy.sh", "username": "ntfy-user", "priority": 3,
			"topic": s("ntfy-basic-topic"), "password": s("ntfy-password"),
		})},
		{Name: "Pushover Ops", Type: "pushover", Enabled: true, Events: []string{"backup.failure"}, Config: mustJSON(map[string]any{
			"device": "iphone", "sound": "pushover", "priority": 1, "retry": 60, "expire": 3600,
			"token": s("pushover-token"), "user_key": s("pushover-user-key"),
		})},
		{Name: "Slack Ops", Type: "slack", Enabled: false, Events: []string{"anomaly"}, Config: mustJSON(map[string]any{
			"webhook_url": "https://hooks.slack.com/services/T000/" + s("slack-webhook-b") + "/" + s("slack-webhook-token"),
		})},
		{Name: "Telegram Ops", Type: "telegram", Enabled: true, Events: []string{"drill.failure"}, Config: mustJSON(map[string]any{
			"chat_id": "-1001234567890", "message_thread_id": 42, "token": "123456:" + s("telegram-bot-token"),
		})},
		{Name: "LAN hook", Type: "webhook", Enabled: true, Events: []string{"anomaly"}, Config: mustJSON(map[string]any{
			"webhook_url": "http://hooks.lan/" + s("channel-hook-path") + "?key=" + s("channel-hook-query"),
			"auth_header": "Bearer " + s("channel-auth-header"),
			"secret":      s("channel-hmac-secret"), "user_key": s("channel-user-key"),
		})},
	}
	for _, ch := range channels {
		if _, err := d.CreateNotificationChannel(ch); err != nil {
			t.Fatalf("create channel %s: %v", ch.Name, err)
		}
	}
	if _, err := d.SaveDeadMansSwitch(db.DeadMansSwitch{
		Enabled: true, Mode: "healthchecks", Interval: "30m",
		TreatPartialUnhealthy: true, WithholdUnhealthy: true,
		Config: mustJSON(map[string]any{"push_url": "https://hc-ping.com/" + s("dms-global-push-token") + "?k=" + s("dms-global-query")}),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateReplicationSource(db.ReplicationSource{
		Name: "Primary", URL: "https://" + s("repl-url-user") + ":" + s("repl-url-pass") + "@primary.lan:24085",
		Config: mustJSON(map[string]any{"api_key": s("repl-api-key")}),
	}); err != nil {
		t.Fatal(err)
	}

	jobID, err := d.CreateJob(db.Job{
		Name: "Nightly appdata", Enabled: true, Schedule: "0 3 * * *", StorageDestID: destIDs["Offsite S3"],
		PreScript: "/boot/scripts/pre.sh " + s("pre-script-arg"), PostScript: s("post-script"),
		Description: s("job-description"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.SaveDeadMansSwitch(db.DeadMansSwitch{
		JobID: jobID, Enabled: true, Mode: "uptime_kuma", PartialHealthy: true,
		Config: mustJSON(map[string]any{"push_url": "https://kuma.lan/api/push/" + s("dms-job-push-token") + "?status=up"}),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "container", ItemName: "plex", Settings: `{"env":"` + s("item-settings") + `"}`}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AddJobItem(db.JobItem{JobID: jobID, ItemType: "folder", ItemName: "Flash", Settings: `{"preset":"flash"}`}); err != nil {
		t.Fatal(err)
	}
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "success", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRestorePoint(db.RestorePoint{
		JobRunID: runID, JobID: jobID, BackupType: "full", StoragePath: "Nightly appdata/2026-12-12",
		Metadata: `{"note":"` + s("rp-metadata") + `"}`, SizeBytes: 123456789,
	}); err != nil {
		t.Fatal(err)
	}
	return all
}

func testOptions(key []byte) Options {
	return Options{
		Now:           time.Date(2026, 12, 13, 9, 30, 0, 0, time.UTC),
		Hostname:      "Tower",
		UnraidVersion: "7.2.0",
		VaultVersion:  "2026.12.00",
		ServerKey:     key,
	}
}

func readZip(t *testing.T, body []byte) map[string][]byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("not a ZIP: %v", err)
	}
	out := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		out[f.Name] = b
	}
	return out
}

func buildKit(t *testing.T, d *db.DB, key []byte, includeKey bool) map[string][]byte {
	t.Helper()
	kit, err := Collect(context.Background(), d, testOptions(key))
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	var buf bytes.Buffer
	var include []byte
	if includeKey {
		include = key
	}
	if err := Write(&buf, kit, include); err != nil {
		t.Fatalf("Write: %v", err)
	}
	// Secrets must not hide in the raw (compressed) bytes either, e.g. as a
	// stored entry or a ZIP comment.
	return readZip(t, buf.Bytes())
}

func TestKitNeverContainsSecrets(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		d := openTestDB(t)
		key := bytes.Repeat([]byte{0x5a}, crypto.ServerKeySize)
		if sealed {
			d.SetCredentialKey(key)
		}
		secrets := seedSecrets(t, d)
		files := buildKit(t, d, key, false)
		for name, body := range files {
			for _, secret := range secrets {
				if bytes.Contains(body, []byte(secret)) {
					t.Errorf("sealed=%v: %s contains secret %q", sealed, name, secret)
				}
			}
			if bytes.Contains(body, key) {
				t.Errorf("sealed=%v: %s contains the raw server key", sealed, name)
			}
			if bytes.Contains(body, []byte("vault-sealed:")) {
				t.Errorf("sealed=%v: %s contains a sealed credential token", sealed, name)
			}
		}
		if _, ok := files["vault.key"]; ok {
			t.Errorf("sealed=%v: vault.key included without opting in", sealed)
		}
		if _, ok := files["SECURITY-WARNING.txt"]; ok {
			t.Errorf("sealed=%v: SECURITY-WARNING.txt included without vault.key", sealed)
		}
	}
}

func TestKitAlwaysHasGuideManifestAndReadme(t *testing.T) {
	d := openTestDB(t)
	seedSecrets(t, d)
	key := bytes.Repeat([]byte{0x11}, crypto.ServerKeySize)
	files := buildKit(t, d, key, false)
	for _, name := range []string{"recovery-guide.html", "recovery-manifest.json", "README.txt"} {
		if len(files[name]) == 0 {
			t.Errorf("%s missing or empty", name)
		}
	}
	fingerprint := crypto.ServerKeyFingerprint(key)
	for _, name := range []string{"recovery-guide.html", "README.txt", "recovery-manifest.json"} {
		body := string(files[name])
		for _, want := range []string{"Tower", "7.2.0", "2026.12.00", "2026-12-13T09:30:00Z", fingerprint,
			"Offsite S3", "vault-bucket", "eu-west-2", "sftp.example.com", "Nightly appdata", "plex", "Flash",
			"/boot/config/plugins/vault/vault.key", "vault recover"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s does not mention %q", name, want)
			}
		}
	}
}

func TestManifestDescribesServerDestinationsAndJobs(t *testing.T) {
	d := openTestDB(t)
	seedSecrets(t, d)
	key := bytes.Repeat([]byte{0x22}, crypto.ServerKeySize)
	files := buildKit(t, d, key, false)

	var m Kit
	if err := json.Unmarshal(files["recovery-manifest.json"], &m); err != nil {
		t.Fatalf("manifest is not JSON: %v", err)
	}
	if m.FormatVersion != 1 {
		t.Errorf("format_version = %d, want 1", m.FormatVersion)
	}
	if m.Server.Hostname != "Tower" || m.Server.UnraidVersion != "7.2.0" || m.Server.VaultVersion != "2026.12.00" {
		t.Errorf("server = %+v", m.Server)
	}
	if !m.Server.BackupPassphraseConfigured {
		t.Error("backup_passphrase_configured = false, want true (a hash is stored)")
	}
	if m.Server.ServerKeyFingerprint != crypto.ServerKeyFingerprint(key) {
		t.Errorf("fingerprint = %q", m.Server.ServerKeyFingerprint)
	}
	if m.Server.ServerKeyIncluded {
		t.Error("server_key_included = true without opting in")
	}
	if len(m.Destinations) != 7 {
		t.Fatalf("destinations = %d, want 7", len(m.Destinations))
	}
	byName := map[string]Destination{}
	for _, dest := range m.Destinations {
		byName[dest.Name] = dest
	}

	s3 := byName["Offsite S3"]
	if !s3.Deduplicated {
		t.Error("S3 destination should be marked deduplicated")
	}
	if s3.Details["bucket"] != "vault-bucket" || s3.Details["region"] != "eu-west-2" || s3.Details["endpoint"] != "https://s3.example.com/" {
		t.Errorf("s3 details = %v", s3.Details)
	}
	if s3.RecoverTemplate["secret_key"] != SecretPlaceholder || s3.RecoverTemplate["access_key"] != SecretPlaceholder {
		t.Errorf("s3 template secrets = %v", s3.RecoverTemplate)
	}
	if s3.RecoverTemplate["bucket"] != "vault-bucket" {
		t.Errorf("s3 template bucket = %v", s3.RecoverTemplate["bucket"])
	}
	if !strings.Contains(s3.RecoverCommand, "vault recover list --type s3 --config-file") || !strings.Contains(s3.RecoverCommand, "--key vault.key") {
		t.Errorf("s3 command = %q", s3.RecoverCommand)
	}

	sftp := byName["Backup box"]
	if sftp.Details["host"] != "sftp.example.com" || sftp.Details["port"] != float64(2222) || sftp.Details["user"] != "vault" {
		t.Errorf("sftp details = %v", sftp.Details)
	}
	if sftp.RecoverTemplate["password"] != SecretPlaceholder || sftp.RecoverTemplate["key_file"] != SecretPlaceholder {
		t.Errorf("sftp template = %v", sftp.RecoverTemplate)
	}
	if strings.Contains(sftp.RecoverCommand, "--key vault.key") {
		t.Errorf("non-dedup command asks for vault.key: %q", sftp.RecoverCommand)
	}

	if got := byName["NAS export"].Details["options"]; got != "nolock,soft" {
		t.Errorf("nfs options = %v, want credentials dropped", got)
	}
	if byName["NAS export"].RecoverTemplate != nil {
		t.Error("the recover CLI does not mount NFS, so NFS has no config template")
	}
	if cmd := byName["NAS export"].RecoverCommand; !strings.Contains(cmd, "--path") {
		t.Errorf("nfs command = %q, want a mounted --path", cmd)
	}
	if got := byName["Cloud drive"].Details["url"]; got != "https://dav.example.com/remote.php" {
		t.Errorf("webdav url = %v", got)
	}
	if got := byName["Local"].RecoverCommand; !strings.Contains(got, `--path "/mnt/user/backups"`) {
		t.Errorf("local command = %q", got)
	}

	if len(m.Jobs) != 1 {
		t.Fatalf("jobs = %d, want 1", len(m.Jobs))
	}
	job := m.Jobs[0]
	if job.Name != "Nightly appdata" || job.Schedule != "0 3 * * *" || job.Destination != "Offsite S3" || !job.Enabled {
		t.Errorf("job = %+v", job)
	}
	if len(job.Items) != 2 || job.Items[0].Name != "plex" || job.Items[0].Type != "container" {
		t.Errorf("items = %+v", job.Items)
	}
	if job.LatestRestorePoint == nil || job.LatestRestorePoint.SizeBytes != 123456789 || job.LatestRestorePoint.CreatedAt.IsZero() {
		t.Errorf("latest restore point = %+v", job.LatestRestorePoint)
	}
	if len(m.Steps) < 4 {
		t.Errorf("steps = %d, want step-by-step instructions", len(m.Steps))
	}
}

func TestKitIncludesServerKeyOnlyWhenAsked(t *testing.T) {
	d := openTestDB(t)
	key := bytes.Repeat([]byte{0x33}, crypto.ServerKeySize)
	files := buildKit(t, d, key, true)
	if !bytes.Equal(files["vault.key"], key) {
		t.Errorf("vault.key = %x, want the server key", files["vault.key"])
	}
	warning := string(files["SECURITY-WARNING.txt"])
	if !strings.Contains(warning, "vault.key") || !strings.Contains(warning, crypto.ServerKeyFingerprint(key)) {
		t.Errorf("SECURITY-WARNING.txt = %q", warning)
	}
	var m Kit
	if err := json.Unmarshal(files["recovery-manifest.json"], &m); err != nil {
		t.Fatal(err)
	}
	if !m.Server.ServerKeyIncluded {
		t.Error("server_key_included = false with vault.key in the kit")
	}
}

func TestWriteRejectsMalformedServerKey(t *testing.T) {
	if err := Write(io.Discard, Kit{}, []byte("short")); err == nil {
		t.Error("Write accepted a server key of the wrong size")
	}
}

func TestEmptyInstallStillExports(t *testing.T) {
	d := openTestDB(t)
	files := buildKit(t, d, nil, false)
	var m Kit
	if err := json.Unmarshal(files["recovery-manifest.json"], &m); err != nil {
		t.Fatal(err)
	}
	if m.Server.ServerKeyFingerprint != "" || m.Server.BackupPassphraseConfigured {
		t.Errorf("server = %+v", m.Server)
	}
	if m.Destinations == nil || m.Jobs == nil || m.NotificationChannels == nil || m.DeadMansSwitch.Jobs == nil {
		t.Error("empty lists must encode as [] for consumers, not null")
	}
	if m.DeadMansSwitch.Global != nil {
		t.Errorf("unconfigured global DMS should be nil, got %+v", m.DeadMansSwitch.Global)
	}
}

func TestGuideEscapesHTML(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.CreateStorageDestination(db.StorageDestination{Name: `<script>alert(1)</script>`, Type: "local", Config: `{"path":"/mnt/x"}`}); err != nil {
		t.Fatal(err)
	}
	files := buildKit(t, d, nil, false)
	if strings.Contains(string(files["recovery-guide.html"]), "<script>alert(1)") {
		t.Error("destination name was not escaped in the HTML guide")
	}
}

func TestFilename(t *testing.T) {
	at := time.Date(2026, 12, 13, 23, 0, 0, 0, time.UTC)
	cases := map[string]string{
		"Tower":                  "vault-dr-kit-Tower-2026-12-13.zip",
		"":                       "vault-dr-kit-unraid-2026-12-13.zip",
		`bad"name/../x y`:        "vault-dr-kit-bad-name-..-x-y-2026-12-13.zip",
		strings.Repeat("a", 200): "vault-dr-kit-" + strings.Repeat("a", 63) + "-2026-12-13.zip",
	}
	for host, want := range cases {
		if got := Filename(host, at); got != want {
			t.Errorf("Filename(%q) = %q, want %q", host, got, want)
		}
	}
}

func TestReadUnraidVersion(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) string {
		p := filepath.Join(dir, "unraid-version")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if got := ReadUnraidVersion(write("version=\"7.2.0\"\n")); got != "7.2.0" {
		t.Errorf("quoted = %q", got)
	}
	if got := ReadUnraidVersion(write("version=6.13.0-beta.2.1\n")); got != "6.13.0-beta.2.1" {
		t.Errorf("unquoted = %q", got)
	}
	if got := ReadUnraidVersion(write("garbage")); got != "unknown" {
		t.Errorf("garbage = %q", got)
	}
	if got := ReadUnraidVersion(filepath.Join(dir, "missing")); got != "unknown" {
		t.Errorf("missing = %q", got)
	}
	if got := ReadUnraidVersion(write("version=\"<b>7</b>\"")); got != "unknown" {
		t.Errorf("unsafe = %q", got)
	}
}
