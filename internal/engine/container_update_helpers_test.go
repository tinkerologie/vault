package engine

import (
	"testing"
	"time"

	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	containertypes "github.com/moby/moby/api/types/container"
)

// The new container keeps only the healthcheck its owner set: one equal to
// the image's own is left for the new image to supply (#801).
func TestHealthcheckFromImageIsLeftToTheNewImage(t *testing.T) {
	img := &dockerspec.HealthcheckConfig{Test: []string{"CMD", "curl", "-f", "http://localhost"}, Interval: 30 * time.Second, Retries: 3}
	same := &containertypes.HealthConfig{Test: []string{"CMD", "curl", "-f", "http://localhost"}, Interval: 30 * time.Second, Retries: 3}
	custom := &containertypes.HealthConfig{Test: []string{"CMD", "curl", "-f", "http://localhost"}, Interval: 10 * time.Second, Retries: 3}

	if !healthFromImage(same, img) {
		t.Fatal("an identical healthcheck should count as the image's own")
	}
	if healthFromImage(custom, img) {
		t.Fatal("a changed interval is the owner's own healthcheck")
	}
	if healthFromImage(nil, img) || healthFromImage(same, nil) {
		t.Fatal("a missing healthcheck on either side is never the image's own")
	}
}

func TestImageVolumesAreLeftToTheNewImage(t *testing.T) {
	got := subtractSet(
		map[string]struct{}{"/config": {}, "/extra": {}},
		map[string]struct{}{"/config": {}},
	)
	if _, ok := got["/extra"]; !ok || len(got) != 1 {
		t.Fatalf("subtractSet = %v, want only /extra", got)
	}
	if got := subtractSet(map[string]struct{}{"/config": {}}, map[string]struct{}{"/config": {}}); got != nil {
		t.Fatalf("subtractSet of the image's own volumes = %v, want nil", got)
	}
}

func TestShortDigestOfNothingIsEmpty(t *testing.T) {
	if got := shortDigest(""); got != "" {
		t.Fatalf("shortDigest(\"\") = %q", got)
	}
}
