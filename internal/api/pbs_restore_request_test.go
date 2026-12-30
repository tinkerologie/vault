package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/operatorproof"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
	"github.com/tinkerologie/vault/internal/pbsdest"
)

func TestRestoreRequestForPBS(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypted=%t", encrypted), func(t *testing.T) { restoreRequestForPBS(t, pbstest.New(t), encrypted) })
	}
}

func TestLiveRestoreRequestForPBS(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypted=%t", encrypted), func(t *testing.T) { restoreRequestForPBS(t, livePBS(t), encrypted) })
	}
}

// An AI agent's Restore Request for a point on PBS runs only after approval, and
// only for the content that the operator saw (#1120, ADR 0009).
func restoreRequestForPBS(t *testing.T, pbsServer *pbstest.Server, encrypted bool) {
	keyfile, fingerprint, protection := "", "", "none"
	if encrypted {
		keyfile, fingerprint = pbstest.Keyfile(t, "none", "")
		protection = db.EncryptionKeyfile
	}
	config, _ := json.Marshal(pbsdest.PBSConfig{
		EncryptionKey: keyfile, EncryptionKeyFingerprint: fingerprint,
		Host: pbsServer.Host, Port: pbsServer.Port, Datastore: pbsServer.Datastore,
		TokenID: pbsServer.TokenID, TokenSecret: pbsServer.TokenSecret, Fingerprint: pbsServer.Fingerprint,
	})
	dest, err := pbsdest.Open(string(config))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dest.Close() }()
	ref := pbs.Ref{Group: pbs.Group{Type: "host", ID: "request-1a2b3c4d-job-1"}, Time: time.Now().Unix() - 1000}
	var stored int64 // what the archive takes, as a Backup Run records it
	store := func(content string) {
		t.Helper()
		b, err := dest.Client.StartBackup(t.Context(), ref)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		stats, err := b.AddArchive(t.Context(), "folder-archive", func(_ context.Context, w *pbs.TreeWriter) error {
			for _, name := range []string{".", "data"} {
				if err := w.Add(pbs.Entry{Path: name, Mode: fs.ModeDir | 0o755}, nil); err != nil {
					return err
				}
			}
			return w.Add(pbs.Entry{Path: "data/example.txt", Mode: 0o600, UID: uint32(os.Getuid()), GID: uint32(os.Getgid()), Size: int64(len(content))}, strings.NewReader(content))
		})
		stored = stats.Size
		if err == nil {
			err = b.Commit(t.Context())
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	forget := func() {
		if err := dest.Client.Forget(context.Background(), ref); err != nil {
			t.Error(err)
		}
	}

	for name, tc := range map[string]struct {
		change  func() // between the review and the approval
		restore func()
		status  int
		state   string
	}{
		"approved":         {status: http.StatusAccepted, state: "completed"},
		"other content":    {change: func() { forget(); store("changed after review") }, status: http.StatusGone, state: "invalidated"},
		"snapshot deleted": {change: forget, restore: func() { store("again") }, status: http.StatusGone, state: "invalidated"},
	} {
		t.Run(name, func(t *testing.T) {
			store("known backup content")
			defer forget()
			database := testDB(t)
			key := [32]byte{17}
			server := NewServer(database, ServerConfig{OperatorProof: operatorproof.New(key, nil)})
			defer func() { _ = server.Runner().Drain(context.Background()) }()
			job, _, _, target := requestFolderFixture(t, database)
			id, err := database.CreateStorageDestination(db.StorageDestination{Name: "Backup Server", Type: "pbs", Config: string(config)})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := database.Exec("UPDATE jobs SET storage_dest_id = ?, encryption = ? WHERE id = ?", id, map[bool]string{true: "age", false: "none"}[encrypted], job); err != nil {
				t.Fatal(err)
			}
			metadata, _ := json.Marshal(map[string]any{
				"encryption": protection,
				"item_sizes": map[string]int{"archive": 20},
				"pbs": db.PBSSnapshot{
					Version: 1, ServerID: "request-1a2b3c4d", ServerName: "request", BackupType: "host", BackupID: ref.ID, BackupTime: ref.Time, KeyFingerprint: fingerprint,
					Items: []db.PBSItem{{Name: "archive", Type: "folder", Archive: "folder-archive", Size: stored}},
				},
			})
			point := evidencePoint(t, database, job, 0, "full", "", string(metadata))
			assistant := issueAssistantKey(t, server, "Restore assistant")
			grantRestoreRequests(t, server, assistant.ID, true)
			path, review := prepareApprovalFixture(t, server, assistant.Key, job, point)
			if review.RequiresPassphrase {
				t.Error("the review asks for a passphrase")
			}

			// Neither the agent nor anybody without the operator's proof can start it.
			proof := signedApproval(t, key, operatorproof.Action{
				Version: 1, Action: "approve", ID: review.ID, ReviewDigest: review.ReviewDigest,
				Timestamp: time.Now().Unix(), Nonce: strings.Repeat("a", 32), Operator: "root",
			})
			for _, got := range []int{
				callRestoreRequest(server, http.MethodPost, path+"/approve", remotePeer, assistant.Key, proof).Code,
				callRestoreRequest(server, http.MethodPost, path+"/approve", loopbackPeer, "", `{}`).Code,
			} {
				if got != http.StatusForbidden {
					t.Errorf("approval without the operator = %d", got)
				}
			}
			if _, err := os.Lstat(target); !os.IsNotExist(err) {
				t.Fatalf("the target was touched before approval: %v", err)
			}

			if tc.change != nil {
				tc.change()
			}
			if tc.restore != nil {
				defer tc.restore() // so that the deferred removal finds it
			}
			if got := callRestoreRequest(server, http.MethodPost, path+"/approve", loopbackPeer, "", proof); got.Code != tc.status {
				t.Fatalf("approval = %d %s, want %d", got.Code, got.Body, tc.status)
			}
			var out string
			for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
				out = callRestoreRequest(server, http.MethodGet, path, remotePeer, assistant.Key, "").Body.String()
				if strings.Contains(out, `"status":"`+tc.state+`"`) || strings.Contains(out, `"status":"failed"`) {
					break
				}
			}
			if !strings.Contains(out, `"status":"`+tc.state+`"`) {
				t.Fatalf("request = %s, want %s", out, tc.state)
			}
			raw, err := os.ReadFile(filepath.Join(target, "example.txt"))
			if tc.state == "completed" && string(raw) != "known backup content" || tc.state != "completed" && !os.IsNotExist(err) {
				t.Errorf("target has %q, %v", raw, err)
			}
		})
	}
}
