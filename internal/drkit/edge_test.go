package drkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// The kit lists how to reach a PBS Destination, and that vault recover cannot
// read it (#1118).
func TestPBSDestination(t *testing.T) {
	d := describeDestination(db.StorageDestination{ID: 7, Type: "pbs", Config: `{"host":"pbs.example.com","port":8007,"datastore":"store","namespace":"unraid","fingerprint":"ab:cd","token_id":"vault@pbs!unraid","token_secret":"hidden","bandwidth_limit_mbps":5}`}, true)
	want := map[string]any{
		"host": "pbs.example.com", "port": int64(8007), "datastore": "store", "namespace": "unraid",
		"fingerprint": "ab:cd", "token_id": "vault@pbs!unraid",
	}
	if !reflect.DeepEqual(d.Details, want) {
		t.Errorf("details = %v, want %v", d.Details, want)
	}
	if !slices.Equal(d.SecretsNeeded, []string{"token_secret"}) || d.RecoverTemplate != nil || d.TemplateFile != "" {
		t.Errorf("secrets %v, template %v %q", d.SecretsNeeded, d.RecoverTemplate, d.TemplateFile)
	}
	if d.RecoverCommand != "Proxmox Backup Server Destinations do not support vault recover." {
		t.Errorf("recover command = %q", d.RecoverCommand)
	}
}

// The kit says which keyfile the new server needs, but does not contain it.
func TestPBSDestinationWithAKeyfile(t *testing.T) {
	d := describeDestination(db.StorageDestination{ID: 7, Type: "pbs", Config: `{"host":"pbs.example.com","token_secret":"hidden","encryption_key":"{\"data\":\"hidden\"}","encryption_key_passphrase":"hidden","encryption_key_fingerprint":"ab:cd"}`}, true)
	if d.Details["encryption_key_fingerprint"] != "ab:cd" || strings.Contains(fmt.Sprintf("%+v", d), "hidden") {
		t.Errorf("destination = %+v", d)
	}
	if steps := strings.Join(recoverySteps(Kit{Destinations: []Destination{d}}), "\n"); !strings.Contains(steps, "Import the PBS keyfile with the fingerprint ab:cd") {
		t.Errorf("steps = %s", steps)
	}
	if want := []string{"token_secret", "encryption_key", "encryption_key_passphrase"}; !slices.Equal(slices.Sorted(slices.Values(d.SecretsNeeded)), slices.Sorted(slices.Values(want))) {
		t.Errorf("secrets = %v, want %v", d.SecretsNeeded, want)
	}
}

// Odd or hostile settings values are dropped rather than exported as-is.
func TestDestinationEdgeValues(t *testing.T) {
	cases := []struct {
		name, typ, config string
		check             func(t *testing.T, d Destination)
	}{
		{"sealed public field", "local", `{"path":"vault-sealed:v1:abc"}`, func(t *testing.T, d Destination) {
			if _, ok := d.Details["path"]; ok {
				t.Errorf("sealed value exported: %v", d.Details)
			}
			if d.RecoverCommand != `vault recover list --path ""` {
				t.Errorf("command = %q", d.RecoverCommand)
			}
		}},
		{"odd types", "sftp", `{"HOST":"ftp://u:pw@h.example/x?t=1","port":22.5,"base_path":{"a":1},"user":["x"]}`, func(t *testing.T, d Destination) {
			if d.Details["host"] != "ftp://h.example/x" {
				t.Errorf("host = %v", d.Details["host"])
			}
			for _, f := range []string{"port", "base_path", "user"} {
				if _, ok := d.Details[f]; ok {
					t.Errorf("%s exported: %v", f, d.Details[f])
				}
			}
			if len(d.SecretsNeeded) != 1 || d.SecretsNeeded[0] != "password" {
				t.Errorf("secrets = %v, want the SFTP password by default", d.SecretsNeeded)
			}
		}},
		{"unparsable url", "webdav", `{"url":"https://%zz","username":"u"}`, func(t *testing.T, d Destination) {
			if _, ok := d.Details["url"]; ok {
				t.Errorf("bad url exported: %v", d.Details["url"])
			}
			if _, ok := d.RecoverTemplate["password"]; ok {
				t.Error("template asks for a password the destination never had")
			}
		}},
		{"nfs at export root", "nfs", `{"host":"nas","export":"/e","options":"rw, ,krb5key=x,user@realm"}`, func(t *testing.T, d Destination) {
			if !strings.Contains(d.RecoverCommand, `--path "/mnt/vault-recovery"`) {
				t.Errorf("command = %q", d.RecoverCommand)
			}
			if d.Details["options"] != "rw" {
				t.Errorf("options = %v", d.Details["options"])
			}
		}},
		{"malformed config", "smb", `not json`, func(t *testing.T, d Destination) {
			if len(d.Details) != 0 {
				t.Errorf("details = %v", d.Details)
			}
		}},
		{"unknown backend", "rclone", `{"remote":"x","password":"p"}`, func(t *testing.T, d Destination) {
			if len(d.Details) != 0 || d.RecoverTemplate != nil || !strings.Contains(d.RecoverCommand, "do not support vault recover") {
				t.Errorf("unknown backend = %+v", d)
			}
		}},
		{"quoting", "local", "{\"path\":\"/mnt/a \\\"b\\\" $HOME `x` \\\\\"}", func(t *testing.T, d Destination) {
			want := "vault recover list --path \"/mnt/a \\\"b\\\" \\$HOME \\`x\\` \\\\\""
			if d.RecoverCommand != want {
				t.Errorf("command = %s, want %s", d.RecoverCommand, want)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t, describeDestination(db.StorageDestination{ID: 9, Name: tc.name, Type: tc.typ, Config: tc.config}, false))
		})
	}
}

func TestPassphraseFlagInCommands(t *testing.T) {
	d := describeDestination(db.StorageDestination{ID: 1, Type: "smb", DedupEnabled: true, Config: `{"host":"h","share":"s"}`}, true)
	if !strings.HasSuffix(d.RecoverCommand, "--key vault.key --passphrase-file passphrase.txt") {
		t.Errorf("command = %q", d.RecoverCommand)
	}
}

func TestCollectSkipsLegacyHistoryAndListsDisabledJobs(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.CreateJob(db.Job{Name: "Imported", JobKind: db.JobKindLegacyHistory}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateJob(db.Job{Name: "Paused"}); err != nil {
		t.Fatal(err)
	}
	kit, err := Collect(context.Background(), d, testOptions(nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(kit.Jobs) != 1 || kit.Jobs[0].Name != "Paused" || kit.Jobs[0].Enabled || kit.Jobs[0].LatestRestorePoint != nil {
		t.Fatalf("jobs = %+v", kit.Jobs)
	}
	var buf bytes.Buffer
	if err := Write(&buf, kit, nil); err != nil {
		t.Fatal(err)
	}
	files := readZip(t, buf.Bytes())
	if !strings.Contains(string(files[ReadmeFile]), "Paused -> none (schedule: none, disabled)") {
		t.Errorf("README:\n%s", files[ReadmeFile])
	}
}

func TestCollectReportsDatabaseErrors(t *testing.T) {
	d := openTestDB(t)
	_ = d.Close()
	if _, err := Collect(context.Background(), d, testOptions(nil)); err == nil {
		t.Error("Collect on a closed database succeeded")
	}
}

type failAfter struct{ n int }

var errFull = errors.New("disk full")

func (f *failAfter) Write(p []byte) (int, error) {
	if len(p) > f.n {
		return 0, errFull
	}
	f.n -= len(p)
	return len(p), nil
}

func TestWriteReportsWriterErrors(t *testing.T) {
	kit := Kit{Destinations: []Destination{{Name: "x", Type: "s3", RecoverTemplate: map[string]any{"bucket": "b"}, TemplateFile: "templates/destination-1-s3.json"}}}
	var full bytes.Buffer
	if err := Write(&full, kit, nil); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{0, 40, full.Len() / 2, full.Len() - 30} {
		if err := Write(&failAfter{n: limit}, kit, nil); !errors.Is(err, errFull) {
			t.Errorf("limit %d: err = %v, want the writer's error", limit, err)
		}
	}
}

func TestWriteFillsDefaultsForAZeroKit(t *testing.T) {
	var buf bytes.Buffer
	if err := Write(&buf, Kit{}, nil); err != nil {
		t.Fatal(err)
	}
	var m Kit
	if err := json.Unmarshal(readZip(t, buf.Bytes())[ManifestFile], &m); err != nil {
		t.Fatal(err)
	}
	if m.Destinations == nil || m.Jobs == nil || m.NotificationChannels == nil || m.DeadMansSwitch.Jobs == nil || len(m.Steps) == 0 {
		t.Errorf("manifest = %+v", m)
	}
}

func TestWriteRejectsUnencodableTemplate(t *testing.T) {
	kit := Kit{Destinations: []Destination{{Name: "x", RecoverTemplate: map[string]any{"bad": func() {}}, TemplateFile: "t.json"}}}
	if err := Write(&bytes.Buffer{}, kit, nil); err == nil {
		t.Error("Write accepted a manifest it cannot encode")
	}
}

// Review #784-1: Vault stores the S3 endpoint as typed, and the adapter adds
// https:// to a bare host. The kit must keep such endpoints, or the recover
// template silently talks to AWS instead of B2 or MinIO.
func TestS3EndpointWithoutSchemeIsKept(t *testing.T) {
	for in, want := range map[string]string{
		"s3.us-west-002.backblazeb2.com":      "https://s3.us-west-002.backblazeb2.com",
		"192.168.1.10:9000":                   "https://192.168.1.10:9000",
		"http://minio.lan:9000/":              "http://minio.lan:9000/",
		"https://s3.example.com/path?token=x": "https://s3.example.com/path",
	} {
		cfg, _ := json.Marshal(map[string]any{"bucket": "b", "endpoint": in})
		d := describeDestination(db.StorageDestination{ID: 4, Type: "s3", Config: string(cfg)}, false)
		if d.Details["endpoint"] != want || d.RecoverTemplate["endpoint"] != want {
			t.Errorf("endpoint %q: details %v, template %v, want %q", in, d.Details["endpoint"], d.RecoverTemplate["endpoint"], want)
		}
	}
	d := describeDestination(db.StorageDestination{Type: "s3", Config: `{"endpoint":"ftp://x"}`}, false)
	if _, ok := d.Details["endpoint"]; ok {
		t.Errorf("an endpoint the adapter refuses was exported: %v", d.Details["endpoint"])
	}
}

// Review #784-2: a URL with a login in it is sealed whole at rest. When the
// config is locked (vault.key missing or different) the kit cannot show it,
// so the template asks for it instead of dropping it.
func TestLockedURLsBecomePlaceholders(t *testing.T) {
	d := openTestDB(t)
	d.SetCredentialKey(bytes.Repeat([]byte{0x44}, 32))
	login := sentinel("sealed-url-login")
	if _, err := d.CreateStorageDestination(db.StorageDestination{Name: "Dav", Type: "webdav",
		Config: `{"url":"https://vault:` + login + `@dav.example.com/remote.php/dav","base_path":"b"}`}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateStorageDestination(db.StorageDestination{Name: "Minio", Type: "s3",
		Config: `{"bucket":"b","endpoint":"https://k:` + login + `@minio.lan:9000"}`}); err != nil {
		t.Fatal(err)
	}
	other := bytes.Repeat([]byte{0x45}, 32)
	d.SetCredentialKey(other) // a different vault.key: the configs read as locked
	kit, err := Collect(context.Background(), d, testOptions(other))
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]string{"Dav": "url", "Minio": "endpoint"}
	for _, dest := range kit.Destinations {
		field := fields[dest.Name]
		if dest.RecoverTemplate[field] != SecretPlaceholder {
			t.Errorf("%s template %s = %v, want %s", dest.Name, field, dest.RecoverTemplate[field], SecretPlaceholder)
		}
		if !slices.Contains(dest.SecretsNeeded, field) {
			t.Errorf("%s secrets_needed = %v, want %s listed", dest.Name, dest.SecretsNeeded, field)
		}
		if _, ok := dest.Details[field]; ok {
			t.Errorf("%s details show the sealed %s", dest.Name, field)
		}
	}
	var buf bytes.Buffer
	if err := Write(&buf, kit, nil); err != nil {
		t.Fatal(err)
	}
	for name, body := range readZip(t, buf.Bytes()) {
		if bytes.Contains(body, []byte(login)) || bytes.Contains(body, []byte("vault-sealed:")) {
			t.Errorf("%s leaks the sealed URL", name)
		}
	}
}

// With the key loaded the login is stripped from the URL. Like the WebDAV
// adapter, the kit keeps the user name and asks for the password.
func TestURLLoginBecomesUsernameAndPasswordPlaceholder(t *testing.T) {
	d := openTestDB(t)
	key := bytes.Repeat([]byte{0x46}, 32)
	d.SetCredentialKey(key)
	login := sentinel("open-url-login")
	if _, err := d.CreateStorageDestination(db.StorageDestination{Name: "Dav", Type: "webdav",
		Config: `{"url":"https://vault:` + login + `@dav.example.com/remote.php/dav"}`}); err != nil {
		t.Fatal(err)
	}
	kit, err := Collect(context.Background(), d, testOptions(key))
	if err != nil {
		t.Fatal(err)
	}
	dest := kit.Destinations[0]
	if dest.Details["url"] != "https://dav.example.com/remote.php/dav" || dest.Details["username"] != "vault" {
		t.Errorf("details = %v", dest.Details)
	}
	if dest.RecoverTemplate["password"] != SecretPlaceholder || !slices.Contains(dest.SecretsNeeded, "password") {
		t.Errorf("template = %v, secrets = %v; want the URL's password asked for", dest.RecoverTemplate, dest.SecretsNeeded)
	}
	var buf bytes.Buffer
	if err := Write(&buf, kit, nil); err != nil {
		t.Fatal(err)
	}
	for name, body := range readZip(t, buf.Bytes()) {
		if bytes.Contains(body, []byte(login)) {
			t.Errorf("%s leaks the URL password", name)
		}
	}
}

// Review #784-4: Vault cannot rotate the Server Key, so the warning must not
// suggest it can be undone; it tells the operator what to rotate instead.
func TestSecurityWarningGivesWorkableAdvice(t *testing.T) {
	text := securityWarning(Kit{Server: Server{Hostname: "Tower", ServerKeyFingerprint: "abcd"}})
	if strings.Contains(text, "set a Backup Passphrase") {
		t.Errorf("warning still offers a passphrase as the fix:\n%s", text)
	}
	for _, want := range []string{"storage passwords", "API key", "webhook", "cannot be changed"} {
		if !strings.Contains(text, want) {
			t.Errorf("warning lacks %q:\n%s", want, text)
		}
	}
}

// A Vault with only a PBS Destination has no database to recover from, and vault
// recover cannot read it: the kit describes the import instead (#1129).
func TestRecoveryStepsForPBS(t *testing.T) {
	pbs := describeDestination(db.StorageDestination{Name: "Backup Server", Type: "pbs", BackupDatabaseEnabled: true, Config: `{"host":"pbs.example.com","encryption_key_fingerprint":"ab:cd"}`}, false)
	nas := describeDestination(db.StorageDestination{Name: "NAS", Type: "smb", BackupDatabaseEnabled: true, Config: `{}`}, false)
	if pbs.DatabaseBackup || !nas.DatabaseBackup {
		t.Errorf("database backup: PBS %v, NAS %v", pbs.DatabaseBackup, nas.DatabaseBackup)
	}
	steps := func(dests ...Destination) string { return strings.Join(recoverySteps(Kit{Destinations: dests}), "\n") }
	check := func(got string, want, without []string) {
		t.Helper()
		for _, text := range want {
			if !strings.Contains(got, text) {
				t.Errorf("no %q in\n%s", text, got)
			}
		}
		for _, text := range without {
			if strings.Contains(got, text) {
				t.Errorf("%q in\n%s", text, got)
			}
		}
	}
	imports := []string{`"Backup Server" holds no copy`, "click Import on its card", "DatastoreReader", "DatastorePowerUser", "for its user too", "fingerprint ab:cd", "set a schedule"}
	check(steps(pbs), append(imports, "Import its backups instead"), []string{"Recover Vault", "vault recover"})
	check(steps(pbs, nas), append(imports, "Recover Vault. Connect a Destination that holds a copy of the Vault database (NAS)", "When you cannot restore the database", "vault recover"), nil)
	check(steps(nas), []string{"one of the Destinations listed in this kit", "vault recover"}, []string{"Import"})
	check(steps(), []string{"Recover Vault", "vault recover"}, []string{"Import"})
}

// The kit names the newest Restore Point that can be restored, and says so when
// there is none left (#1128).
func TestKitSkipsRestorePointsThatWereNotFound(t *testing.T) {
	d := openTestDB(t)
	destID, err := d.CreateStorageDestination(db.StorageDestination{Name: "Backup Server", Type: "pbs", Config: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := d.CreateJob(db.Job{Name: "Documents", StorageDestID: destID, BackupTypeChain: "full"})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for i := range 2 {
		runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "completed", BackupType: "full"})
		if err != nil {
			t.Fatal(err)
		}
		id, err := d.CreateRestorePoint(db.RestorePoint{JobRunID: runID, JobID: jobID, StorageDestID: destID, BackupType: "full", Metadata: "{}", SizeBytes: int64(i + 1)})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	collect := func() (Job, string) {
		t.Helper()
		kit, err := Collect(t.Context(), d, Options{})
		if err != nil {
			t.Fatal(err)
		}
		return kit.Jobs[0], readme(kit)
	}
	if err := d.SetPBSAvailability(t.Context(), ids[1], "not found", ""); err != nil {
		t.Fatal(err)
	}
	if job, _ := collect(); job.LatestRestorePoint == nil || job.LatestRestorePoint.SizeBytes != 1 || job.BackupsNotFound {
		t.Errorf("job = %+v", job)
	}
	if err := d.SetPBSAvailability(t.Context(), ids[0], "not found", ""); err != nil {
		t.Fatal(err)
	}
	if job, text := collect(); job.LatestRestorePoint != nil || !job.BackupsNotFound || !strings.Contains(text, "did not find the backups") {
		t.Errorf("job = %+v\n%s", job, text)
	}
}
