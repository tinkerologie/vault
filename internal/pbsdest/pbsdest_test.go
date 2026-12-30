package pbsdest_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/credentials"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
	"github.com/tinkerologie/vault/internal/pbsdest"
	"github.com/tinkerologie/vault/internal/storage"
)

// config is the stored config for srv, with changes on top.
func config(t *testing.T, srv *pbstest.Server, changes map[string]any) string {
	t.Helper()
	cfg := map[string]any{
		"host": srv.Host, "port": srv.Port, "datastore": srv.Datastore,
		"token_id": srv.TokenID, "token_secret": srv.TokenSecret, "fingerprint": srv.Fingerprint,
	}
	for k, v := range changes {
		cfg[k] = v
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func open(t *testing.T, config string) *pbsdest.Destination {
	t.Helper()
	d, err := pbsdest.Open(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestConnectionTestPasses(t *testing.T) {
	srv := pbstest.New(t)
	srv.AddNamespace("unraid/tower")
	for name, changes := range map[string]map[string]any{
		"root namespace":    nil,
		"nested namespace":  {"namespace": "unraid/tower"},
		"pasted with space": {"host": " " + srv.Host + " ", "datastore": srv.Datastore + "\n", "token_id": " " + srv.TokenID, "token_secret": srv.TokenSecret + "\n", "namespace": "/unraid/tower/ "},
	} {
		t.Run(name, func(t *testing.T) {
			if err := open(t, config(t, srv, changes)).TestConnection(); err != nil {
				t.Error(err)
			}
		})
	}
}

// Each cause has its own message, which names the remedy (#1118). None of them
// contains the token secret.
func TestConnectionTestNamesCauseAndRemedy(t *testing.T) {
	srv := pbstest.New(t)
	srv.AddToken("none@pbs!x", "s", pbstest.NoAccess)
	checkFailures(t, func(changes map[string]any) string { return config(t, srv, changes) }, srv.TokenSecret, srv.Fingerprint, "none@pbs!x", "s")
}

// The messages for a user with a password speak of the user, not of a token.
func TestPasswordLoginNamesCauseAndRemedy(t *testing.T) {
	srv := pbstest.New(t)
	srv.AddUser("vault@pbs", " right password ", pbstest.PowerUser, false)
	srv.AddUser("none@pbs", "right-password", pbstest.NoAccess, false)
	srv.AddUser("two@pbs", "right-password", pbstest.PowerUser, true)
	user := func(name, password string, more map[string]any) string {
		changes := map[string]any{"token_id": "", "token_secret": "", "username": name, "password": password}
		for k, v := range more {
			changes[k] = v
		}
		return config(t, srv, changes)
	}
	for name, more := range map[string]map[string]any{
		"fingerprint": nil,
		"CA":          {"fingerprint": "", "ca_cert": srv.CACert},
		"no check":    {"fingerprint": "", "insecure_skip_verify": true},
	} {
		d := open(t, user(" vault@pbs", " right password ", more))
		if err := d.TestConnection(); err != nil || d.SkipsVerify != (name == "no check") {
			t.Errorf("%s: %v, skips %v", name, err, d.SkipsVerify)
		}
	}
	for _, tc := range []struct {
		user, password string
		cause          error
		want           []string
	}{
		{"vault@pbs", "wrong", pbs.ErrLogin, []string{"user name with its realm", "the password"}},
		{"none@pbs", "right-password", pbs.ErrPermission, []string{"the user has no rights", "give the user the role"}},
		{"two@pbs", "right-password", pbs.ErrTwoFactor, []string{`"two@pbs" has two-factor authentication`, "Create an API token"}},
	} {
		err := open(t, user(tc.user, tc.password, nil)).TestConnection()
		if !errors.Is(err, tc.cause) {
			t.Errorf("%s: %v, want %v", tc.user, err, tc.cause)
			continue
		}
		for _, want := range tc.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%q does not contain %q", err, want)
			}
		}
		if strings.Contains(err.Error(), tc.password) && tc.password != "wrong" || strings.Contains(err.Error(), "token and its user") {
			t.Errorf("message %q", err)
		}
	}
}

// Saving drops the secret of the login that is not used, and refuses a mask that
// stands for nothing.
func TestCheckConfigKeepsOneLogin(t *testing.T) {
	srv := pbstest.New(t)
	for name, tc := range map[string]struct {
		changes map[string]any
		has, no string
		refused string
	}{
		"token":       {map[string]any{"password": "old"}, "token_secret", "password", ""},
		"password":    {map[string]any{"token_id": "", "username": "vault@pbs", "password": "new"}, "password", "token_secret", ""},
		"both":        {map[string]any{"username": "vault@pbs", "password": "new"}, "", "", "not both"},
		"mask":        {map[string]any{"token_id": "", "username": "vault@pbs", "password": credentials.RedactionMarker}, "", "", "none saved"},
		"two checks":  {map[string]any{"insecure_skip_verify": true}, "", "", "only one"},
		"private key": {map[string]any{"fingerprint": "", "ca_cert": "-----BEGIN " + "PRIVATE KEY-----\nAAAA\n-----END " + "PRIVATE KEY-----\n"}, "", "", "private key"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := pbsdest.CheckConfig(config(t, srv, tc.changes), "")
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Errorf("error = %v, want %q", err, tc.refused)
				}
				return
			}
			var fields map[string]any
			if err != nil || json.Unmarshal([]byte(got), &fields) != nil {
				t.Fatalf("%s, %v", got, err)
			}
			if _, left := fields[tc.no]; left || fields[tc.has] == nil {
				t.Errorf("config = %s, want %s and not %s", got, tc.has, tc.no)
			}
		})
	}
}

// PBS gives a backup group to the login that made it.
func TestOwnerChange(t *testing.T) {
	token, other, user, stranger := `{"token_id":"a@pbs!t"}`, `{"token_id":"a@pbs!u"}`, `{"username":" a@pbs"}`, `{"username":"a@pb"}`
	for _, tc := range []struct {
		from, to string
		moved    bool
	}{
		{token, token, false},
		{token, other, true},
		{token, user, false}, // a user may use what its tokens made
		{user, token, true},
		{token, stranger, true},
		{user, stranger, true},
		{"{}", token, false},
		{"broken", token, false},
	} {
		if _, _, moved := pbsdest.OwnerChange(tc.from, tc.to); moved != tc.moved {
			t.Errorf("%s to %s: %v", tc.from, tc.to, moved)
		}
	}
}

// The limit of the Destination applies to what a backup sends (#1130).
func TestBandwidthLimitOfTheDestination(t *testing.T) {
	srv := pbstest.New(t)
	d := open(t, config(t, srv, map[string]any{"bandwidth_limit_mbps": 8}))
	b, err := d.Client.StartBackup(t.Context(), pbs.Ref{Group: pbs.Group{ID: "limit"}, Time: 1000})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	noise := make([]byte, 1_700_000)
	_, _ = rand.Read(noise)
	start := time.Now()
	if err := b.AddBlob(t.Context(), "noise", noise); err != nil {
		t.Fatal(err)
	}
	// 1 MB/s, after a first second at full speed.
	if took := time.Since(start); took < 600*time.Millisecond {
		t.Errorf("1.7 MB at 8 Mbps took %s", took)
	}
}

func checkFailures(t *testing.T, config func(map[string]any) string, secret, fingerprint, noRightsToken, noRightsSecret string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	seen := map[string]string{}
	for name, tc := range map[string]struct {
		changes map[string]any
		cause   error
		want    []string
	}{
		"wrong token":       {map[string]any{"token_secret": "wrong-secret"}, pbs.ErrLogin, []string{"API token ID and the secret"}},
		"wrong fingerprint": {map[string]any{"fingerprint": strings.Repeat("ab", 32)}, pbs.ErrCertificate, []string{fingerprint, "does not match", "Show Fingerprint"}},
		"untrusted":         {map[string]any{"fingerprint": ""}, pbs.ErrCertificate, []string{fingerprint, "not trusted", "Show Fingerprint"}},
		"missing datastore": {map[string]any{"datastore": "zz-no-such-store"}, nil, []string{`"zz-no-such-store"`, "does not exist"}},
		"no rights":         {map[string]any{"token_id": noRightsToken, "token_secret": noRightsSecret}, pbs.ErrPermission, []string{"does not exist", "no rights", "DatastorePowerUser"}},
		"missing namespace": {map[string]any{"namespace": "zz/none"}, pbs.ErrNamespaceMissing, []string{`"zz/none"`, "Create it in Proxmox Backup Server"}},
		"no rights, nested": {map[string]any{"token_id": noRightsToken, "token_secret": noRightsSecret, "namespace": "a/b"}, pbs.ErrPermission, []string{`or its namespace "a/b"`, "DatastorePowerUser"}},
		"wrong CA":          {map[string]any{"fingerprint": "", "ca_cert": otherCA}, pbs.ErrCertificate, []string{fingerprint, "CA certificate of this Destination", "authority that signed it"}},
		"nothing listens":   {map[string]any{"host": "127.0.0.1", "port": closedPort}, nil, []string{"Could not connect", "host and port"}},
	} {
		t.Run(name, func(t *testing.T) {
			err := open(t, config(tc.changes)).TestConnection()
			if err == nil || tc.cause != nil && !errors.Is(err, tc.cause) {
				t.Fatalf("error = %v, want %v", err, tc.cause)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%q does not contain %q", err, want)
				}
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "wrong-secret") {
				t.Error("the message contains the secret")
			}
			if other, dup := seen[err.Error()]; dup {
				t.Errorf("same message as %s", other)
			}
			seen[err.Error()] = name
		})
	}
}

// A token with rights on every datastore learns that this one is missing.
func TestMissingDatastoreSaidByTheServer(t *testing.T) {
	srv := pbstest.New(t)
	srv.SetHook(func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "no such datastore 'store'")
		return true
	})
	err := open(t, config(t, srv, nil)).TestConnection()
	if !errors.Is(err, pbs.ErrDatastoreMissing) || strings.Contains(err.Error(), "DatastorePowerUser") {
		t.Errorf("error = %v, want only the missing datastore", err)
	}
}

// An answer that names no known cause is passed on.
func TestUnknownRefusalIsPassedOn(t *testing.T) {
	srv := pbstest.New(t)
	srv.SetHook(func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "datastore is in maintenance mode")
		return true
	})
	d := open(t, config(t, srv, nil))
	if err := d.TestConnection(); err == nil || !strings.Contains(err.Error(), "maintenance mode") {
		t.Errorf("error = %v", err)
	}
	if _, err := d.GetCapacity(t.Context()); err == nil || !strings.Contains(err.Error(), "maintenance mode") {
		t.Errorf("capacity error = %v", err)
	}
}

func TestCapacity(t *testing.T) {
	srv := pbstest.New(t)
	d := open(t, config(t, srv, nil))
	got, err := d.GetCapacity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got.TotalBytes != 1000 || got.UsedBytes != 400 || got.FreeBytes != 600 || got.Source != storage.CapacitySourcePBS || got.ProbedAt.IsZero() {
		t.Errorf("capacity = %+v", got)
	}

	// PBS hides the space from a token that is limited to a namespace.
	srv.SetHook(func(w http.ResponseWriter, _ *http.Request) bool {
		_, _ = io.WriteString(w, `{"data":{"total":0,"used":0,"avail":0}}`)
		return true
	})
	got, err = d.GetCapacity(t.Context())
	if err != nil || got.TotalBytes != 0 || got.UsedBytes != 0 || got.Source != storage.CapacitySourcePBS {
		t.Errorf("hidden capacity = %+v, %v", got, err)
	}
}

func TestOpenRefusesABadConfig(t *testing.T) {
	good := map[string]any{"host": "pbs.example", "datastore": "store", "token_id": "vault@pbs!unraid", "token_secret": "s3cret"}
	for name, tc := range map[string]struct {
		changes map[string]any
		want    string
	}{
		"host":        {map[string]any{"host": ""}, "host"},
		"URL as host": {map[string]any{"host": "https://pbs.example:8007"}, "host name or an IP address"},
		"port":        {map[string]any{"port": 70000}, "out of range"},
		"datastore":   {map[string]any{"datastore": "a/b"}, "datastore"},
		"token ID":    {map[string]any{"token_id": "vault@pbs"}, "user@realm!token"},
		"secret":      {map[string]any{"token_secret": " "}, "secret is required"},
		"fingerprint": {map[string]any{"fingerprint": "ab:cd"}, "SHA-256"},
		"namespace":   {map[string]any{"namespace": "a//b"}, "namespace"},
		"deep":        {map[string]any{"namespace": "1/2/3/4/5/6/7/8"}, "7 levels"},
		"retention":   {map[string]any{"retention_mode": "both"}, "retention_mode"},
		"wrong type":  {map[string]any{"token_secret": 12345}, "parse pbs config"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := map[string]any{}
			for k, v := range good {
				cfg[k] = v
			}
			for k, v := range tc.changes {
				cfg[k] = v
			}
			raw, _ := json.Marshal(cfg)
			_, err := pbsdest.Open(string(raw))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
			if err != nil && (strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "12345")) {
				t.Error("the message contains the secret")
			}
		})
	}
}

// A secret that this server's vault.key cannot open is never sent, but does
// not stop an edit of the other fields.
func TestLockedSecret(t *testing.T) {
	sealed, err := credentials.Seal([]byte("0123456789abcdef0123456789abcdef"),
		`{"host":"pbs.example","datastore":"store","token_id":"vault@pbs!unraid","token_secret":"s"}`)
	if err != nil || !credentials.IsLocked(sealed) {
		t.Fatalf("premise: %s, %v", sealed, err)
	}
	if _, err := pbsdest.Open(sealed); !errors.Is(err, credentials.ErrLocked) {
		t.Errorf("Open = %v, want ErrLocked", err)
	}
	if _, err := pbsdest.CheckConfig(sealed, ""); err != nil {
		t.Errorf("CheckConfig = %v", err)
	}
	if _, err := pbsdest.CheckConfig(strings.Replace(sealed, "pbs.example", "a b", 1), ""); err == nil {
		t.Error("CheckConfig accepted a bad host")
	}
}

// TestLive runs the same checks against a real server. See
// docs/agents/pbs-testing.md for the variables.
func TestLive(t *testing.T) {
	live := liveServer(t)
	env := func(name string) string { return os.Getenv("VAULT_PBS_TEST_" + name) }
	good := open(t, config(t, live, nil))
	if err := good.TestConnection(); err != nil {
		t.Fatal(err)
	}
	space, err := good.GetCapacity(t.Context())
	if err != nil || space.TotalBytes <= 0 || space.UsedBytes < 0 || space.FreeBytes <= 0 {
		t.Errorf("capacity = %+v, %v", space, err)
	}
	checkFailures(t, func(changes map[string]any) string { return config(t, live, changes) },
		live.TokenSecret, live.Fingerprint, env("NONE_TOKEN"), env("NONE_SECRET"))
}

// otherCA is an authority that signed no server certificate.
var otherCA = func() string {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	raw, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, public, private)
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw}))
}()

func liveServer(t *testing.T) *pbstest.Server {
	t.Helper()
	addr := os.Getenv("VAULT_PBS_TEST_ADDR")
	if addr == "" {
		t.Skip("VAULT_PBS_TEST_ADDR is not set")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	number, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	env := func(name string) string { return os.Getenv("VAULT_PBS_TEST_" + name) }
	return &pbstest.Server{
		Host: host, Port: number, Datastore: env("DATASTORE"), Fingerprint: env("FINGERPRINT"), TokenID: env("TOKEN"), TokenSecret: env("SECRET"),
	}
}

func TestRetentionMode(t *testing.T) {
	for config, want := range map[string]bool{
		`{"retention_mode":"vault"}`: true, `{"retention_mode":"pbs"}`: false, `{}`: false, ``: false, `broken`: false,
	} {
		if got := pbsdest.VaultManaged(config); got != want {
			t.Errorf("VaultManaged(%q) = %v", config, got)
		}
	}
}

func TestSameStore(t *testing.T) {
	const here = `{"host":"PBS.example","datastore":"store","fingerprint":"AB:CD"}`
	for other, want := range map[string]bool{ // whether it is certain
		`{"host":"pbs.example","port":8007,"datastore":"store"}`:           true,
		`{"host":"192.0.2.1","datastore":"store","fingerprint":"abcd"}`:    true, // the same certificate
		`{"host":"192.0.2.1","datastore":"store"}`:                         false,
		`{"host":"pbs.example","port":9007,"datastore":"store"}`:           false,
		`{"host":"pbs.example","datastore":"other","fingerprint":"AB:CD"}`: false,
		`broken`: false,
	} {
		if got := pbsdest.SameStore(here, other); got != want {
			t.Errorf("SameStore with %s = %v", other, got)
		}
		// Before a deletion, only another datastore name is a clear no.
		if got, want := pbsdest.CanBeSameStore(here, other), !strings.Contains(other, `"other"`); got != want {
			t.Errorf("CanBeSameStore with %s = %v", other, got)
		}
	}
}

func TestSameGroups(t *testing.T) {
	const here = `{"host":"pbs.example","datastore":"store","namespace":"unraid"}`
	for other, want := range map[string]bool{
		`{"host":"pbs.example","datastore":"store","namespace":" /unraid/ "}`:   true,
		`{"host":"pbs.example","datastore":"store","namespace":"unraid/other"}`: false,
		`{"host":"pbs.example","datastore":"other","namespace":"unraid"}`:       false,
		`broken`: false,
	} {
		if got := pbsdest.SameGroups(here, other); got != want {
			t.Errorf("SameGroups with %s = %v", other, got)
		}
	}
}
