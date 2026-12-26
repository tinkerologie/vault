package runner

import (
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

// TestWarnPluginInstallerOnly covers #1025: a plugin without a configuration
// folder is a warning in the run log, looked up by its ID when it has one.
func TestWarnPluginInstallerOnly(t *testing.T) {
	r, d := newTestRunner(t)
	jobID := d458Seed(t, d, "", d458Job{job: db.Job{}, items: []db.JobItem{d458FolderItem(t, "f")}})
	runID, err := d.CreateJobRun(db.JobRun{JobID: jobID, Status: "running", BackupType: "full"})
	if err != nil {
		t.Fatal(err)
	}
	orig := pluginInstallerOnly
	t.Cleanup(func() { pluginInstallerOnly = orig })
	pluginInstallerOnly = func(name string) (string, bool) { return "/plugins/" + name, name != "with-config" }

	r.warnPluginInstallerOnly(runID, db.JobItem{ItemType: "plugin", ItemName: "with-config"})
	r.warnPluginInstallerOnly(runID, db.JobItem{ItemType: "plugin", ItemName: "Shown name", ItemID: "by-id"})

	entries, err := d.ListRunLogEntries(t.Context(), runID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Level != "warn" || !strings.Contains(entries[0].Message, "Shown name has no configuration folder (/plugins/by-id)") {
		t.Errorf("run log = %+v, want one warning naming the plugin and folder", entries)
	}
}
