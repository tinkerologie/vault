package notify

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

type Importance string

const (
	ImportanceNormal  Importance = "normal"
	ImportanceWarning Importance = "warning"
	ImportanceAlert   Importance = "alert"
)

const notifyScriptPath = "/usr/local/emhttp/webGui/scripts/notify"

// notifyExecTimeout bounds how long we wait for the Unraid notify helper
// process to complete. Without a timeout, a wedged helper would block the
// caller (the backup runner) indefinitely, keeping the dashboard stuck in
// "Backup in Progress" and preventing all future jobs from starting (issue #112).
const notifyExecTimeout = 30 * time.Second

// runNotifyCommand executes the notify helper at path with args, bounded by
// ctx. Extracted so tests can exercise the timeout path without a real Unraid
// host.
//
// aikido-ignore-next-line AIK_go_G204 -- argv-style invocation of a constant binary path; no shell.
func runNotifyCommand(ctx context.Context, path string, args []string) error {
	// #nosec G204 //nolint:gosec // path is a compile-time constant (notifyScriptPath); args are argv entries
	cmd := exec.CommandContext(ctx, path, args...)
	return cmd.Run()
}

type unraidSender struct {
	goos string
	stat func(string) (fs.FileInfo, error)
	run  func(context.Context, string, []string) error
}

func newUnraidSender() unraidSender {
	return unraidSender{goos: runtime.GOOS, stat: os.Stat, run: runNotifyCommand}
}

func Send(event, subject, description string, importance Importance) error {
	return newUnraidSender().send(event, subject, description, importance)
}

func (s unraidSender) send(event, subject, description string, importance Importance) error {
	if s.goos != "linux" {
		log.Printf("[NOTIFY] %s: %s - %s (%s)", event, subject, description, importance)
		return nil
	}

	if _, err := s.stat(notifyScriptPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// Non-Unraid Linux environments won't have the notify helper.
			log.Printf("[NOTIFY] helper not found, skipping: %s", notifyScriptPath)
			return nil
		}
		return fmt.Errorf("checking notify helper: %w", err)
	}

	// Unraid's notification API rejects an empty description.
	if strings.TrimSpace(description) == "" {
		description = "No additional details."
	}

	// notifyScriptPath is a compile-time constant pointing to the Unraid notify
	// helper. The remaining values are passed as separate argv entries (no shell
	// interpretation), so the script receives them verbatim and cannot expand
	// any embedded shell metacharacters.
	args := []string{
		"-e", event,
		"-s", subject,
		"-d", description,
		"-i", string(importance),
	}

	ctx, cancel := context.WithTimeout(context.Background(), notifyExecTimeout)
	defer cancel()

	if err := s.run(ctx, notifyScriptPath, args); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("notify helper timed out after %s: %w", notifyExecTimeout, err)
		}
		return fmt.Errorf("send notification: %w", err)
	}
	return nil
}

type unraidProvider struct{}

func init() { mustRegisterProvider(unraidProvider{}) }

func (unraidProvider) Type() string                { return "unraid" }
func (unraidProvider) Label() string               { return "Unraid" }
func (unraidProvider) DestinationFields() []string { return []string{} }

// Validate accepts any config: the Unraid channel has no settings.
func (unraidProvider) Validate(Config) error { return nil }

// Send raises a native Unraid notification. On hosts without the notify
// helper it logs and succeeds, as Send always has.
func (unraidProvider) Send(_ context.Context, env Env, _ Config, m Message) error {
	send := env.Unraid
	if send == nil {
		send = Send
	}
	return send("Vault", m.Subject, unraidDescription(m), importanceFor(m.Severity))
}

// unraidDescription is the message body plus its Notes field (such as why a
// cold VM backup was aborted): the native alert shows only a subject and a
// description, and the other fields are routine run figures.
func unraidDescription(m Message) string {
	description := m.Body
	for _, f := range m.Fields {
		if f.Name == FieldNotes && strings.TrimSpace(f.Value) != "" {
			description = strings.TrimSpace(description + "\nNotes: " + f.Value)
		}
	}
	return description
}

func importanceFor(s Severity) Importance {
	switch s {
	case SeverityCritical:
		return ImportanceAlert
	case SeverityWarning:
		return ImportanceWarning
	default:
		return ImportanceNormal
	}
}
