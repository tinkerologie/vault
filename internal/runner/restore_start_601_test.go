package runner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

// Issue #601: a caller that cannot approve a restore hears about a refusal
// straight away, and otherwise returns once the restore is past its checks.
func TestStartUntilApprovalsSettled(t *testing.T) {
	refusals := map[string]error{
		"host privileges": fmt.Errorf("%w: restoring web would grant host access from a backup this server cannot vouch for (imported or replicated): privileged mode", engine.ErrRestoreNeedsApproval),
		"unpinned image":  fmt.Errorf("%w: cannot restore web with the image it was backed up with (API: allow_unpinned_image)", engine.ErrRestoreNeedsApproval),
	}
	for name, refusal := range refusals {
		t.Run(name+" is returned", func(t *testing.T) {
			err := startUntilApprovalsSettled(t.Context(), "web", func(context.Context) error { return approvalInUI(refusal) })
			if !errors.Is(err, engine.ErrRestoreNeedsApproval) || !strings.Contains(err.Error(), "Vault UI (Restore → Container approvals)") {
				t.Fatalf("err = %v", err)
			}
		})
	}
	t.Run("returns once settled while the restore carries on", func(t *testing.T) {
		release := make(chan struct{})
		finished := make(chan struct{})
		err := startUntilApprovalsSettled(t.Context(), "web", func(ctx context.Context) error {
			defer close(finished)
			engine.ApprovalsSettled(ctx)
			engine.ApprovalsSettled(ctx) // repeated reports are harmless
			<-release
			return errors.New("disk full later on")
		})
		if err != nil {
			t.Fatal(err)
		}
		close(release)
		<-finished
	})
	t.Run("a failure after the checks still means started", func(t *testing.T) {
		for range 50 {
			err := startUntilApprovalsSettled(t.Context(), "web", func(ctx context.Context) error {
				engine.ApprovalsSettled(ctx)
				return errors.New("failed at once")
			})
			if err != nil {
				t.Fatalf("err = %v, want nil once settled", err)
			}
		}
	})
	t.Run("a failure before the checks is returned", func(t *testing.T) {
		err := startUntilApprovalsSettled(t.Context(), "web", func(context.Context) error { return errors.New("no such job") })
		if err == nil || err.Error() != "no such job" {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("the caller's deadline ends only the wait", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		release := make(chan struct{})
		err := startUntilApprovalsSettled(ctx, "web", func(rctx context.Context) error {
			<-release
			return rctx.Err()
		})
		close(release)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "still running its checks") {
			t.Fatalf("err = %v", err)
		}
	})
}

// Only container restores can need approval (host privileges or unpinned image
// fallback on chunked and classic digest-only backups), so container restores
// never pre-settle approvals here; ContainerHandler reports settlement once
// past its own checks.
func TestSettleApprovalsIfNoneApply(t *testing.T) {
	trusted := engine.RestoreTrust{ArtifactTrusted: true}
	cases := []struct {
		itemType string
		trust    engine.RestoreTrust
		want     bool
	}{
		{"folder", engine.RestoreTrust{}, true},
		{"vm", engine.RestoreTrust{}, true},
		{"container", trusted, false},
		{"container", engine.RestoreTrust{}, false},
	}
	for _, c := range cases {
		settled := false
		ctx := engine.WithApprovalsSettled(engine.WithRestoreTrust(t.Context(), c.trust), func() { settled = true })
		settleApprovalsIfNoneApply(ctx, c.itemType)
		if settled != c.want {
			t.Errorf("%s trusted=%v: settled = %v, want %v", c.itemType, c.trust.ArtifactTrusted, settled, c.want)
		}
	}
}

// A restore that fails before reaching its checks reports the failure.
func TestStartRestoreItemReportsEarlyFailures(t *testing.T) {
	r, _ := newTestRunner(t)
	if err := r.StartRestoreItem(t.Context(), db.RestorePoint{JobID: 9999, Metadata: `{}`}, "web", "container", "", ""); err == nil {
		t.Fatal("want error for an unknown job")
	}
}

// Regression (#665): a locally-created (ArtifactTrusted == true), classic
// (chunked == false), digest-only container Restore Point whose digest is
// unavailable locally and cannot be pulled must synchronously return
// engine.ErrRestoreNeedsApproval from StartRestoreItem (never pre-settled).
func TestStartRestoreItem_TrustedClassicDigestOnlyReturnsNeedsApproval(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.47")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			_, _ = w.Write([]byte("OK"))
		case strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such image"}`))
		case strings.HasSuffix(r.URL.Path, "/images/create"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"registry unreachable"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_API_VERSION", "")

	fx := newCtrcovRunnerFixture(t)
	cfg := []byte(`{"Name":"/app","Config":{"Image":"nginx:1.27"},"State":{"Running":true}}`)
	vols := []byte(`[]`)
	rp := writeClassicContainerStep(t, fx, "containers/start-digest-unpinned", "full", 0,
		map[string][]byte{
			"config.json":                cfg,
			"volumes.json":               vols,
			engine.ContainerImageRefFile: testImageRefJSON(t, "nginx:1.27", testDigestRef1),
		},
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": testDigestRef1},
	)
	if !fx.r.restorePointVouched(rp, "app") {
		t.Fatal("fixture precondition failed: expected locally-created restore point to be vouched (ArtifactTrusted == true)")
	}

	err := fx.r.StartRestoreItem(t.Context(), rp, "app", "container", "", "")
	if !errors.Is(err, engine.ErrRestoreNeedsApproval) {
		t.Fatalf("StartRestoreItem err = %v, want engine.ErrRestoreNeedsApproval", err)
	}
}

// A restore can still be refused after its caller was told that it started: a
// link in the backup can lead a bind mount to a host path (#1006). The person
// finds that in the run history, and an early refusal only in the answer.
func TestStartRestoreItemRecordsLateRefusal(t *testing.T) {
	for _, late := range []bool{true, false} {
		t.Run(fmt.Sprintf("late=%v", late), func(t *testing.T) {
			fx := newCtrcovRunnerFixture(t)
			rp := fx.point(t, "refused", `{"item_types":{"app":"container"}}`, 0, nil).Point
			refusal := fmt.Errorf("%w: a symbolic link leads a bind mount to a host path", engine.ErrRestoreNeedsApproval)
			fx.r.untrackedRestoreFn = func(ctx context.Context, _ db.RestorePoint, _, _, _, _ string, _ ...RestoreItemOptions) error {
				if late {
					engine.ApprovalsSettled(ctx)
				}
				return refusal
			}
			if err := fx.r.StartRestoreItem(t.Context(), rp, "app", "container", "", ""); (err == nil) != late {
				t.Fatalf("err = %v", err)
			}
			if err := fx.r.Drain(t.Context()); err != nil {
				t.Fatal(err)
			}
			runs, err := fx.d.GetJobRuns(fx.job.ID, 10)
			if err != nil {
				t.Fatal(err)
			}
			var restores []db.JobRun
			for _, run := range runs {
				if run.RunType == "restore" {
					restores = append(restores, run)
				}
			}
			if !late {
				if len(restores) != 0 {
					t.Fatalf("an answered refusal was also recorded: %+v", restores)
				}
				return
			}
			if len(restores) != 1 || restores[0].Status != "failed" || restores[0].ItemsFailed != 1 || !strings.Contains(restores[0].Log, "leads a bind mount to a host path") {
				t.Fatalf("restore runs = %+v, want one failed run with the refusal", restores)
			}
		})
	}
}
