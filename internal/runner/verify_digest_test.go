package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
)

func TestRunVerify_ClassicDigestOnlySingleAndChainOffline(t *testing.T) {
	// Point DOCKER_HOST at an unreachable endpoint to prove verification stays
	// strictly offline without contacting Docker or any container registry.
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")

	fx := newCtrcovRunnerFixture(t)
	cfg := []byte(`{"Name":"/app","Config":{"Image":"nginx:1.27"},"State":{"Running":true}}`)
	vols := []byte(`[]`)

	fullRP := writeClassicContainerStep(t, fx, "containers/verify-full", "full", 0,
		map[string][]byte{
			"config.json":                cfg,
			"volumes.json":               vols,
			engine.ContainerImageRefFile: testImageRefJSON(t, "nginx:1.27", testDigestRef1),
		},
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": testDigestRef1},
	)
	incrRP := writeClassicContainerStep(t, fx, "containers/verify-incr", "incremental", fullRP.ID,
		map[string][]byte{
			"config.json":                cfg,
			"volumes.json":               vols,
			engine.ContainerImageRefFile: testImageRefJSON(t, "nginx:1.27", testDigestRef2),
		},
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": testDigestRef2},
	)

	for _, tc := range []struct {
		name string
		rp   db.RestorePoint
		mode VerifyMode
	}{
		{"single-quick", fullRP, VerifyModeQuick},
		{"single-deep", fullRP, VerifyModeDeep},
		{"chain-quick", incrRP, VerifyModeQuick},
		{"chain-deep", incrRP, VerifyModeDeep},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verifyID, err := fx.r.RunVerify(tc.rp, tc.mode)
			if err != nil {
				t.Fatalf("RunVerify(%s): %v", tc.mode, err)
			}
			run := waitForVerifyCompletion(t, fx.d, verifyID, 5*time.Second)
			if run.Status != "passed" || run.FilesFailed != 0 {
				t.Fatalf("status=%q failed=%d summary=%q", run.Status, run.FilesFailed, run.ErrorSummary)
			}
		})
	}
}

func TestRunVerify_ClassicDigestOnlyEncryptedOffline(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")

	fx := newCtrcovRunnerFixture(t)
	pass := "verify-age-passphrase"
	if err := fx.d.SetSetting("encryption_passphrase", pass); err != nil {
		t.Fatal(err)
	}
	cfg := []byte(`{"Name":"/app","Config":{"Image":"nginx:1.27"},"State":{"Running":true}}`)
	vols := []byte(`[]`)
	ref := testImageRefJSON(t, "nginx:1.27", testDigestRef1)

	encRP := writeClassicContainerStep(t, fx, "containers/verify-enc", "full", 0,
		map[string][]byte{
			"config.json.age":                     testEncryptAge(t, pass, cfg),
			"volumes.json.age":                    testEncryptAge(t, pass, vols),
			engine.ContainerImageRefFile + ".age": testEncryptAge(t, pass, ref),
		},
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": testDigestRef1},
	)

	for _, mode := range []VerifyMode{VerifyModeQuick, VerifyModeDeep} {
		verifyID, err := fx.r.RunVerify(encRP, mode)
		if err != nil {
			t.Fatalf("RunVerify(%s): %v", mode, err)
		}
		run := waitForVerifyCompletion(t, fx.d, verifyID, 15*time.Second)
		if run.Status != "passed" || run.FilesFailed != 0 {
			t.Fatalf("encrypted %s: status=%q failed=%d summary=%q", mode, run.Status, run.FilesFailed, run.ErrorSummary)
		}
	}

	// Different host global passphrase on an intact age-encrypted copy (e.g.
	// replica, imported backup, or key-rotated backup) must NOT fail as damaged:
	// ciphertext SHA-256, age header, and recorded canonical digest all verify,
	// and verifyDigestImageRefFile reports a locked warning instead of an error.
	if err := fx.d.SetSetting("encryption_passphrase", "other-host-passphrase"); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []VerifyMode{VerifyModeQuick, VerifyModeDeep} {
		verifyID, err := fx.r.RunVerify(encRP, mode)
		if err != nil {
			t.Fatalf("RunVerify(%s, different host pass): %v", mode, err)
		}
		run := waitForVerifyCompletion(t, fx.d, verifyID, 15*time.Second)
		if run.Status != "passed" || run.FilesFailed != 0 {
			t.Fatalf("different host passphrase (%s): status=%q failed=%d summary=%q, want passed", mode, run.Status, run.FilesFailed, run.ErrorSummary)
		}
	}

	// No host global passphrase configured: intact age-encrypted copy also passes
	// as locked (ciphertext + age header + recorded canonical digest verified).
	if err := fx.d.SetSetting("encryption_passphrase", ""); err != nil {
		t.Fatal(err)
	}
	verifyIDNoPass, err := fx.r.RunVerify(encRP, VerifyModeDeep)
	if err != nil {
		t.Fatalf("RunVerify(no host pass): %v", err)
	}
	runNoPass := waitForVerifyCompletion(t, fx.d, verifyIDNoPass, 15*time.Second)
	if runNoPass.Status != "passed" || runNoPass.FilesFailed != 0 {
		t.Fatalf("no host passphrase: status=%q failed=%d summary=%q, want passed", runNoPass.Status, runNoPass.FilesFailed, runNoPass.ErrorSummary)
	}

	// Explicit passphrase via RunVerifyWithPassphrase succeeds with the right
	// passphrase (even when host global passphrase is empty) and fails cleanly
	// with a wrong explicit passphrase without leaking either passphrase.
	verifyIDExplicitOK, err := fx.r.RunVerifyWithPassphrase(encRP, VerifyModeDeep, pass)
	if err != nil {
		t.Fatalf("RunVerifyWithPassphrase(correct): %v", err)
	}
	runExplicitOK := waitForVerifyCompletion(t, fx.d, verifyIDExplicitOK, 15*time.Second)
	if runExplicitOK.Status != "passed" || runExplicitOK.FilesFailed != 0 {
		t.Fatalf("explicit correct passphrase: status=%q failed=%d summary=%q", runExplicitOK.Status, runExplicitOK.FilesFailed, runExplicitOK.ErrorSummary)
	}

	const wrongExplicit = "wrong-explicit-passphrase"
	verifyIDExplicitWrong, err := fx.r.RunVerifyWithPassphrase(encRP, VerifyModeDeep, wrongExplicit)
	if err != nil {
		t.Fatalf("RunVerifyWithPassphrase(wrong): %v", err)
	}
	runExplicitWrong := waitForVerifyCompletion(t, fx.d, verifyIDExplicitWrong, 15*time.Second)
	if runExplicitWrong.Status != "failed" || runExplicitWrong.FilesFailed == 0 {
		t.Fatalf("explicit wrong passphrase: status=%q failed=%d, want failed", runExplicitWrong.Status, runExplicitWrong.FilesFailed)
	}
	if strings.Contains(runExplicitWrong.ErrorSummary, wrongExplicit) || strings.Contains(runExplicitWrong.ErrorSummary, pass) {
		t.Fatalf("error summary leaked passphrase: %q", runExplicitWrong.ErrorSummary)
	}

	// Tampered .age ciphertext (checksum mismatch) and non-age corrupt blob
	// (even with matching checksum) MUST fail hard even when no passphrase is set.
	nonAgeRP := writeClassicContainerStep(t, fx, "containers/verify-enc-nonage", "full", 0,
		map[string][]byte{
			"config.json.age":                     testEncryptAge(t, pass, cfg),
			"volumes.json.age":                    testEncryptAge(t, pass, vols),
			engine.ContainerImageRefFile + ".age": []byte("not-an-age-ciphertext-blob"),
		},
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": testDigestRef1},
	)
	verifyIDNonAge, err := fx.r.RunVerify(nonAgeRP, VerifyModeQuick)
	if err != nil {
		t.Fatalf("RunVerify(non-age): %v", err)
	}
	runNonAge := waitForVerifyCompletion(t, fx.d, verifyIDNonAge, 15*time.Second)
	if runNonAge.Status != "failed" || runNonAge.FilesFailed == 0 {
		t.Fatalf("non-age corrupt blob: status=%q failed=%d, want failed", runNonAge.Status, runNonAge.FilesFailed)
	}

	tamperedAgeRP := writeClassicContainerStep(t, fx, "containers/verify-enc-tampered", "full", 0,
		map[string][]byte{
			"config.json.age":                     testEncryptAge(t, pass, cfg),
			"volumes.json.age":                    testEncryptAge(t, pass, vols),
			engine.ContainerImageRefFile + ".age": testEncryptAge(t, pass, ref),
		},
		map[string]string{"app": db.ImageFormatDigest},
		map[string]string{"app": testDigestRef1},
	)
	if err := os.WriteFile(
		filepath.Join(fx.root, tamperedAgeRP.StoragePath, "app", engine.ContainerImageRefFile+".age"),
		testEncryptAge(t, pass, testImageRefJSON(t, "nginx:1.27", testDigestRef2)),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	verifyIDTampered, err := fx.r.RunVerify(tamperedAgeRP, VerifyModeQuick)
	if err != nil {
		t.Fatalf("RunVerify(tampered age): %v", err)
	}
	runTampered := waitForVerifyCompletion(t, fx.d, verifyIDTampered, 15*time.Second)
	if runTampered.Status != "failed" || runTampered.FilesFailed == 0 {
		t.Fatalf("tampered age ciphertext: status=%q failed=%d, want failed", runTampered.Status, runTampered.FilesFailed)
	}
}

func TestRunVerify_ClassicDigestOnlyDetectsFailures(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")

	fx := newCtrcovRunnerFixture(t)
	cfg := []byte(`{"Name":"/app","Config":{"Image":"nginx:1.27"},"State":{"Running":true}}`)
	vols := []byte(`[]`)
	validRef := testImageRefJSON(t, "nginx:1.27", testDigestRef1)

	makeCase := func(name string, files map[string][]byte, formats, digests map[string]string, mutate func(rp db.RestorePoint)) db.RestorePoint {
		t.Helper()
		rp := writeClassicContainerStep(t, fx, "containers/fail-"+name, "full", 0, files, formats, digests)
		if mutate != nil {
			mutate(rp)
		}
		return rp
	}

	badVersion, _ := json.Marshal(engine.ContainerImageRef{Version: 99, Disposition: engine.ImageDispositionDigest, Image: "nginx:1.27", Digest: testDigestRef1})
	badDisp, _ := json.Marshal(engine.ContainerImageRef{Version: 1, Disposition: "archive", Image: "nginx:1.27", Digest: testDigestRef1})
	badDigest, _ := json.Marshal(engine.ContainerImageRef{Version: 1, Disposition: engine.ImageDispositionDigest, Image: "nginx:1.27", Digest: "nginx:1.27"})
	repoMismatch, _ := json.Marshal(engine.ContainerImageRef{Version: 1, Disposition: engine.ImageDispositionDigest, Image: "nginx:1.27", Digest: "docker.io/library/redis@sha256:" + testDigestHex1})

	cases := []struct {
		name string
		rp   db.RestorePoint
	}{
		{
			name: "missing_from_checksums",
			rp: makeCase("missing-checksum",
				map[string][]byte{"config.json": cfg, "volumes.json": vols},
				map[string]string{"app": db.ImageFormatDigest},
				map[string]string{"app": testDigestRef1},
				nil,
			),
		},
		{
			name: "missing_on_storage",
			rp: makeCase("missing-file",
				map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: validRef},
				map[string]string{"app": db.ImageFormatDigest},
				map[string]string{"app": testDigestRef1},
				func(rp db.RestorePoint) {
					_ = os.Remove(filepath.Join(fx.root, rp.StoragePath, "app", engine.ContainerImageRefFile))
				},
			),
		},
		{
			name: "tampered_checksum_mismatch",
			rp: makeCase("tampered",
				map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: validRef},
				map[string]string{"app": db.ImageFormatDigest},
				map[string]string{"app": testDigestRef1},
				func(rp db.RestorePoint) {
					_ = os.WriteFile(filepath.Join(fx.root, rp.StoragePath, "app", engine.ContainerImageRefFile), testImageRefJSON(t, "nginx:1.27", testDigestRef2), 0o600)
				},
			),
		},
		{
			name: "malformed_json_matching_checksum",
			rp: makeCase("malformed-json",
				map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: []byte(`{bad`)},
				map[string]string{"app": db.ImageFormatDigest},
				map[string]string{"app": testDigestRef1},
				nil,
			),
		},
		{
			name: "wrong_version",
			rp: makeCase("wrong-version",
				map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: badVersion},
				map[string]string{"app": db.ImageFormatDigest},
				map[string]string{"app": testDigestRef1},
				nil,
			),
		},
		{
			name: "wrong_disposition",
			rp: makeCase("wrong-disp",
				map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: badDisp},
				map[string]string{"app": db.ImageFormatDigest},
				map[string]string{"app": testDigestRef1},
				nil,
			),
		},
		{
			name: "invalid_digest_syntax",
			rp: makeCase("bad-digest",
				map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: badDigest},
				map[string]string{"app": db.ImageFormatDigest},
				map[string]string{"app": testDigestRef1},
				nil,
			),
		},
		{
			name: "repo_mismatch",
			rp: makeCase("repo-mismatch",
				map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: repoMismatch},
				map[string]string{"app": db.ImageFormatDigest},
				map[string]string{"app": testDigestRef1},
				nil,
			),
		},
		{
			name: "metadata_digest_mismatch",
			rp: makeCase("meta-mismatch",
				map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: testImageRefJSON(t, "nginx:1.27", testDigestRef2)},
				map[string]string{"app": db.ImageFormatDigest},
				map[string]string{"app": testDigestRef1},
				nil,
			),
		},
		{
			name: "unsupported_format",
			rp: makeCase("unsupported",
				map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: validRef},
				map[string]string{"app": "oci-v9"},
				nil,
				nil,
			),
		},
		{
			name: "ambiguous_plain_and_age",
			rp: makeCase("ambiguous",
				map[string][]byte{
					"config.json":                         cfg,
					"volumes.json":                        vols,
					engine.ContainerImageRefFile:          validRef,
					engine.ContainerImageRefFile + ".age": testEncryptAge(t, "pass", validRef),
				},
				map[string]string{"app": db.ImageFormatDigest},
				map[string]string{"app": testDigestRef1},
				nil,
			),
		},
		{
			name: "empty_image_ref",
			rp: makeCase("empty-ref",
				map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: nil},
				map[string]string{"app": db.ImageFormatDigest},
				map[string]string{"app": testDigestRef1},
				nil,
			),
		},
		{
			name: "oversized_image_ref",
			rp: makeCase("oversized-ref",
				map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: []byte(strings.Repeat("x", maxEncryptedImageRefBytes+10))},
				map[string]string{"app": db.ImageFormatDigest},
				map[string]string{"app": testDigestRef1},
				nil,
			),
		},
		{
			name: "invalid_recorded_digest_metadata",
			rp: makeCase("bad-meta-digest",
				map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: validRef},
				map[string]string{"app": db.ImageFormatDigest},
				map[string]string{"app": "not-a-canonical-digest"},
				nil,
			),
		},
		{
			name: "missing_recorded_digest_metadata",
			rp: makeCase("missing-meta-digest",
				map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: validRef},
				map[string]string{"app": db.ImageFormatDigest},
				nil,
				nil,
			),
		},
		{
			name: "malformed_non_object_image_formats",
			rp: makeCase("malformed-array-formats",
				map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: validRef},
				nil,
				nil,
				func(rp db.RestorePoint) {
					var meta map[string]any
					if err := json.Unmarshal([]byte(rp.Metadata), &meta); err != nil {
						t.Fatal(err)
					}
					meta["item_image_formats"] = []string{"oci-v2"}
					updated, err := json.Marshal(meta)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := fx.d.Exec(`UPDATE restore_points SET metadata = ? WHERE id = ?`, string(updated), rp.ID); err != nil {
						t.Fatal(err)
					}
				},
			),
		},
	}

	for _, tc := range cases {
		for _, mode := range []VerifyMode{VerifyModeQuick, VerifyModeDeep} {
			t.Run(tc.name+"/"+string(mode), func(t *testing.T) {
				rp, err := fx.d.GetRestorePoint(tc.rp.ID)
				if err != nil {
					t.Fatalf("GetRestorePoint(%d): %v", tc.rp.ID, err)
				}
				verifyID, err := fx.r.RunVerify(rp, mode)
				if err != nil {
					t.Fatalf("RunVerify: %v", err)
				}
				run := waitForVerifyCompletion(t, fx.d, verifyID, 5*time.Second)
				if run.Status != "failed" || run.FilesFailed == 0 {
					t.Fatalf("expected failed verify for %s/%s, got status=%q failed=%d summary=%q", tc.name, mode, run.Status, run.FilesFailed, run.ErrorSummary)
				}
			})
		}
	}

	// PreflightRestore must also reject malformed non-object item_image_formats (["oci-v2"]).
	t.Run("preflight_rejects_malformed_non_object_image_formats", func(t *testing.T) {
		rp := makeCase("preflight-malformed-array",
			map[string][]byte{"config.json": cfg, "volumes.json": vols, engine.ContainerImageRefFile: validRef},
			nil,
			nil,
			nil,
		)
		rp.Metadata = `{"item_sizes":{"app":64},"item_types":{"app":"container"},"item_image_formats":["oci-v2"]}`
		res := fx.r.PreflightRestore(t.Context(), fx.job, rp, PreflightRestoreOptions{Items: []string{"app"}})
		if res.OK {
			t.Fatalf("PreflightRestore succeeded for malformed item_image_formats array: %+v", res)
		}
	})
}

func TestRunVerify_LegacyArchiveContainerRegression(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")
	fx := newCtrcovRunnerFixture(t)
	cfg := []byte(`{"Name":"/app","Config":{"Image":"nginx:1.27"},"State":{"Running":true}}`)
	vols := []byte(`[]`)

	archiveRP := writeClassicContainerStep(t, fx, "containers/verify-archive", "full", 0,
		map[string][]byte{"config.json": cfg, "volumes.json": vols, "image.tar": []byte("archive-bytes")},
		map[string]string{"app": db.ImageFormatArchive},
		nil,
	)
	for _, mode := range []VerifyMode{VerifyModeQuick, VerifyModeDeep} {
		verifyID, err := fx.r.RunVerify(archiveRP, mode)
		if err != nil {
			t.Fatalf("RunVerify(%s): %v", mode, err)
		}
		run := waitForVerifyCompletion(t, fx.d, verifyID, 5*time.Second)
		if run.Status != "passed" || run.FilesFailed != 0 {
			t.Fatalf("archive %s: status=%q failed=%d summary=%q", mode, run.Status, run.FilesFailed, run.ErrorSummary)
		}
	}
}

func TestVerifyUploadedImageRefBytes(t *testing.T) {
	valid := testImageRefJSON(t, "nginx:1.27", testDigestRef1)
	pass := "post-backup-pass"
	enc := testEncryptAge(t, pass, valid)

	if err := VerifyUploadedImageRefBytes("config.json", []byte(`{}`), ""); err != nil {
		t.Fatalf("non-image_ref file should no-op: %v", err)
	}
	if err := VerifyUploadedImageRefBytes(engine.ContainerImageRefFile, valid, ""); err != nil {
		t.Fatalf("valid plaintext: %v", err)
	}
	if err := VerifyUploadedImageRefBytes(engine.ContainerImageRefFile+".age", enc, pass); err != nil {
		t.Fatalf("valid encrypted: %v", err)
	}
	if err := VerifyUploadedImageRefBytes(engine.ContainerImageRefFile+".age", enc, "wrong"); err == nil {
		t.Fatal("wrong passphrase should fail")
	}
	if err := VerifyUploadedImageRefBytes(engine.ContainerImageRefFile, []byte(`{"version":1}`), ""); err == nil {
		t.Fatal("malformed image_ref.json should fail")
	}
}
