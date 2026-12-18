package runner

import (
	"errors"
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

func TestRunApprovedReadAnswersAfterFreeingItsSlot(t *testing.T) {
	approvedReadSlots <- struct{}{}
	res := <-runApprovedRead(func() (int, error) { return 7, nil })
	if res.value != 7 || res.err != nil {
		t.Fatalf("answer = %+v, want 7 and no error", res)
	}
	if held := len(approvedReadSlots); held != 0 {
		t.Fatalf("%d read slot(s) still held after the answer", held)
	}

	approvedReadSlots <- struct{}{}
	res = <-runApprovedRead(func() (int, error) { panic("storage adapter blew up") })
	if !errors.Is(res.err, ErrApprovedStorageUnavailable) || res.value != 0 {
		t.Fatalf("panicking read answered %+v, want ErrApprovedStorageUnavailable", res)
	}
	if held := len(approvedReadSlots); held != 0 {
		t.Fatalf("%d read slot(s) still held after a panic", held)
	}
}
