// Package pbsdest turns the stored config of a PBS Destination into a client
// for its server. The Runner, the REST and MCP handlers and the health check
// all go through Open, so a new connection field is added here only (ADR 0023).
package pbsdest

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/storage"
)

// Type is the Destination type.
const Type = "pbs"

// testTimeout bounds a connection test. It is shorter than the time limit of
// the health check, so that a server that does not answer gets a clear message.
// PBS waits 3 seconds before it refuses a wrong login.
const testTimeout = 20 * time.Second

// PBSConfig is the stored config of a PBS Destination. internal/credentials
// says which fields are secret and which ones name the server.
type PBSConfig struct {
	Host      string `json:"host"`
	Port      int    `json:"port"`
	Datastore string `json:"datastore"`
	Namespace string `json:"namespace"`
	// The login is a token or a user with a password.
	TokenID     string `json:"token_id"`
	TokenSecret string `json:"token_secret"`
	Username    string `json:"username"`
	Password    string `json:"password"`
	// At most one of these replaces the trusted authorities of the system.
	Fingerprint        string `json:"fingerprint"`
	CACert             string `json:"ca_cert"`
	InsecureSkipVerify bool   `json:"insecure_skip_verify"`

	BandwidthLimitMbps int `json:"bandwidth_limit_mbps"`
	// RetentionMode says who deletes old snapshots. Empty is RetentionByPBS.
	RetentionMode string `json:"retention_mode"`
	// See keyfile.go.
	EncryptionKey            string `json:"encryption_key"`
	EncryptionKeyPassphrase  string `json:"encryption_key_passphrase"`
	EncryptionKeyFingerprint string `json:"encryption_key_fingerprint"`
}

// The values of PBSConfig.RetentionMode.
const (
	RetentionByPBS   = "pbs"   // prune jobs on the server; Vault never deletes by policy
	RetentionByVault = "vault" // Vault applies the Retention Policy of each Job
)

// VaultManaged reports whether Vault applies Retention Policies on the
// Destination with this config. A config that cannot be read gives false,
// because true deletes backups.
func VaultManaged(config string) bool {
	var cfg PBSConfig
	return json.Unmarshal([]byte(config), &cfg) == nil && cfg.RetentionMode == RetentionByVault
}

// SameStore reports whether two configs name the same datastore, as far as they
// can show it: with the same address, or with the same certificate, because a
// server can have two names. When false must be certain, use CanBeSameStore.
func SameStore(a, b string) bool {
	var x, y PBSConfig
	if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		return false
	}
	pin := func(c PBSConfig) string {
		return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(c.Fingerprint), ":", ""))
	}
	return strings.TrimSpace(x.Datastore) == strings.TrimSpace(y.Datastore) &&
		(x.addr() == y.addr() || pin(x) != "" && pin(x) == pin(y))
}

// CanBeSameStore reports whether two configs can name the same datastore. Two
// hosts can be one server, and a fingerprint can be an old one, so only the name
// of the datastore rules it out. Ask it before a snapshot is deleted.
func CanBeSameStore(a, b string) bool {
	var x, y PBSConfig
	if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		return true
	}
	return strings.TrimSpace(x.Datastore) == strings.TrimSpace(y.Datastore)
}

// SameGroups reports whether the backups of one Job would go to the same Backup
// Group in both configs. PBS lets only one session at a time write to a group.
func SameGroups(a, b string) bool {
	var x, y PBSConfig
	return SameStore(a, b) && json.Unmarshal([]byte(a), &x) == nil && json.Unmarshal([]byte(b), &y) == nil && x.namespace() == y.namespace()
}

func (c PBSConfig) namespace() string { return strings.Trim(strings.TrimSpace(c.Namespace), "/") }

func (c PBSConfig) addr() string {
	return fmt.Sprintf("%s:%d", strings.ToLower(strings.TrimSpace(c.Host)), cmp.Or(c.Port, pbs.DefaultPort))
}

// Destination is an open PBS Destination. Opening it does not connect.
type Destination struct {
	Client *pbs.Client
	// Namespace is the PBS namespace that holds the backups. Empty is the root.
	Namespace string

	// SkipsVerify is true when the operator turned the certificate check off.
	SkipsVerify bool

	datastore, addr, user string // for messages; user is empty with a token
}

// Open checks a stored config and returns its Destination. The caller closes it.
func Open(config string) (*Destination, error) {
	// A sealed value must never be sent to a server as if it were the secret.
	if credentials.IsLocked(config) {
		return nil, fmt.Errorf("storage destination: %w", credentials.ErrLocked)
	}
	var cfg PBSConfig
	if err := json.Unmarshal([]byte(config), &cfg); err != nil {
		return nil, fmt.Errorf("parse pbs config: %w", err)
	}
	return openConfig(cfg)
}

func openConfig(cfg PBSConfig) (*Destination, error) {
	if !slices.Contains([]string{"", RetentionByPBS, RetentionByVault}, cfg.RetentionMode) {
		return nil, fmt.Errorf("retention_mode must be %q or %q", RetentionByPBS, RetentionByVault)
	}
	host := strings.TrimSpace(cfg.Host)
	for _, secret := range []string{cfg.TokenSecret, cfg.Password} {
		// The mask of a secret that Vault does not have.
		if secret == credentials.RedactionMarker {
			return nil, errors.New("enter the password or the API token secret: Vault has none saved for this login")
		}
	}
	d := &Destination{
		SkipsVerify: cfg.InsecureSkipVerify,
		user:        strings.TrimSpace(cfg.Username),
		Namespace:   cfg.namespace(),
		datastore:   strings.TrimSpace(cfg.Datastore),
		addr:        cfg.addr(),
	}
	if err := pbs.CheckNamespaceName(d.Namespace); err != nil {
		return nil, err
	}
	var err error
	d.Client, err = pbs.New(pbs.Config{
		Host:        host,
		Port:        cfg.Port,
		Datastore:   d.datastore,
		TokenID:     strings.TrimSpace(cfg.TokenID),
		TokenSecret: strings.TrimSpace(cfg.TokenSecret),
		Username:    d.user,
		Password:    cfg.Password, // a space can be part of it
		Fingerprint: cfg.Fingerprint,
		CACert:      strings.TrimSpace(cfg.CACert),
		SkipVerify:  cfg.InsecureSkipVerify,
		Limiter:     storage.NewThrottle(cfg.BandwidthLimitMbps),

		Keyfile:       cfg.EncryptionKey,
		KeyPassphrase: cfg.EncryptionKeyPassphrase,
	})
	if err != nil {
		return nil, d.Explain(err)
	}
	return d, nil
}

// Location names the server and the datastore.
func (d *Destination) Location() string { return d.addr + "/" + d.datastore }

// Close drops idle connections.
func (d *Destination) Close() error {
	d.Client.Close()
	return nil
}

// TestConnection checks the keyfile, the certificate, the login, the datastore
// and the namespace. It writes nothing. Its error names the cause and the remedy.
func (d *Destination) TestConnection() error {
	if _, err := d.Client.KeyFingerprint(); err != nil {
		return d.explain(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if _, err := d.Client.Status(ctx); err != nil {
		return d.explain(err)
	}
	return d.explain(d.Client.CheckNamespace(ctx, d.Namespace))
}

// GetCapacity reports the space of the datastore. All sizes are zero when PBS
// does not show them, which it does to a token that is limited to a namespace.
func (d *Destination) GetCapacity(ctx context.Context) (storage.Capacity, error) {
	s, err := d.Client.Status(ctx)
	if err != nil {
		return storage.Capacity{}, d.explain(err)
	}
	size := func(n uint64) int64 { return int64(min(n, math.MaxInt64)) } // #nosec G115 -- bounded by min
	return storage.Capacity{
		TotalBytes: size(s.Total), UsedBytes: size(s.Used), FreeBytes: size(s.Avail),
		ProbedAt: time.Now().UTC(), Source: storage.CapacitySourcePBS,
	}, nil
}

// connectionError is a cause in the words of the operator. Its text is safe to
// show: it has no secret.
type connectionError struct {
	text  string
	cause error
}

func (e *connectionError) Error() string { return e.text }
func (e *connectionError) Unwrap() error { return e.cause }

// Explain is explain for a backup or a restore, where an error can also come from
// the files themselves. What it has no text for, it returns as it is.
func (d *Destination) Explain(err error) error {
	if _, cert := errors.AsType[*pbs.CertificateError](err); cert || d.known(err) {
		return d.explain(err)
	}
	return err
}

// explain adds the remedy to an error of the client. It returns nil for nil.
func (d *Destination) explain(err error) error {
	say := func(format string, args ...any) error {
		return &connectionError{text: fmt.Sprintf(format, args...), cause: err}
	}
	if cert, ok := errors.AsType[*pbs.CertificateError](err); ok {
		problem := "The certificate of the server is not trusted, and no fingerprint is set."
		switch {
		case cert.Pinned:
			problem = "The certificate of the server does not match the fingerprint of this Destination."
		case cert.CustomCA:
			problem = fmt.Sprintf("The CA certificate of this Destination does not confirm the certificate of the server (%s). Enter the certificate of the authority that signed it, or use the fingerprint instead.", cert.Reason)
		}
		return say("%s The server presented %s. Enter this fingerprint only if Proxmox Backup Server shows the same one under Dashboard, Show Fingerprint.",
			problem, cert.Presented)
	}
	if _, answered := errors.AsType[*pbs.ServerError](err); err == nil || answered && !d.known(err) {
		return err
	}
	switch {
	case errors.Is(err, pbs.ErrTwoFactor):
		return say("The user %q has two-factor authentication, so Vault cannot log in with its password. Create an API token for this user in Proxmox Backup Server, and use the token in the Destination. A token needs no second factor.", d.user)
	case errors.Is(err, pbs.ErrLogin) && d.user != "":
		return say("Proxmox Backup Server refused the login. Check the user name with its realm, such as vault@pbs, and the password, and that the user is enabled and has not expired.")
	case errors.Is(err, pbs.ErrLogin):
		return say("Proxmox Backup Server refused the login. Check the API token ID and the secret, and that the token is enabled and has not expired.")
	case errors.Is(err, pbs.ErrDatastoreMissing):
		return say("The datastore %q does not exist on this server. Check the name. Upper and lower case are different.", d.datastore)
	case errors.Is(err, pbs.ErrNamespaceMissing):
		return say("The namespace %q does not exist in the datastore %q. Create it in Proxmox Backup Server, or correct the name. Vault does not create namespaces.", d.Namespace, d.datastore)
	case errors.Is(err, pbs.ErrPermission):
		return say("Proxmox Backup Server denied access to the %s. Either it does not exist, or the %s has no rights on it. Check the name, and give the %s the role DatastorePowerUser there.",
			d.place(), d.login("API token"), d.login("token and its user"))
	case errors.Is(err, pbs.ErrOwner):
		return say("The Backup Group belongs to another login of Proxmox Backup Server, so this %s cannot use it. Change the owner of the group to this %s in Proxmox Backup Server (Datastore, Content, Change Owner), or enter the login that made the earlier backups in the Destination.",
			d.login("API token"), d.login("token"))
	case errors.Is(err, pbs.ErrProtected):
		return say("The snapshot is protected in Proxmox Backup Server, so it stays. To delete it, remove its protection there first (Datastore, Content).")
	case d.keyProblem(err) != "":
		return say("%s", d.keyProblem(err))
	case errors.Is(err, pbs.ErrSnapshotMissing):
		return say("The snapshot no longer exists on Proxmox Backup Server. It was pruned or deleted there, or the Destination now names another server, datastore or namespace.")
	default:
		return say("Could not connect to %s. Check the host and port, and that Proxmox Backup Server is running: %v", d.addr, err)
	}
}

// known reports whether explain has a text for the refusal err.
func (d *Destination) known(err error) bool {
	for _, cause := range []error{pbs.ErrLogin, pbs.ErrTwoFactor, pbs.ErrDatastoreMissing, pbs.ErrNamespaceMissing, pbs.ErrPermission, pbs.ErrOwner, pbs.ErrProtected, pbs.ErrSnapshotMissing} {
		if errors.Is(err, cause) {
			return true
		}
	}
	return d.keyProblem(err) != ""
}

func (d *Destination) place() string {
	if d.Namespace == "" {
		return fmt.Sprintf("datastore %q", d.datastore)
	}
	return fmt.Sprintf("datastore %q or its namespace %q", d.datastore, d.Namespace)
}

// login is what logs in: a user, or else what token says.
func (d *Destination) login(token string) string {
	if d.user != "" {
		return "user"
	}
	return token
}

// OwnerChange compares the logins of two stored configs. moved is true when to
// cannot use the backup groups that from made: PBS gives each group to the login
// that made it. A user can use the groups of its own tokens, but not the other
// way round.
func OwnerChange(before, after string) (from, to string, moved bool) {
	from, to = loginName(before), loginName(after)
	ownToken := !strings.Contains(to, "!") && strings.HasPrefix(from, to+"!")
	return from, to, from != "" && to != "" && from != to && !ownToken
}

func loginName(config string) string {
	var cfg PBSConfig
	if json.Unmarshal([]byte(config), &cfg) != nil {
		return ""
	}
	return cmp.Or(strings.TrimSpace(cfg.Username), strings.TrimSpace(cfg.TokenID))
}
