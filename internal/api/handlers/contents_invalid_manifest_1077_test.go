package handlers

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// An item whose manifest ID cannot be read may be deduplicated, so the picker
// must not offer whatever classic files lie beside it (#1077).
func TestRestorePointContentsRefusesInvalidManifestID(t *testing.T) {
	t.Parallel()
	h, itemDir, _, jobID, fullID := classicContainerPoint(t, "plex")
	writeJSONFile(t, filepath.Join(itemDir, "volumes.json"), []volumeManifestFixture{
		{Destination: "/config", BackedUp: true, Archive: "volume_0.tar"},
	})
	writeVolumeIndex(t, itemDir, "volume_0.tar", "settings.yml")
	full, err := h.db.GetRestorePoint(fullID)
	if err != nil {
		t.Fatal(err)
	}
	point := func(backupType, metadata string, parent int64) int64 {
		t.Helper()
		id, err := h.db.CreateRestorePoint(db.RestorePoint{
			JobRunID: full.JobRunID, JobID: jobID, BackupType: backupType,
			StoragePath: full.StoragePath, Metadata: metadata, ParentRestorePointID: parent,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	const invalid = `{"item_manifests":{"plex":"not-an-id"}}`
	badFull := point("full", invalid, 0)

	for name, id := range map[string]int64{
		"full":               badFull,
		"newest chain step":  point("incremental", invalid, fullID),
		"earlier chain step": point("incremental", "{}", badFull),
	} {
		w := browseContentsAt(t, h, "/contents?item=plex", jobID, id)
		if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "settings.yml") {
			t.Errorf("%s = %d %s, want 404 without classic files", name, w.Code, w.Body.String())
		}
	}
}
