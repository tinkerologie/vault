package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/tinkerologie/vault/internal/storage"
)

// Variables only so that a test can stand in for Google.
var (
	recoverGDriveClient   *http.Client
	recoverGDriveInterval = func(seconds int) time.Duration { return time.Duration(seconds) * time.Second }
)

// signInToGDrive completes Google Drive settings that have no refresh token,
// such as the template of a Disaster Recovery Kit: it shows a code to enter at
// Google and waits. The token is not saved.
func signInToGDrive(config string) (string, error) {
	var cfg storage.GDriveConfig
	if err := json.Unmarshal([]byte(config), &cfg); err != nil {
		return "", fmt.Errorf("read --config-file: %w", err)
	}
	if cfg.RefreshToken != "" {
		return config, nil
	}
	ctx := context.Background()
	auth, err := storage.StartGDriveAuth(ctx, recoverGDriveClient, cfg)
	if err != nil {
		return "", err
	}
	// On stderr, so the JSON on stdout keeps its shape.
	fmt.Fprintf(os.Stderr, "To give Vault access to Google Drive, open %s on any device and enter the code %s\nWaiting...\n", auth.VerificationURL, auth.UserCode)
	interval := auth.Interval
	deadline := time.Now().Add(time.Duration(auth.ExpiresIn) * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(recoverGDriveInterval(interval))
		state, token, err := storage.PollGDriveAuth(ctx, recoverGDriveClient, cfg, auth.DeviceCode)
		if storage.IsTransient(err) {
			continue // one lost request does not end the sign-in
		}
		if err != nil {
			return "", err
		}
		switch state {
		case storage.GDriveAuthConnected:
			cfg.RefreshToken = token
			out, err := json.Marshal(cfg) // #nosec G117 -- kept in memory for this command only
			return string(out), err
		case storage.GDriveAuthSlowDown:
			interval += 5
		case storage.GDriveAuthDenied:
			return "", errors.New("access to Google Drive was denied")
		case storage.GDriveAuthExpired:
			return "", errors.New("the code has expired; run the command again")
		}
	}
	return "", errors.New("the code has expired; run the command again")
}
