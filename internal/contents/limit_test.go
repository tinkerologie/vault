package contents

import (
	"errors"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/bounded"
)

func TestDecodeVolumesIsBounded(t *testing.T) {
	t.Parallel()
	const payload = `[{"destination":"/config","backed_up":true,"archive":"volume_0.tar"}]`
	if _, err := decodeVolumes(strings.NewReader(payload), 16); !errors.Is(err, bounded.ErrTooLarge) {
		t.Fatalf("over the limit = %v, want ErrTooLarge", err)
	}
	if vols, err := decodeVolumes(strings.NewReader(payload), int64(len(payload))); err != nil || len(vols) != 1 {
		t.Fatalf("at the limit = %+v, %v", vols, err)
	}
}
