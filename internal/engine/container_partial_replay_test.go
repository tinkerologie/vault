package engine

import (
	"strings"
	"testing"

	"github.com/moby/moby/client"
)

// A file-picker restore of a live MongoDB backup never replays the dump: a
// mongorestore --drop would rewrite the whole database, including data the
// operator left unselected. The dump is preserved for manual replay instead.
func TestPartialRestoreNeverReplaysTheDump(t *testing.T) {
	t.Parallel()

	archive := mongoArchiveFixture(2)
	env := []string{"MONGO_INITDB_ROOT_USERNAME=admin", "MONGO_INITDB_ROOT_PASSWORD=" + mongoSecret792}
	fx := restoreWithDump792(t, "mongo:7", env, MongoDumpFile, archive, DatabaseDumpMeta{Kind: DatabaseMongoDB, Validated: true, Oplog: true}, true)
	f, _ := newRestoreDaemon458()
	rec := installRoutedExec(f, func(o client.ExecCreateOptions) execScript {
		if cmdHas(o, "vault-ready") {
			return execOut("vault-ready\n")
		}
		return execOut("")
	})
	var saved string
	progress := func(_ string, _ int, msg string) {
		if after, ok := strings.CutPrefix(msg, "database dump saved to "); ok {
			saved = after
		}
	}
	item := BackupItem{Name: "mongo", Settings: map[string]any{"restore_file_paths": []any{"/config/a.txt"}}}
	if err := (&ContainerHandler{cli: f}).Restore(sameServerRestore(t), item, fx.sourceDir, progress); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if restores := rec.find("mongorestore"); len(restores) != 0 {
		t.Fatalf("a partial restore replayed the dump: %+v", restores)
	}
	if saved == "" {
		t.Fatal("the dump was neither replayed nor preserved")
	}
}

func TestPartialFileRestore(t *testing.T) {
	t.Parallel()

	if partialFileRestore(BackupItem{}) {
		t.Error("a whole-item restore counted as partial")
	}
	if !partialFileRestore(BackupItem{Settings: map[string]any{"restore_file_paths": []any{"/data/x"}}}) {
		t.Error("a file-picker restore did not count as partial")
	}
}
