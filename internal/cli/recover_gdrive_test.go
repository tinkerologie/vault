package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/storage"
)

type googleAnswers struct {
	t       *testing.T
	answers []string
}

func (g *googleAnswers) RoundTrip(*http.Request) (*http.Response, error) {
	if len(g.answers) == 0 {
		g.t.Fatal("unexpected request to Google")
	}
	body := g.answers[0]
	g.answers = g.answers[1:]
	if body == "down" {
		return nil, io.ErrUnexpectedEOF
	}
	code := 200
	if strings.Contains(body, `"error"`) {
		code = 400
	}
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestRecoverSignsInToGDrive(t *testing.T) {
	var waits []int
	oldInterval := recoverGDriveInterval
	recoverGDriveInterval = func(s int) time.Duration { waits = append(waits, s); return 0 }
	t.Cleanup(func() { recoverGDriveClient, recoverGDriveInterval = nil, oldInterval })

	const (
		start     = `{"device_code":"d","user_code":"ABCD","verification_url":"https://www.google.com/device","expires_in":60,"interval":5}`
		config    = `{"client_id":"i","client_secret":"s","base_path":"Vault"}`
		connected = `{"refresh_token":"r","scope":"https://www.googleapis.com/auth/drive.file"}`
	)
	signIn := func(config string, answers ...string) (string, error) {
		g := &googleAnswers{t: t, answers: answers}
		recoverGDriveClient = &http.Client{Transport: g}
		out, err := signInToGDrive(config)
		if len(g.answers) != 0 {
			t.Errorf("%d answers were not used", len(g.answers))
		}
		return out, err
	}

	out, err := signIn(config, start, `down`, `{"error":"authorization_pending"}`, `{"error":"slow_down"}`, connected)
	var cfg storage.GDriveConfig
	if err != nil || json.Unmarshal([]byte(out), &cfg) != nil || cfg.RefreshToken != "r" || cfg.ClientSecret != "s" || cfg.BasePath != "Vault" {
		t.Fatalf("sign-in = %s, %v", out, err)
	}
	if len(waits) != 4 || waits[3] != 10 {
		t.Errorf("waits = %v", waits)
	}
	if out, err := signIn(`{"refresh_token":"r"}`); err != nil || out != `{"refresh_token":"r"}` {
		t.Errorf("a config with a token = %s, %v", out, err)
	}
	for want, answers := range map[string][]string{
		"denied":          {start, `{"error":"access_denied"}`},
		"expired":         {start, `{"error":"expired_token"}`},
		"has expired":     {strings.Replace(start, "60", "0", 1)},
		"does not accept": {start, `{"error":"invalid_client"}`},
		"rate_limit":      {`{"error":"rate_limit"}`},
	} {
		if _, err := signIn(config, answers...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
	if _, err := signIn(`[]`); err == nil {
		t.Error("a config that is no object was accepted")
	}

	// The command itself signs in before it opens the storage.
	file := filepath.Join(t.TempDir(), "drive.json")
	if err := os.WriteFile(file, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	recoverGDriveClient = &http.Client{Transport: &googleAnswers{t: t, answers: []string{start, `{"error":"access_denied"}`}}}
	if _, _, err := runRecover(t, "list", "--type", "gdrive", "--config-file", file); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Errorf("recover list = %v", err)
	}
}
