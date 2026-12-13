package drkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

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
			if len(d.Details) != 0 || d.RecoverTemplate != nil || !strings.Contains(d.RecoverCommand, "cannot be read") {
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
	if m.Destinations == nil || m.Jobs == nil || len(m.Steps) == 0 {
		t.Errorf("manifest = %+v", m)
	}
}

func TestWriteRejectsUnencodableTemplate(t *testing.T) {
	kit := Kit{Destinations: []Destination{{Name: "x", RecoverTemplate: map[string]any{"bad": func() {}}, TemplateFile: "t.json"}}}
	if err := Write(&bytes.Buffer{}, kit, nil); err == nil {
		t.Error("Write accepted a manifest it cannot encode")
	}
}
