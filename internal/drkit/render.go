package drkit

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/crypto"
	"github.com/tinkerologie/vault/internal/format"
)

// Entry names at the ZIP root.
const (
	GuideFile    = "recovery-guide.html"
	ManifestFile = "recovery-manifest.json"
	ReadmeFile   = "README.txt"
	KeyFile      = "vault.key"
	WarningFile  = "SECURITY-WARNING.txt"
)

// Write streams the kit as a ZIP. serverKey is included as vault.key, with
// SECURITY-WARNING.txt beside it, only when non-empty; it must then be a
// whole Server Key.
func Write(w io.Writer, kit Kit, serverKey []byte) error {
	if len(serverKey) > 0 && len(serverKey) != crypto.ServerKeySize {
		return errors.New("server key has the wrong size")
	}
	kit.Server.ServerKeyIncluded = len(serverKey) > 0
	if kit.Destinations == nil {
		kit.Destinations = []Destination{}
	}
	if kit.Jobs == nil {
		kit.Jobs = []Job{}
	}
	if kit.NotificationChannels == nil {
		kit.NotificationChannels = []NotificationChannel{}
	}
	if kit.DeadMansSwitch.Jobs == nil {
		kit.DeadMansSwitch.Jobs = []JobDeadMansSwitch{}
	}
	if kit.Steps == nil {
		kit.Steps = recoverySteps(kit)
	}

	manifest, err := json.MarshalIndent(kit, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding the manifest: %w", err)
	}
	var guide bytes.Buffer
	if err := guideTemplate.Execute(&guide, kit); err != nil {
		return fmt.Errorf("rendering the guide: %w", err)
	}

	zw := zip.NewWriter(w)
	modified := kit.Server.ExportedAt
	if modified.IsZero() {
		modified = time.Now().UTC()
	}
	add := func(name string, body []byte) error {
		fw, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: modified})
		if err != nil {
			return fmt.Errorf("adding %s: %w", name, err)
		}
		if _, err := fw.Write(body); err != nil {
			return fmt.Errorf("writing %s: %w", name, err)
		}
		return nil
	}
	entries := []struct {
		name string
		body []byte
	}{
		{ReadmeFile, []byte(readme(kit))},
		{GuideFile, guide.Bytes()},
		{ManifestFile, append(manifest, '\n')},
	}
	for _, d := range kit.Destinations {
		if d.RecoverTemplate == nil || d.TemplateFile == "" {
			continue
		}
		body, err := json.MarshalIndent(d.RecoverTemplate, "", "  ")
		if err != nil {
			return fmt.Errorf("encoding the template of %s: %w", d.Name, err)
		}
		entries = append(entries, struct {
			name string
			body []byte
		}{d.TemplateFile, append(body, '\n')})
	}
	if kit.Server.ServerKeyIncluded {
		entries = append(entries,
			struct {
				name string
				body []byte
			}{KeyFile, serverKey},
			struct {
				name string
				body []byte
			}{WarningFile, []byte(securityWarning(kit))},
		)
	}
	for _, e := range entries {
		if err := add(e.name, e.body); err != nil {
			return err
		}
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("finishing the ZIP: %w", err)
	}
	return nil
}

func securityWarning(kit Kit) string {
	return strings.Join([]string{
		"SECURITY WARNING: this Disaster Recovery Kit contains vault.key",
		"",
		"vault.key is the Server Key of " + format.Terminal(kit.Server.Hostname) + " (fingerprint " + kit.Server.ServerKeyFingerprint + ").",
		"Anyone with this file and access to your backup storage can open your",
		"deduplicated backups and the credentials sealed in a copy of the Vault database.",
		"",
		"- Keep this ZIP somewhere only you can reach: an encrypted USB drive, a",
		"  password manager attachment, or an encrypted archive.",
		"- Do not keep the only copy on the Unraid server it protects.",
		"- Do not email it or store it unencrypted in shared cloud folders.",
		"- To restore, copy vault.key to " + ServerKeyPath + " before starting Vault.",
		"",
		"If you think this file was exposed:",
		"- vault.key cannot be changed in Vault, so treat everything it sealed as",
		"  exposed, including copies of the Vault database on your Destinations.",
		"- Change the storage passwords and S3 access keys of your Destinations at",
		"  the storage provider, then enter the new ones in Vault.",
		"- Rotate the Vault API key, and the API keys of replication sources and",
		"  any notification webhook (for example Discord) Vault uses.",
		"- Restrict who can reach your Destinations: backups already written there",
		"  stay readable with this key.",
		"",
	}, "\n")
}

func readme(kit Kit) string {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	t := format.Terminal
	line("VAULT DISASTER RECOVERY KIT")
	line("===========================")
	line("")
	line("This kit holds no storage passwords, S3 keys, API keys, notification secrets, push URLs or Backup Passphrases.")
	line("Keep those in your password manager; you will need them to recover.")
	line("")
	line("SERVER")
	line("  Hostname:                     %s", t(kit.Server.Hostname))
	line("  Unraid version:               %s", t(kit.Server.UnraidVersion))
	line("  Vault version:                %s", t(kit.Server.VaultVersion))
	line("  Exported at:                  %s", kit.Server.ExportedAt.Format(time.RFC3339))
	line("  vault.key fingerprint:        %s", orNone(kit.Server.ServerKeyFingerprint))
	line("  vault.key included:           %s", yesNo(kit.Server.ServerKeyIncluded))
	line("  Backup Passphrase configured: %s", yesNo(kit.Server.BackupPassphraseConfigured))
	line("  vault.key location on Unraid: %s", ServerKeyPath)
	line("")
	line("DESTINATIONS")
	if len(kit.Destinations) == 0 {
		line("  None configured.")
	}
	for _, d := range kit.Destinations {
		line("  %s (%s)", t(d.Name), d.Type)
		for _, k := range sortedKeys(d.Details) {
			line("    %s: %s", k, t(fmt.Sprint(d.Details[k])))
		}
		line("    Deduplicated: %s, Vault database backup: %s", yesNo(d.Deduplicated), yesNo(d.DatabaseBackup))
		if len(d.SecretsNeeded) > 0 {
			line("    Secrets to have ready: %s", strings.Join(d.SecretsNeeded, ", "))
		}
		line("    Read without Vault: %s", t(d.RecoverCommand))
		if d.TemplateFile != "" {
			line("    Config template: %s", d.TemplateFile)
		}
	}
	line("")
	line("JOBS")
	if len(kit.Jobs) == 0 {
		line("  None configured.")
	}
	for _, j := range kit.Jobs {
		line("  %s -> %s (schedule: %s, %s)", t(j.Name), t(orNone(j.Destination)), t(orNone(j.Schedule)), enabled(j.Enabled))
		if j.LatestRestorePoint != nil {
			line("    Latest Restore Point: %s, %s%s", j.LatestRestorePoint.CreatedAt.Format(time.RFC3339), format.Bytes(float64(j.LatestRestorePoint.SizeBytes)), onDestination(t(j.LatestRestorePoint.Destination)))
		} else {
			line("    Latest Restore Point: %s", noRestorePoint(j))
		}
		if len(j.RestorePointDestinations) > 0 {
			line("    Restore Points stored on: %s", t(strings.Join(j.RestorePointDestinations, ", ")))
		}
		for _, it := range j.Items {
			line("    - %s (%s)", t(it.Name), t(it.Type))
		}
	}
	line("")
	line("NOTIFICATION CHANNELS")
	if len(kit.NotificationChannels) == 0 {
		line("  None configured.")
	}
	for _, ch := range kit.NotificationChannels {
		line("  %s (%s, %s)", t(ch.Name), t(ch.Type), enabled(ch.Enabled))
		if len(ch.Events) > 0 {
			evts := make([]string, len(ch.Events))
			for i, e := range ch.Events {
				evts[i] = t(e)
			}
			line("    Events: %s", strings.Join(evts, ", "))
		} else {
			line("    Events: none")
		}
		if ch.MinAnomalySeverity != "" {
			line("    Minimum anomaly severity: %s", t(ch.MinAnomalySeverity))
		}
		for _, k := range sortedKeys(ch.Details) {
			line("    %s: %s", k, t(fmt.Sprint(ch.Details[k])))
		}
		if len(ch.Secrets) > 0 {
			line("    Secrets to re-enter:")
			for _, k := range sortedStringKeys(ch.Secrets) {
				line("      %s: %s", k, ch.Secrets[k])
			}
		}
	}
	line("")
	line("DEAD MAN'S SWITCH")
	if kit.DeadMansSwitch.Global == nil && len(kit.DeadMansSwitch.Jobs) == 0 {
		line("  None configured.")
	}
	if g := kit.DeadMansSwitch.Global; g != nil {
		line("  Global (%s, %s)", t(g.Mode), enabled(g.Enabled))
		line("    Interval: %s", t(orNone(g.Interval)))
		line("    Treat partial backups as unhealthy: %s", yesNo(g.TreatPartialUnhealthy))
		line("    Withhold unhealthy check-ins: %s", yesNo(g.WithholdUnhealthy))
		if g.PushURL != "" {
			line("    push_url: %s", g.PushURL)
		}
	}
	for _, j := range kit.DeadMansSwitch.Jobs {
		line("  Job %s (%s, %s)", t(j.JobName), t(j.Mode), enabled(j.Enabled))
		line("    Treat partial backups as healthy: %s", yesNo(j.PartialHealthy))
		if j.PushURL != "" {
			line("    push_url: %s", j.PushURL)
		}
	}
	line("")
	line("RECOVERY STEPS")
	for i, s := range kit.Steps {
		line("  %d. %s", i+1, s)
	}
	line("")
	line("Open recovery-guide.html in any browser for a printable version.")
	return b.String()
}

// noRestorePoint says why a Job has no latest Restore Point.
func noRestorePoint(j Job) string {
	if j.BackupsNotFound {
		return "none, because Vault did not find the backups the last time it looked"
	}
	return "none"
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// onDestination names the Destination a Restore Point is stored on, if known.
func onDestination(name string) string {
	if name == "" {
		return ""
	}
	return " on " + name
}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

func enabled(v bool) string {
	if v {
		return "enabled"
	}
	return "disabled"
}

func sortedKeys(m map[string]any) []string {
	return slices.Sorted(maps.Keys(m))
}

func sortedStringKeys(m map[string]string) []string {
	return slices.Sorted(maps.Keys(m))
}

var guideTemplate = template.Must(template.New("guide").Funcs(template.FuncMap{
	"rfc3339":        func(t time.Time) string { return t.Format(time.RFC3339) },
	"bytes":          func(n int64) string { return format.Bytes(float64(n)) },
	"yesNo":          yesNo,
	"enabled":        enabled,
	"orNone":         orNone,
	"noRestorePoint": noRestorePoint,
	"join":           strings.Join,
	"keys":           sortedKeys,
	"stringKeys":     sortedStringKeys,
	"inc":            func(i int) int { return i + 1 },
	"keyPath":        func() string { return ServerKeyPath },
	"json": func(v any) string {
		b, _ := json.MarshalIndent(v, "", "  ")
		return string(b)
	},
}).Parse(guideHTML))

const guideHTML = `<!DOCTYPE html>
<html lang="en-GB">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Vault Disaster Recovery Kit – {{.Server.Hostname}}</title>
<style>
  body { font: 11pt/1.45 system-ui, -apple-system, "Segoe UI", Roboto, sans-serif; color: #111; max-width: 52rem; margin: 2rem auto; padding: 0 1rem; }
  h1 { font-size: 1.6rem; margin-bottom: .25rem; }
  h2 { font-size: 1.2rem; border-bottom: 1px solid #999; padding-bottom: .2rem; margin-top: 2rem; }
  h3 { font-size: 1rem; margin: 1.2rem 0 .3rem; }
  table { border-collapse: collapse; width: 100%; margin: .4rem 0; }
  th, td { text-align: left; vertical-align: top; padding: .25rem .5rem; border: 1px solid #ccc; }
  th { background: #f2f2f2; width: 14rem; }
  code, pre { font: 10pt ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; }
  pre { background: #f6f6f6; border: 1px solid #ddd; padding: .5rem; white-space: pre-wrap; word-break: break-all; }
  .note { border: 2px solid #111; padding: .5rem .75rem; margin: 1rem 0; }
  section { break-inside: avoid; }
  @media print { body { margin: 0; max-width: none; } a { color: inherit; text-decoration: none; } h2 { break-after: avoid; } }
</style>
</head>
<body>
<h1>Vault Disaster Recovery Kit</h1>
<p>Server <strong>{{.Server.Hostname}}</strong>, exported {{rfc3339 .Server.ExportedAt}}. Print this page or save it as PDF from your browser.</p>
<p class="note"><strong>No secrets inside:</strong> this kit holds no storage passwords, S3 keys, API keys, notification secrets, push URLs or Backup Passphrases. Keep those in your password manager.{{if .Server.ServerKeyIncluded}} <strong>This kit does include vault.key: read SECURITY-WARNING.txt.</strong>{{end}}</p>

<section>
<h2>Server</h2>
<table>
<tr><th scope="row">Hostname</th><td>{{.Server.Hostname}}</td></tr>
<tr><th scope="row">Unraid version</th><td>{{.Server.UnraidVersion}}</td></tr>
<tr><th scope="row">Vault version</th><td>{{.Server.VaultVersion}}</td></tr>
<tr><th scope="row">Exported at</th><td>{{rfc3339 .Server.ExportedAt}}</td></tr>
<tr><th scope="row">vault.key fingerprint</th><td><code>{{orNone .Server.ServerKeyFingerprint}}</code></td></tr>
<tr><th scope="row">vault.key included</th><td>{{yesNo .Server.ServerKeyIncluded}}</td></tr>
<tr><th scope="row">Backup Passphrase configured</th><td>{{yesNo .Server.BackupPassphraseConfigured}}</td></tr>
<tr><th scope="row">vault.key location on Unraid</th><td><code>{{keyPath}}</code></td></tr>
</table>
</section>

<section>
<h2>Recovery steps</h2>
<ol>
{{range .Steps}}<li>{{.}}</li>
{{end}}</ol>
</section>

<h2>Destinations</h2>
{{if not .Destinations}}<p>No Destinations are configured.</p>{{end}}
{{range .Destinations}}<section>
<h3>{{.Name}} <small>({{.Type}})</small></h3>
<table>
{{$d := .Details}}{{range keys $d}}<tr><th scope="row">{{.}}</th><td><code>{{index $d .}}</code></td></tr>
{{end}}<tr><th scope="row">Deduplicated</th><td>{{yesNo .Deduplicated}}</td></tr>
<tr><th scope="row">Vault database backup</th><td>{{yesNo .DatabaseBackup}}</td></tr>
{{if .SecretsNeeded}}<tr><th scope="row">Secrets to have ready</th><td>{{range $i, $s := .SecretsNeeded}}{{if $i}}, {{end}}<code>{{$s}}</code>{{end}}</td></tr>{{end}}
</table>
<p>Read this Destination without a Vault server:</p>
<pre>{{.RecoverCommand}}</pre>
{{if .RecoverTemplate}}<p>Save as <code>{{.TemplateFile}}</code> (also in this ZIP) and replace each <code>&lt;ENTER_SECRET&gt;</code>:</p>
<pre>{{json .RecoverTemplate}}</pre>{{end}}
</section>
{{end}}

<h2>Jobs and Backup Items</h2>
{{if not .Jobs}}<p>No Jobs are configured.</p>{{end}}
{{range .Jobs}}<section>
<h3>{{.Name}}</h3>
<table>
<tr><th scope="row">Destination</th><td>{{orNone .Destination}}</td></tr>
<tr><th scope="row">Schedule</th><td><code>{{orNone .Schedule}}</code> ({{enabled .Enabled}})</td></tr>
<tr><th scope="row">Latest Restore Point</th><td>{{with .LatestRestorePoint}}{{rfc3339 .CreatedAt}}, {{bytes .SizeBytes}} ({{.BackupType}}){{with .Destination}} on {{.}}{{end}}{{else}}{{noRestorePoint .}}{{end}}</td></tr>
{{with .RestorePointDestinations}}<tr><th scope="row">Restore Points stored on</th><td>{{join . ", "}}</td></tr>{{end}}
<tr><th scope="row">Backup Items</th><td>{{if .Items}}<ul>{{range .Items}}<li>{{.Name}} ({{.Type}})</li>{{end}}</ul>{{else}}none{{end}}</td></tr>
</table>
</section>
{{end}}

<h2>Notification Channels</h2>
{{if not .NotificationChannels}}<p>No Notification Channels are configured.</p>{{end}}
{{range .NotificationChannels}}<section>
<h3>{{.Name}} <small>({{.Type}}, {{enabled .Enabled}})</small></h3>
<table>
<tr><th scope="row">Events</th><td>{{if .Events}}{{range $i, $e := .Events}}{{if $i}}, {{end}}<code>{{$e}}</code>{{end}}{{else}}none{{end}}</td></tr>
{{if .MinAnomalySeverity}}<tr><th scope="row">Minimum anomaly severity</th><td><code>{{.MinAnomalySeverity}}</code></td></tr>{{end}}
{{$d := .Details}}{{range keys $d}}<tr><th scope="row">{{.}}</th><td><code>{{index $d .}}</code></td></tr>
{{end}}{{$s := .Secrets}}{{if $s}}<tr><th scope="row">Secrets to re-enter</th><td>{{range $i, $k := stringKeys $s}}{{if $i}}, {{end}}<code>{{$k}}</code>: <code>{{index $s $k}}</code>{{end}}</td></tr>{{end}}
</table>
</section>
{{end}}

<h2>Dead Man's Switch</h2>
{{if and (not .DeadMansSwitch.Global) (not .DeadMansSwitch.Jobs)}}<p>No Dead Man's Switch is configured.</p>{{end}}
{{with .DeadMansSwitch.Global}}<section>
<h3>Global <small>({{.Mode}}, {{enabled .Enabled}})</small></h3>
<table>
<tr><th scope="row">Mode</th><td><code>{{.Mode}}</code></td></tr>
<tr><th scope="row">Interval</th><td><code>{{orNone .Interval}}</code></td></tr>
<tr><th scope="row">Treat partial backups as unhealthy</th><td>{{yesNo .TreatPartialUnhealthy}}</td></tr>
<tr><th scope="row">Withhold unhealthy check-ins</th><td>{{yesNo .WithholdUnhealthy}}</td></tr>
{{if .PushURL}}<tr><th scope="row">push_url</th><td><code>{{.PushURL}}</code></td></tr>{{end}}
</table>
</section>
{{end}}
{{range .DeadMansSwitch.Jobs}}<section>
<h3>Job: {{.JobName}} <small>({{.Mode}}, {{enabled .Enabled}})</small></h3>
<table>
<tr><th scope="row">Mode</th><td><code>{{.Mode}}</code></td></tr>
<tr><th scope="row">Treat partial backups as healthy</th><td>{{yesNo .PartialHealthy}}</td></tr>
{{if .PushURL}}<tr><th scope="row">push_url</th><td><code>{{.PushURL}}</code></td></tr>{{end}}
</table>
</section>
{{end}}
<p><small>Generated by Vault {{.Server.VaultVersion}}. Format version {{.FormatVersion}}. The same facts are in recovery-manifest.json and README.txt.</small></p>
</body>
</html>
`
