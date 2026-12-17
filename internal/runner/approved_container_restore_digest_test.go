package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/bounded"
	"github.com/tinkerologie/vault/internal/engine"
)

func TestReviewContainerRestore_ClassicDigestOnlySingleChainEncryptedAndUnsupported(t *testing.T) {
	ctrcovDockerDaemon(t)
	fx := newCtrcovRunnerFixture(t)
	cfg := []byte(`{"Name":"/app","Config":{"Image":"nginx:1.27"},"State":{"Running":true}}`)
	vols := []byte(`[]`)
	ref1 := testImageRefJSON(t, "nginx:1.27", testDigestRef1)
	ref2 := testImageRefJSON(t, "nginx:1.27", testDigestRef2)

	// 1. Single-point unencrypted digest-only.
	step1 := fx.point(t, "digest-full",
		`{"item_sizes":{"app":64},"item_types":{"app":"container"},"item_image_formats":{"app":"digest"},"item_image_digests":{"app":"`+testDigestRef1+`"}}`,
		0,
		map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: ref1},
	)
	work, err := fx.r.ReviewContainerRestore(t.Context(), fx.plan(step1), "", "", false)
	if err != nil {
		t.Fatalf("single digest-only ReviewContainerRestore: %v", err)
	}
	if work.Reviewed.Effects.ImageFormat != engine.ImageFormatDigest || work.Reviewed.Effects.ImageDigest != testDigestRef1 {
		t.Fatalf("single effects = %+v", work.Reviewed.Effects)
	}

	// 2. Multi-step chain: newest step's digest wins.
	step2 := fx.point(t, "digest-incr",
		`{"item_sizes":{"app":64},"item_types":{"app":"container"},"item_image_formats":{"app":"digest"},"item_image_digests":{"app":"`+testDigestRef2+`"}}`,
		step1.Point.ID,
		map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: ref2},
	)
	step2.Point.BackupType = "incremental"
	workChain, err := fx.r.ReviewContainerRestore(t.Context(), fx.plan(step1, step2), "", "", false)
	if err != nil {
		t.Fatalf("chained digest-only ReviewContainerRestore: %v", err)
	}
	if workChain.Reviewed.Effects.ImageFormat != engine.ImageFormatDigest || workChain.Reviewed.Effects.ImageDigest != testDigestRef2 {
		t.Fatalf("chained effects = %+v", workChain.Reviewed.Effects)
	}

	// 3. Encrypted (.age): requires passphrase, succeeds with passphrase.
	pass := "digest-secret-pass"
	encStep := fx.point(t, "digest-enc",
		`{"item_sizes":{"app":64},"item_types":{"app":"container"},"item_image_formats":{"app":"digest"},"item_image_digests":{"app":"`+testDigestRef1+`"}}`,
		0,
		map[string][]byte{
			"config.json.age":                     testEncryptAge(t, pass, cfg),
			"volumes.json.age":                    testEncryptAge(t, pass, vols),
			engine.ContainerImageRefFile + ".age": testEncryptAge(t, pass, ref1),
		},
	)
	if _, err := fx.r.ReviewContainerRestore(t.Context(), fx.plan(encStep), "", "", false); !errors.Is(err, ErrRestorePassphrase) {
		t.Fatalf("encrypted without passphrase = %v, want ErrRestorePassphrase", err)
	}
	workEnc, err := fx.r.ReviewContainerRestore(t.Context(), fx.plan(encStep), "", pass, false)
	if err != nil {
		t.Fatalf("encrypted with passphrase: %v", err)
	}
	if workEnc.Reviewed.Effects.ImageFormat != engine.ImageFormatDigest || workEnc.Reviewed.Effects.ImageDigest != testDigestRef1 {
		t.Fatalf("encrypted effects = %+v", workEnc.Reviewed.Effects)
	}

	// 4. Unsupported image format fails fast with upgrade error (selected point and ancestor step).
	badStep := fx.point(t, "digest-unsupported",
		`{"item_sizes":{"app":64},"item_types":{"app":"container"},"item_image_formats":{"app":"oci-v9"}}`,
		0,
		map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: ref1},
	)
	if _, err := fx.r.ReviewContainerRestore(t.Context(), fx.plan(badStep), "", "", false); err == nil || !strings.Contains(err.Error(), "unsupported container image format") || !strings.Contains(err.Error(), "upgrade Vault") {
		t.Fatalf("unsupported format err = %v, want upgrade error", err)
	}
	if _, err := fx.r.ReviewContainerRestore(t.Context(), fx.plan(badStep, step1), "", "", false); err == nil || !strings.Contains(err.Error(), "unsupported container image format") {
		t.Fatalf("unsupported ancestor step err = %v, want upgrade error", err)
	}
	malformedStep := fx.point(t, "digest-malformed-array",
		`{"item_sizes":{"app":64},"item_types":{"app":"container"},"item_image_formats":["oci-v2"]}`,
		0,
		map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: ref1},
	)
	if _, err := fx.r.ReviewContainerRestore(t.Context(), fx.plan(malformedStep), "", "", false); !errors.Is(err, ErrUnsupportedImageFormat) {
		t.Fatalf("malformed non-object item_image_formats err = %v, want ErrUnsupportedImageFormat", err)
	}
	if _, err := fx.r.ReviewContainerRestore(t.Context(), fx.plan(malformedStep, step1), "", "", false); !errors.Is(err, ErrUnsupportedImageFormat) {
		t.Fatalf("malformed ancestor item_image_formats err = %v, want ErrUnsupportedImageFormat", err)
	}

	// 5. Post-review tampering of image_ref.json is caught during approved restore execution before Docker mutations.
	calls := ctrcovDockerDaemon(t)
	tamperStep := fx.point(t, "digest-tamper",
		`{"item_sizes":{"app":64},"item_types":{"app":"container"},"item_image_formats":{"app":"digest"},"item_image_digests":{"app":"`+testDigestRef1+`"}}`,
		0,
		map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: ref1},
	)
	tamperPlan := fx.plan(tamperStep)
	tamperWork, err := fx.r.ReviewContainerRestore(t.Context(), tamperPlan, "", "", false)
	if err != nil {
		t.Fatalf("tamper ReviewContainerRestore: %v", err)
	}
	// Swap image_ref.json on storage after review.
	tamperPath := filepath.Join(fx.root, "containers", "digest-tamper", "app", engine.ContainerImageRefFile)
	if err := os.WriteFile(tamperPath, ref2, 0o600); err != nil {
		t.Fatal(err)
	}
	err = tamperWork.restore(t.Context(), fx.r, &ApprovedRestore{
		Plan:       tamperPlan,
		Revalidate: func(ctx context.Context) error { return nil },
	}, "", restoreProgressReporter{})
	if !errors.Is(err, ErrReviewedRestoreChanged) {
		t.Fatalf("tampered restore err = %v, want ErrReviewedRestoreChanged", err)
	}
	if got := calls(); len(got) != 0 {
		t.Fatalf("tampered restore mutated Docker: %v", got)
	}

	// 6. Oversized image_ref.json (>64 KiB) and oversized image_ref.json.age (>128 KiB)
	// are rejected by the tight 64 KiB metadata read bound (#665).
	oversizedPlain := fx.point(t, "digest-oversized-plain",
		`{"item_sizes":{"app":64},"item_types":{"app":"container"},"item_image_formats":{"app":"digest"},"item_image_digests":{"app":"`+testDigestRef1+`"}}`,
		0,
		map[string][]byte{
			"config.json":                cfg,
			"volumes.json":               vols,
			engine.ContainerImageRefFile: make([]byte, engine.MaxContainerImageRefBytes+1),
		},
	)
	if _, err := fx.r.ReviewContainerRestore(t.Context(), fx.plan(oversizedPlain), "", "", false); !errors.Is(err, bounded.ErrTooLarge) {
		t.Fatalf("oversized plaintext image_ref.json err = %v, want bounded.ErrTooLarge", err)
	}
	oversizedAge := fx.point(t, "digest-oversized-age",
		`{"item_sizes":{"app":64},"item_types":{"app":"container"},"item_image_formats":{"app":"digest"},"item_image_digests":{"app":"`+testDigestRef1+`"}}`,
		0,
		map[string][]byte{
			"config.json.age":                     testEncryptAge(t, pass, cfg),
			"volumes.json.age":                    testEncryptAge(t, pass, vols),
			engine.ContainerImageRefFile + ".age": make([]byte, 2*engine.MaxContainerImageRefBytes+1),
		},
	)
	if _, err := fx.r.ReviewContainerRestore(t.Context(), fx.plan(oversizedAge), "", pass, false); !errors.Is(err, bounded.ErrTooLarge) {
		t.Fatalf("oversized encrypted image_ref.json.age err = %v, want bounded.ErrTooLarge", err)
	}
}
