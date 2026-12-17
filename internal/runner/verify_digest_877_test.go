package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/engine"
)

func TestUploadStagedFilesN_PostBackupVerifyImageRef(t *testing.T) {
	// Ensure post-backup upload verification never contacts Docker or a registry.
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")

	fx := newCtrcovRunnerFixture(t)
	cfg := []byte(`{"Name":"/app","Config":{"Image":"nginx:1.27"},"State":{"Running":true}}`)
	validRef := testImageRefJSON(t, "nginx:1.27", testDigestRef1)

	stageDir := func(t *testing.T, files map[string][]byte) string {
		t.Helper()
		dir := t.TempDir()
		for name, data := range files {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
				t.Fatalf("write staged %s: %v", name, err)
			}
		}
		return dir
	}

	t.Run("valid_plaintext", func(t *testing.T) {
		tmpDir := stageDir(t, map[string][]byte{
			"config.json":                cfg,
			engine.ContainerImageRefFile: validRef,
		})
		storagePath := "containers/post-verify-plain/app"
		checksums, err := fx.r.uploadStagedFilesN(
			context.Background(), fx.runID, tmpDir, fx.dest, storagePath,
			true, "", "none", "container", "app", 2,
		)
		if err != nil {
			t.Fatalf("uploadStagedFilesN valid plaintext: %v", err)
		}
		if checksums["config.json"] == "" || checksums[engine.ContainerImageRefFile] == "" {
			t.Fatalf("expected checksums for config.json and %s, got %v", engine.ContainerImageRefFile, checksums)
		}
	})

	t.Run("valid_encrypted", func(t *testing.T) {
		tmpDir := stageDir(t, map[string][]byte{
			"config.json":                cfg,
			engine.ContainerImageRefFile: validRef,
		})
		storagePath := "containers/post-verify-enc/app"
		checksums, err := fx.r.uploadStagedFilesN(
			context.Background(), fx.runID, tmpDir, fx.dest, storagePath,
			true, "post-backup-age-pass", "none", "container", "app", 2,
		)
		if err != nil {
			t.Fatalf("uploadStagedFilesN valid encrypted: %v", err)
		}
		if checksums["config.json.age"] == "" || checksums[engine.ContainerImageRefFile+".age"] == "" {
			t.Fatalf("expected .age checksums, got %v", checksums)
		}
	})

	invalidCases := []struct {
		name       string
		passphrase string
		payload    []byte
		wantSubstr string
	}{
		{
			name:       "malformed_json_plaintext",
			passphrase: "",
			payload:    []byte(`{not-json`),
			wantSubstr: engine.ContainerImageRefFile,
		},
		{
			name:       "bad_digest_syntax_plaintext",
			passphrase: "",
			payload:    []byte(`{"version":1,"image":"nginx:1.27","digest":"md5:1234","repo_digests":["nginx@md5:1234"]}`),
			wantSubstr: engine.ContainerImageRefFile,
		},
		{
			name:       "empty_plaintext",
			passphrase: "",
			payload:    nil,
			wantSubstr: engine.ContainerImageRefFile,
		},
		{
			name:       "malformed_json_encrypted",
			passphrase: "post-backup-age-pass",
			payload:    []byte(`{"version":1}`),
			wantSubstr: engine.ContainerImageRefFile + ".age",
		},
		{
			name:       "oversized_plaintext",
			passphrase: "",
			payload:    []byte(strings.Repeat("x", maxEncryptedImageRefBytes+17)),
			wantSubstr: "limit",
		},
		{
			name:       "oversized_encrypted",
			passphrase: "post-backup-age-pass",
			payload:    []byte(strings.Repeat("y", maxEncryptedImageRefBytes+17)),
			wantSubstr: "limit",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := stageDir(t, map[string][]byte{
				"config.json":                cfg,
				engine.ContainerImageRefFile: tc.payload,
			})
			storagePath := "containers/post-verify-" + tc.name + "/app"
			_, err := fx.r.uploadStagedFilesN(
				context.Background(), fx.runID, tmpDir, fx.dest, storagePath,
				true, tc.passphrase, "none", "container", "app", 2,
			)
			if err == nil {
				t.Fatalf("expected post-backup verification failure for %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantSubstr)
			}
			if tc.passphrase != "" && strings.Contains(err.Error(), tc.passphrase) {
				t.Fatalf("error leaked passphrase: %q", err.Error())
			}
			// Partial uploads must be cleaned up when post-backup verification fails.
			destDir := filepath.Join(fx.root, storagePath)
			entries, readErr := os.ReadDir(destDir)
			if readErr == nil && len(entries) != 0 {
				t.Fatalf("expected partial uploads cleaned up in %s, found %d entries", destDir, len(entries))
			}
		})
	}

	t.Run("non_container_item_uploading_image_ref_filename_not_rejected", func(t *testing.T) {
		tmpDir := stageDir(t, map[string][]byte{
			engine.ContainerImageRefFile: []byte("arbitrary non-container user file"),
		})
		storagePath := "folders/post-verify-non-container/docs"
		checksums, err := fx.r.uploadStagedFilesN(
			context.Background(), fx.runID, tmpDir, fx.dest, storagePath,
			true, "", "none", "folder", "docs", 2,
		)
		if err != nil {
			t.Fatalf("uploadStagedFilesN for folder with image_ref.json should succeed, got: %v", err)
		}
		if checksums[engine.ContainerImageRefFile] == "" {
			t.Fatalf("expected checksum for %s, got %v", engine.ContainerImageRefFile, checksums)
		}
	})
}

func TestBoundedCaptureWriter(t *testing.T) {
	w := &boundedCaptureWriter{limit: 5}
	if n, err := w.Write([]byte("abc")); err != nil || n != 3 {
		t.Fatalf("write 1: n=%d err=%v", n, err)
	}
	if w.overflow || w.buf.String() != "abc" {
		t.Fatalf("unexpected state after write 1: overflow=%v buf=%q", w.overflow, w.buf.String())
	}
	if n, err := w.Write([]byte("defg")); err != nil || n != 4 {
		t.Fatalf("write 2: n=%d err=%v", n, err)
	}
	if !w.overflow || w.buf.String() != "abcde" {
		t.Fatalf("unexpected state after write 2: overflow=%v buf=%q", w.overflow, w.buf.String())
	}
	if n, err := w.Write([]byte("hi")); err != nil || n != 2 {
		t.Fatalf("write 3: n=%d err=%v", n, err)
	}
	if !w.overflow || w.buf.String() != "abcde" {
		t.Fatalf("unexpected state after write 3: overflow=%v buf=%q", w.overflow, w.buf.String())
	}
}
