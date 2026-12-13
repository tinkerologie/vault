package api

import (
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// TestRestoreRequestRefusesFlashDriveBootOverwrite covers the Assistant Key
// entry point (REST and the MCP tools share the same service): a Flash Drive
// Restore Point, legacy or scoped, can never be approved back onto /boot.
func TestRestoreRequestRefusesFlashDriveBootOverwrite(t *testing.T) {
	d := testDB(t)
	srv := NewServer(d, ServerConfig{})
	key := issueAssistantKey(t, srv, "Flash assistant")
	grantRestoreRequests(t, srv, key.ID, true)
	job, point, _, _ := requestFolderFixture(t, d)
	items, err := d.GetJobItems(job)
	items = requireFixture(t, items, err)
	// Legacy Flash Drive item: the preset alone marks it.
	if err := d.UpdateJobItemSettings(items[0].ID, `{"path":"/boot","preset":"flash"}`); err != nil {
		t.Fatal(err)
	}

	original := submitFolderRequest(t, srv, key.Key, job, point, "")
	if original.Eligible || !slices.Contains(original.Reasons, "flash_boot_overwrite") {
		t.Fatalf("in-place flash request: eligible=%v reasons=%v", original.Eligible, original.Reasons)
	}

	for _, dest := range []string{"/boot", "/boot/", "/boot/config/plugins/x", "/mnt/../boot/config", "//boot"} {
		body := fmt.Sprintf(`{"job_id":%d,"restore_point_id":%d,"item_name":"archive","write_mode":"merge","destination":%q}`, job, point, dest)
		w := callRestoreRequest(srv, http.MethodPost, restoreRequestsPath, remotePeer, key.Key, body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("alternate %q: %d %s, want 400", dest, w.Code, w.Body)
		}
	}

	staging := filepath.Join(t.TempDir(), "flash-staging")
	alt := submitFolderRequest(t, srv, key.Key, job, point, fmt.Sprintf(`,"destination":%q`, staging))
	if !reflect.DeepEqual(alt.Reasons, []string{}) || !slices.Contains(alt.Warnings, "flash_start_array_disabled") {
		t.Fatalf("staging flash request: reasons=%v warnings=%v", alt.Reasons, alt.Warnings)
	}
}

// TestRestoreRequestPutsConfigScopeUnderConfig checks a config-scope point
// extracts in boot-drive layout at an alternate location.
func TestRestoreRequestPutsConfigScopeUnderConfig(t *testing.T) {
	d := testDB(t)
	srv := NewServer(d, ServerConfig{})
	key := issueAssistantKey(t, srv, "Flash assistant")
	grantRestoreRequests(t, srv, key.ID, true)
	job, _, _, _ := requestFolderFixture(t, d)
	point := evidencePoint(t, d, job, 0, "full", "private-source/full",
		`{"item_sizes":{"archive":20},"item_types":{"archive":"folder"},"flash_items":{"archive":{"flash_scope":"config","include_logs":false}}}`)
	staging := filepath.Join(t.TempDir(), "flash-staging")
	view := submitFolderRequest(t, srv, key.Key, job, point, fmt.Sprintf(`,"destination":%q`, staging))
	w := callRestoreRequest(srv, http.MethodGet, restoreRequestsPath+"/"+view.ID, loopbackPeer, "", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), filepath.Join("flash-staging", "config")) {
		t.Fatalf("operator review of config-scope request: %d %s", w.Code, w.Body)
	}
}

func TestFlashDownloadsAreRefusedOnReplicasAndToAssistants(t *testing.T) {
	for _, path := range []string{"/api/v1/restore-points/1/flash-zip", "/api/v1/restore-points/1/flash-file"} {
		replica := NewServer(testDB(t), ServerConfig{ReadOnly: true})
		if w := serve(replica, boundaryRequest(http.MethodPost, path, loopbackPeer, daemonHost, nil)); w.Code != http.StatusForbidden {
			t.Errorf("replica %s = %d, want 403", path, w.Code)
		}
		srv := NewServer(testDB(t), ServerConfig{})
		key := issueAssistantKey(t, srv, "Flash assistant")
		grantRestoreRequests(t, srv, key.ID, true)
		if w := serve(srv, boundaryRequest(http.MethodPost, path, loopbackPeer, daemonHost, map[string]string{"X-API-Key": key.Key})); w.Code != http.StatusForbidden {
			t.Errorf("assistant %s = %d, want 403", path, w.Code)
		}
		if w := serve(srv, boundaryRequest(http.MethodPost, path, loopbackPeer, daemonHost, nil)); w.Code != http.StatusNotFound {
			t.Errorf("local operator %s on a missing point = %d, want 404", path, w.Code)
		}
	}
}

// TestMCPRestoreItemRefusesFlashDriveBootOverwrite covers the MCP entry
// point: restore_item on a Flash Drive item prepares an ineligible request
// for the original location and refuses a boot-drive alias.
func TestMCPRestoreItemRefusesFlashDriveBootOverwrite(t *testing.T) {
	d := testDB(t)
	srv := NewServer(d, ServerConfig{})
	t.Cleanup(srv.mcp.Close)
	key := issueAssistantKey(t, srv, "Flash MCP assistant")
	grantRestoreRequests(t, srv, key.ID, true)
	job, point, _, _ := requestFolderFixture(t, d)
	items, err := d.GetJobItems(job)
	items = requireFixture(t, items, err)
	if err := d.UpdateJobItemSettings(items[0].ID, `{"path":"/boot","preset":"flash"}`); err != nil {
		t.Fatal(err)
	}
	client := legacyMCPClient(t, srv, loopbackPeer, key.Key)

	view, toolError, body := legacyMCPRestore(t, client, fmt.Sprintf(`{"job_id":%d,"restore_point_id":%d,"item_type":"folder","item_name":"archive","clean_destination":false}`, job, point))
	if toolError || view.Eligible || !slices.Contains(view.Reasons, "flash_boot_overwrite") {
		t.Fatalf("MCP in-place flash restore: %s", body)
	}
	_, toolError, body = legacyMCPRestore(t, client, fmt.Sprintf(`{"job_id":%d,"restore_point_id":%d,"item_type":"folder","item_name":"archive","clean_destination":false,"destination":"/mnt/../boot/"}`, job, point))
	if !toolError || !strings.Contains(body, "boot drive") {
		t.Fatalf("MCP boot-drive alias was not refused: %s", body)
	}
}

// TestRestoreRequestKeepsOlderFlashPointsOffTheBootDrive is review finding 1
// at the Assistant Key entry points (REST and MCP restore_item): a point whose
// Job item was renamed, removed or replaced by a plain folder at /boot.
func TestRestoreRequestKeepsOlderFlashPointsOffTheBootDrive(t *testing.T) {
	plugin := "/boot/config/plugins/vault-797-review"
	scenarios := []struct {
		name   string
		change string // SQL on the fixture's only Job item
		reason string // expected ineligibility reason for the original location
	}{
		{"replaced by a plain folder at /boot", `UPDATE job_items SET settings = '{"path":"/boot"}'`, "flash_boot_overwrite"},
		{"renamed", `UPDATE job_items SET item_name = 'Boot stick'`, "original_target_unknown"},
		{"deleted", `DELETE FROM job_items`, "original_target_unknown"},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			d := testDB(t)
			srv := NewServer(d, ServerConfig{})
			t.Cleanup(srv.mcp.Close)
			key := issueAssistantKey(t, srv, "Flash review assistant")
			grantRestoreRequests(t, srv, key.ID, true)
			job, point, _, _ := requestFolderFixture(t, d)
			if _, err := d.Exec(sc.change); err != nil {
				t.Fatal(err)
			}

			original := submitFolderRequest(t, srv, key.Key, job, point, "")
			if original.Eligible || !slices.Contains(original.Reasons, sc.reason) {
				t.Errorf("REST original location: eligible=%v reasons=%v, want %s", original.Eligible, original.Reasons, sc.reason)
			}
			body := fmt.Sprintf(`{"job_id":%d,"restore_point_id":%d,"item_name":"archive","write_mode":"merge","destination":%q}`, job, point, plugin)
			if w := callRestoreRequest(srv, http.MethodPost, restoreRequestsPath, remotePeer, key.Key, body); w.Code != http.StatusBadRequest {
				t.Errorf("REST plugin folder on the boot drive = %d %s, want 400", w.Code, w.Body)
			}

			client := legacyMCPClient(t, srv, loopbackPeer, key.Key)
			_, toolError, out := legacyMCPRestore(t, client, fmt.Sprintf(`{"job_id":%d,"restore_point_id":%d,"item_type":"folder","item_name":"archive","clean_destination":false,"destination":%q}`, job, point, plugin))
			if !toolError {
				t.Errorf("MCP plugin folder on the boot drive was accepted: %s", out)
			}
		})
	}
}

// TestRestoreRequestRefusesAPlainFolderOverTheBootDriveRoot: any folder, not
// only a Flash Drive Backup, is kept off /boot and /boot/config.
func TestRestoreRequestRefusesAPlainFolderOverTheBootDriveRoot(t *testing.T) {
	d := testDB(t)
	srv := NewServer(d, ServerConfig{})
	key := issueAssistantKey(t, srv, "Plain folder assistant")
	grantRestoreRequests(t, srv, key.ID, true)
	job, point, _, _ := requestFolderFixture(t, d)
	for _, dest := range []string{"/boot", "/boot/config", "/boot/config/"} {
		body := fmt.Sprintf(`{"job_id":%d,"restore_point_id":%d,"item_name":"archive","write_mode":"merge","destination":%q}`, job, point, dest)
		if w := callRestoreRequest(srv, http.MethodPost, restoreRequestsPath, remotePeer, key.Key, body); w.Code != http.StatusBadRequest {
			t.Errorf("plain folder to %q = %d %s, want 400", dest, w.Code, w.Body)
		}
	}
	if _, err := d.Exec(`UPDATE job_items SET settings = '{"path":"/boot/config"}'`); err != nil {
		t.Fatal(err)
	}
	// A plain folder item at /boot/config counts as the boot drive's config.
	original := submitFolderRequest(t, srv, key.Key, job, point, "")
	if original.Eligible || !slices.Contains(original.Reasons, "flash_boot_overwrite") {
		t.Errorf("plain /boot/config item in place: eligible=%v reasons=%v", original.Eligible, original.Reasons)
	}
	// A folder item whose path holds the boot drive (here /) is refused too.
	d = testDB(t)
	srv = NewServer(d, ServerConfig{})
	key = issueAssistantKey(t, srv, "Root folder assistant")
	grantRestoreRequests(t, srv, key.ID, true)
	job, point, _, _ = requestFolderFixture(t, d)
	if _, err := d.Exec(`UPDATE job_items SET settings = '{"path":"/"}'`); err != nil {
		t.Fatal(err)
	}
	root := submitFolderRequest(t, srv, key.Key, job, point, "")
	if root.Eligible || !slices.Contains(root.Reasons, "boot_drive_target") {
		t.Errorf("folder item at / in place: eligible=%v reasons=%v", root.Eligible, root.Reasons)
	}
}
