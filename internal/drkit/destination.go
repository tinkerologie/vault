package drkit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/destsupport"
	"github.com/tinkerologie/vault/internal/storage"
)

// SecretPlaceholder stands in for every secret in a recover template.
const SecretPlaceholder = "<ENTER_SECRET>"

// sealedPrefix marks a value sealed with vault.key (see internal/credentials).
const sealedPrefix = "vault-sealed:"

// Destination holds a Destination's non-secret connection details and how to
// read it with `vault recover`.
type Destination struct {
	Name           string         `json:"name"`
	Type           string         `json:"type"`
	Deduplicated   bool           `json:"deduplicated"`
	DatabaseBackup bool           `json:"database_backup"`
	Details        map[string]any `json:"details"`
	// SecretsNeeded names the secret fields this Destination uses, so the
	// operator knows what to have ready. Their values are never exported.
	SecretsNeeded []string `json:"secrets_needed"`
	// RecoverTemplate is a `vault recover --config-file` body with secrets
	// replaced by SecretPlaceholder. Nil for backends the CLI cannot connect
	// to directly (NFS: mount it and use --path).
	RecoverTemplate map[string]any `json:"recover_template,omitempty"`
	TemplateFile    string         `json:"template_file,omitempty"`
	RecoverCommand  string         `json:"recover_command"`
}

// publicFields lists, per backend, the settings fields that are safe to
// export. Anything not listed (including fields added to an adapter later)
// stays out of the kit.
var publicFields = map[string][]string{
	"local":  {"path"},
	"s3":     {"bucket", "region", "endpoint", "base_path", "force_path_style"},
	"sftp":   {"host", "port", "user", "base_path", "path", "host_key", "known_hosts_file"},
	"smb":    {"host", "port", "user", "share", "base_path", "path"},
	"nfs":    {"host", "export", "base_path", "version", "options"},
	"webdav": {"url", "username", "base_path", "insecure_skip_verify"},
	"gdrive": {"client_id", "base_path"},
	"pbs":    {"host", "port", "datastore", "namespace", "token_id", "username", "fingerprint", "ca_cert", "insecure_skip_verify", "encryption_key_fingerprint"},
}

// secretFields lists, per backend, the secret fields the recover CLI reads.
// alwaysSecret ones go in every template; the rest only when the Destination
// has a value for them.
var secretFields = map[string][]string{
	"s3":     {"access_key", "secret_key"},
	"sftp":   {"password", "key_file"},
	"smb":    {"password"},
	"webdav": {"password"},
	"gdrive": {"client_secret"},
	"pbs":    {"token_secret", "password", "encryption_key", "encryption_key_passphrase"},
}

// ignoredFields lists, per backend, adapter config fields that are deliberately
// omitted from the kit because they are neither secret nor needed for read-only
// recovery (for example, upload timeouts, bandwidth caps, and multipart/chunk
// sizing). The "*" key covers universal fields parsed for every backend in
// internal/storage/factory.go.
//
//nolint:unused // Read by TestStorageAdapterFieldsClassified to guard against unclassified adapter fields.
var ignoredFields = map[string][]string{
	"*":      {"bandwidth_limit_mbps"},
	"s3":     {"upload_timeout_minutes", "part_size_mb"},
	"webdav": {"timeout_seconds", "stall_timeout_seconds", "chunk_size_mb"},
	// A secret nobody can write down: vault recover signs in to Google instead.
	"gdrive": {"refresh_token"},
	"pbs":    {"bandwidth_limit_mbps", "retention_mode"},
}

var alwaysSecret = map[string]bool{"s3/access_key": true, "s3/secret_key": true}

// urlFields hold URLs: only scheme, host and path are kept, so a login or a
// token in the query string never leaves the server.
var urlFields = map[string]bool{"endpoint": true, "url": true}

func describeDestination(d db.StorageDestination, passphrase bool) Destination {
	typ := strings.ToLower(d.Type)
	cfg := parseConfig(d.Config)
	out := Destination{
		Name: d.Name, Type: typ, Deduplicated: d.DedupEnabled, DatabaseBackup: d.BackupDatabaseEnabled && d.Supports(destsupport.DatabaseBackup),
		Details: map[string]any{}, SecretsNeeded: []string{},
	}
	// A URL with a login in it is sealed whole at rest. Opened, its login is
	// stripped below; still sealed (the config is locked), it is asked for.
	var lockedURLs []string
	var urlLogin *url.Userinfo
	for _, field := range publicFields[typ] {
		v, ok := lookup(cfg, field)
		if !ok {
			continue
		}
		if s, isStr := v.(string); isStr && urlFields[field] {
			if strings.HasPrefix(s, sealedPrefix) {
				lockedURLs = append(lockedURLs, field)
				continue
			}
			if typ == "s3" && field == "endpoint" {
				normalized, err := storage.NormalizeS3Endpoint(s)
				if err != nil {
					continue
				}
				v = normalized
				s = normalized
			}
			if u, err := url.Parse(s); err == nil && u.User != nil {
				urlLogin = u.User
			}
		}
		if clean, keep := publicValue(field, v); keep {
			out.Details[field] = clean
		}
	}
	// The WebDAV adapter takes the user name and password from the URL when
	// the fields are empty; the kit keeps the name and asks for the password.
	urlPassword := false
	if typ == "webdav" && urlLogin != nil {
		if _, set := out.Details["username"]; !set && urlLogin.Username() != "" {
			out.Details["username"] = urlLogin.Username()
		}
		_, urlPassword = urlLogin.Password()
	}
	for _, field := range secretFields[typ] {
		v, _ := lookup(cfg, field)
		if s, _ := v.(string); s != "" || alwaysSecret[typ+"/"+field] || (field == "password" && urlPassword) {
			out.SecretsNeeded = append(out.SecretsNeeded, field)
		}
	}
	out.SecretsNeeded = append(out.SecretsNeeded, lockedURLs...)
	if typ == "sftp" && len(out.SecretsNeeded) == 0 {
		out.SecretsNeeded = append(out.SecretsNeeded, "password")
	}

	flags := ""
	if d.DedupEnabled {
		flags += " --key vault.key"
	}
	if passphrase {
		flags += " --passphrase-file passphrase.txt"
	}
	if err := d.Check(destsupport.Recover); err != nil {
		out.RecoverCommand = err.Error() + "."
		return out
	}
	switch typ {
	case "local":
		out.RecoverCommand = "vault recover list --path " + quote(stringDetail(out.Details, "path")) + flags
	case "nfs":
		out.RecoverCommand = "mount -t nfs " + quote(stringDetail(out.Details, "host")+":"+stringDetail(out.Details, "export")) + " /mnt/vault-recovery && " +
			"vault recover list --path " + quote(joinPath("/mnt/vault-recovery", stringDetail(out.Details, "base_path"))) + flags
	case "s3", "sftp", "smb", "webdav", "gdrive":
		tmpl := map[string]any{}
		for k, v := range out.Details {
			tmpl[k] = v
		}
		for _, field := range out.SecretsNeeded {
			tmpl[field] = SecretPlaceholder
		}
		out.RecoverTemplate = tmpl
		out.TemplateFile = fmt.Sprintf("templates/destination-%d-%s.json", d.ID, typ)
		out.RecoverCommand = "vault recover list --type " + typ + " --config-file " + quote(out.TemplateFile[len("templates/"):]) + flags
	}
	return out
}

// parseConfig decodes a Destination's settings. Malformed settings export
// nothing rather than failing the whole kit.
func parseConfig(config string) map[string]any {
	dec := json.NewDecoder(bytes.NewReader([]byte(config)))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return map[string]any{}
	}
	return m
}

// lookup matches a field name the way the adapters' JSON decoding does,
// ignoring case.
func lookup(m map[string]any, field string) (any, bool) {
	if v, ok := m[field]; ok {
		return v, true
	}
	for k, v := range m {
		if strings.EqualFold(k, field) {
			return v, true
		}
	}
	return nil, false
}

func publicValue(field string, v any) (any, bool) {
	switch val := v.(type) {
	case bool:
		return val, true
	case json.Number:
		if n, err := val.Int64(); err == nil {
			return n, true
		}
		return nil, false
	case string:
		if strings.HasPrefix(val, sealedPrefix) {
			return nil, false
		}
		switch {
		case urlFields[field]:
			val = cleanURL(val)
		case field == "options":
			val = cleanMountOptions(val)
		case strings.Contains(val, "://"):
			val = cleanURL(val)
		}
		return val, val != ""
	default:
		// Objects and arrays are not part of any backend's public settings.
		return nil, false
	}
}

// cleanURL keeps scheme, host and path. A value that does not parse as an
// absolute URL is dropped.
func cleanURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}

// cleanMountOptions drops any mount option that could carry a credential.
func cleanMountOptions(s string) string {
	var kept []string
	for _, opt := range strings.Split(s, ",") {
		opt = strings.TrimSpace(opt)
		name := strings.ToLower(strings.SplitN(opt, "=", 2)[0])
		if opt == "" || strings.ContainsAny(opt, "@") {
			continue
		}
		risky := false
		for _, word := range []string{"pass", "cred", "secret", "token", "key", "auth"} {
			if strings.Contains(name, word) {
				risky = true
				break
			}
		}
		if !risky {
			kept = append(kept, opt)
		}
	}
	return strings.Join(kept, ",")
}

func stringDetail(m map[string]any, field string) string {
	s, _ := m[field].(string)
	return s
}

func joinPath(base, rel string) string {
	rel = strings.Trim(rel, "/")
	if rel == "" {
		return base
	}
	return base + "/" + rel
}

// quote double-quotes a shell argument, escaping what a POSIX shell would
// expand inside double quotes.
func quote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`")
	return `"` + r.Replace(s) + `"`
}
