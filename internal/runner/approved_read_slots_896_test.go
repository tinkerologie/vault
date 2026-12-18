package runner

import (
	"path/filepath"
	"strings"
	"testing"
)

// A review or passphrase check gives its read slot back before the caller sees
// the result, so back-to-back reviews never find the slots still held and get
// refused as busy while nothing runs (#896).
func TestApprovedReadSlotsFreeWhenCallReturns(t *testing.T) {
	fx := newCtrcovRunnerFixture(t)
	plan := fx.plan(fx.point(t, "full", "", 0, ctrcovClassicFiles()))
	// No Docker: each review takes a slot and returns quickly.
	t.Setenv("DOCKER_CERT_PATH", filepath.Join(t.TempDir(), "absent"))

	for i := range 500 {
		if _, err := fx.r.ReviewContainerRestore(t.Context(), plan, "", "", false); err == ErrRunnerBusy {
			t.Fatalf("review %d refused as busy", i)
		}
		if held := len(approvedReadSlots); held != 0 {
			t.Fatalf("after review %d, %d read slot(s) still held", i, held)
		}
	}
}

func TestApprovedReadSlotsFreeAfterPassphraseCheck(t *testing.T) {
	fx := newCtrcovRunnerFixture(t)
	plan := fx.plan(fx.point(t, "full", "", 0, ctrcovClassicFiles()))
	plan.Steps[0].Point.Metadata = `{"item_manifests":{"app":"` + strings.Repeat("ab", 32) + `"}}`

	for i := range 500 {
		if err := fx.r.CheckApprovedRestorePassphrase(t.Context(), plan, ""); err == ErrRunnerBusy {
			t.Fatalf("check %d refused as busy", i)
		}
		if held := len(approvedReadSlots); held != 0 {
			t.Fatalf("after check %d, %d read slot(s) still held", i, held)
		}
	}
}
