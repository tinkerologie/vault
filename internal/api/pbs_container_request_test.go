package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/operatorproof"
	"github.com/tinkerologie/vault/internal/pbs"
	"github.com/tinkerologie/vault/internal/pbs/pbstest"
	"github.com/tinkerologie/vault/internal/pbsdest"
)

func TestContainerRestoreRequestForPBS(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypted=%t", encrypted), func(t *testing.T) { containerRestoreRequestForPBS(t, pbstest.New(t), encrypted) })
	}
}

func TestLiveContainerRestoreRequestForPBS(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypted=%t", encrypted), func(t *testing.T) { containerRestoreRequestForPBS(t, livePBS(t), encrypted) })
	}
}

// An AI agent's Restore Request for a container on PBS shows the operator what it
// does, runs only after approval, and only with the reviewed content (#1124).
func containerRestoreRequestForPBS(t *testing.T, pbsServer *pbstest.Server, encrypted bool) {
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
	ref := pbs.Ref{Group: pbs.Group{Type: "host", ID: "container-1a2b3c4d-job-1"}, Time: time.Now().Unix() - 1000}
	const plain = `{"Name":"/web","Config":{"Image":"fixture/web:backup","Env":["PRIVATE_TOKEN=fixture-do-not-disclose"]},"State":{"Running":true},` +
		`"Mounts":[{"Type":"bind","Source":"/mnt/user/appdata/web/config","Destination":"/config"}],"HostConfig":{"Binds":["/mnt/user/appdata/web/config:/config"]}}`
	const volumes = `[{"index":0,"source":"/mnt/user/appdata/web/config","destination":"/config","backed_up":true,"archive":"volume_0.tar"}]`
	var stored int64 // what the archive takes, as a Backup Run records it
	store := func(inspect, content string) {
		t.Helper()
		b, err := dest.Client.StartBackup(t.Context(), ref)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		stats, err := b.AddArchive(t.Context(), "container-web", func(_ context.Context, w *pbs.TreeWriter) error {
			for _, e := range [][2]string{{".", ""}, {"config.json", inspect}, {"image.tar", "fixture image"}, {"volume_0", ""}, {"volume_0/settings.txt", content}, {"volumes.json", volumes}} {
				entry := pbs.Entry{Path: e[0], Mode: 0o600, UID: uint32(os.Getuid()), GID: uint32(os.Getgid()), Size: int64(len(e[1]))}
				if e[1] == "" {
					entry.Mode = fs.ModeDir | 0o755
				}
				if err := w.Add(entry, strings.NewReader(e[1])); err != nil {
					return err
				}
			}
			return nil
		})
		stored = stats.Size
		if err == nil {
			err = b.Commit(t.Context())
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	forget := func() { _ = dest.Client.Forget(context.Background(), ref) }

	for name, tc := range map[string]struct {
		inspect string
		change  func() // between the review and the approval
		status  int    // of the approval, 0 when the request is not eligible
	}{
		"approved":        {inspect: plain, status: http.StatusAccepted},
		"other content":   {inspect: plain, change: func() { forget(); store(plain, "changed after review") }, status: http.StatusGone},
		"deleted":         {inspect: plain, change: forget, status: http.StatusGone},
		"privileged":      {inspect: strings.Replace(plain, `"HostConfig":{`, `"HostConfig":{"Privileged":true,`, 1)},
		"no usable setup": {inspect: "not JSON"},
	} {
		t.Run(name, func(t *testing.T) {
			store(tc.inspect, "known backup content")
			defer forget()
			database := testDB(t)
			key := [32]byte{18}
			server := NewServer(database, ServerConfig{OperatorProof: operatorproof.New(key, nil)})
			defer func() { _ = server.Runner().Drain(context.Background()) }()
			calls := fakeContainerRestoreDaemon(t)
			job, _, _ := containerRequestFixture(t, database, "", false)
			id, err := database.CreateStorageDestination(db.StorageDestination{Name: "Backup Server", Type: "pbs", Config: string(config)})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := database.Exec("UPDATE jobs SET storage_dest_id = ? WHERE id = ?", id, job); err != nil {
				t.Fatal(err)
			}
			metadata, _ := json.Marshal(map[string]any{
				"encryption": protection,
				"item_sizes": map[string]int{"web": 20}, "item_types": map[string]string{"web": "container"}, "imported": name == "privileged",
				"pbs": db.PBSSnapshot{
					Version: 1, ServerID: "container-1a2b3c4d", ServerName: "request", BackupType: "host", BackupID: ref.ID, BackupTime: ref.Time, KeyFingerprint: fingerprint,
					Items: []db.PBSItem{{Name: "web", Type: "container", Archive: "container-web", Size: stored}},
				},
			})
			point := evidencePoint(t, database, job, 0, "full", "", string(metadata))
			assistant := issueAssistantKey(t, server, "Restore assistant")
			grantRestoreRequests(t, server, assistant.ID, true)
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(root, "alternate")
			path, review := submitContainerFixture(t, server, assistant.Key, job, point, target)

			if tc.status == 0 {
				if review.Eligible {
					t.Errorf("the request is eligible: %+v", review)
				}
				if got := postContainerAction(t, server, key, path, "approve", review, "", "1"); got.Code != http.StatusBadRequest {
					t.Errorf("approval = %d %s", got.Code, got.Body)
				}
			} else {
				if !review.Eligible || review.RequiresPassphrase || review.Container == nil || len(review.Container.Volumes) != 1 ||
					review.Container.Volumes[0].Target != filepath.Join(target, "config") || !slices.Contains(review.Effects, "load_saved_image") {
					t.Fatalf("review = %+v", review)
				}
				if tc.change != nil {
					tc.change()
				}
				if got := callRestoreRequest(server, http.MethodPost, path+"/approve", loopbackPeer, "", `{}`); got.Code != http.StatusForbidden {
					t.Errorf("approval without the operator = %d", got.Code)
				}
				if got := postContainerAction(t, server, key, path, "approve", review, "", "2"); got.Code != tc.status {
					t.Fatalf("approval = %d %s, want %d", got.Code, got.Body, tc.status)
				}
			}
			raw, readErr := os.ReadFile(filepath.Join(target, "config/settings.txt"))
			if tc.status != http.StatusAccepted {
				if len(calls()) != 0 || !os.IsNotExist(readErr) {
					t.Errorf("a refused request changed the server: %v, %q", calls(), raw)
				}
				return
			}
			result := waitForContainerRestore(t, server, path, assistant.Key)
			raw, readErr = os.ReadFile(filepath.Join(target, "config/settings.txt"))
			if result.Status != "completed" || readErr != nil || string(raw) != "known backup content" {
				t.Errorf("request = %+v, target has %q, %v", result, raw, readErr)
			}
			if want := []string{"image_load", "stop", "remove", "create", "start"}; !slices.Equal(calls(), want) {
				t.Errorf("Docker calls = %v", calls())
			}
		})
	}
}
