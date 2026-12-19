package api

import (
	"archive/tar"
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/tinkerologie/vault/internal/operatorproof"
)

// writeFolderArchive replaces the fixture's backup bytes with a tar holding
// one known file, so a manual restore has something real to extract.
func writeFolderArchive(t *testing.T, root string) {
	t.Helper()
	const contents = "known restore content"
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	if err := writer.WriteHeader(&tar.Header{Name: "example.txt", Mode: 0o600, Uid: os.Getuid(), Gid: os.Getgid(), Size: int64(len(contents))}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte(contents)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "private-source/full/archive/data.tar"), archive.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestManualRESTRestoreClearsOnlyWhenAskedExplicitly pins #944: a restore
// request that leaves clean_destination out merges into the restore location,
// so only an explicit true clears it, and a partial restore never does.
func TestManualRESTRestoreClearsOnlyWhenAskedExplicitly(t *testing.T) {
	for _, tc := range []struct {
		name          string
		extra         string
		wantStrayGone bool
	}{
		{name: "omitted keeps files the backup does not hold"},
		{name: "explicit false keeps them", extra: `,"clean_destination":false`},
		{name: "explicit true clears them", extra: `,"clean_destination":true`, wantStrayGone: true},
		{name: "a partial restore never clears", extra: `,"clean_destination":true,"file_paths":{"archive":["example.txt"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := testDB(t)
			server := NewServer(database, ServerConfig{})
			job, point, root, target := requestFolderFixture(t, database)
			writeFolderArchive(t, root)
			if err := os.MkdirAll(target, 0o700); err != nil {
				t.Fatal(err)
			}
			stray := filepath.Join(target, "created-after-backup.txt")
			if err := os.WriteFile(stray, []byte("keep me"), 0o600); err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf(`{"restore_point_id":%d,"items":["archive"]%s}`, point, tc.extra)
			if w := callRestoreRequest(server, http.MethodPost, fmt.Sprintf("/api/v1/jobs/%d/restore", job), loopbackPeer, "", body); w.Code != http.StatusAccepted {
				t.Fatalf("manual restore: %d %s", w.Code, w.Body)
			}
			if err := server.Runner().Drain(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(target, "example.txt")); err != nil {
				t.Fatalf("restore did not write the backed-up file: %v", err)
			}
			_, err := os.Stat(stray)
			if gone := os.IsNotExist(err); gone != tc.wantStrayGone {
				t.Fatalf("stray file removed = %v, want %v (stat err %v)", gone, tc.wantStrayGone, err)
			}
		})
	}
}

// TestLegacyMCPRestoreMergesUnlessClearingIsRequested pins #944 for the MCP
// restore_item tool: the Restore Request it prepares replaces the restore
// location only when clean_destination is true.
func TestLegacyMCPRestoreMergesUnlessClearingIsRequested(t *testing.T) {
	for _, tc := range []struct{ name, extra, wantMode string }{
		{name: "omitted", wantMode: "merge"},
		{name: "explicit false", extra: `,"clean_destination":false`, wantMode: "merge"},
		{name: "explicit true", extra: `,"clean_destination":true`, wantMode: "replace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := testDB(t)
			server := NewServer(database, ServerConfig{OperatorProof: operatorproof.New([32]byte{47}, nil)})
			t.Cleanup(server.mcp.Close)
			job, point, _, _ := requestFolderFixture(t, database)
			client := legacyMCPClient(t, server, loopbackPeer, "")
			view, toolError, body := legacyMCPRestore(t, client, fmt.Sprintf(`{"job_id":%d,"restore_point_id":%d,"item_type":"folder","item_name":"archive"%s}`, job, point, tc.extra))
			if toolError || view.WriteMode != tc.wantMode {
				t.Fatalf("write_mode = %q, want %q: %s", view.WriteMode, tc.wantMode, body)
			}
		})
	}
}
