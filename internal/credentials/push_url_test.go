package credentials

import (
	"errors"
	"strings"
	"testing"
)

// A Dead Man's Switch push URL is a bearer credential (#788).
func TestPushURLIsMaskedAndCannotBeRetargeted(t *testing.T) {
	stored := `{"push_url":"https://hc-ping.com/5bf66975-d4c7-4bf5-bcc8-b8d8a82ea278"}`
	if masked := Mask(stored); strings.Contains(masked, "5bf66975") || !strings.Contains(masked, RedactionMarker) {
		t.Fatalf("Mask = %s", masked)
	}
	kept, err := MergeConfigEdit(false, []string{}, `{"push_url":"`+RedactionMarker+`"}`, stored)
	if err != nil || kept != stored {
		t.Fatalf("keep marker: %s, %v", kept, err)
	}
	// The marker can't follow a mode change to another protocol.
	if _, err := MergeConfigEdit(true, []string{}, `{"push_url":"`+RedactionMarker+`"}`, stored); !errors.Is(err, ErrSecretRetarget) {
		t.Fatalf("mode change kept the URL: %v", err)
	}
	if got := SecretValues(stored); len(got) != 1 {
		t.Fatalf("SecretValues = %v", got)
	}
}
