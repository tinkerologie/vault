package tempdir

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
)

// drillRefusedRoots are locations a Restore Drill never stages in (#793,
// ADR 0016): the flash drive, and user shares, which go through shfs onto the
// array or a pool the operator did not pick for scratch data.
var drillRefusedRoots = []string{"/boot", "/mnt/user", "/mnt/user0"}

// DrillStagingProblem returns why path cannot hold Restore Drill staging, or
// "" when it can. It checks the path as written and as its links resolve.
func DrillStagingProblem(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	forms := []string{filepath.Clean(path)}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		forms = append(forms, resolved)
	}
	for _, p := range forms {
		for _, root := range drillRefusedRoots {
			if p == root || strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/") {
				return fmt.Sprintf("Restore Drills never stage under %s; choose a directory on a cache pool or disk (/mnt/<pool>/...)", root)
			}
		}
	}
	return ""
}

// DrillDir is a Restore Drill's private staging directory.
type DrillDir struct {
	// Path is the directory's real path, with no link in it.
	Path string
	// Cleanup removes the directory. It removes the entry Vault created in the
	// .vault-stage it pinned, so a later swap of Path cannot redirect it.
	Cleanup func()
	// Intact reports an error when Path no longer names the directory Vault
	// created: a component was swapped for a link, or the directory replaced.
	Intact func() error
}

// CreateDrillDir creates a mode-0700 Restore Drill staging directory in the
// staging override or a cache pool, never in the system temp directory, on
// the flash drive or under a user share. Each .vault-stage it uses must be
// owned by root or this process and writable by nobody else, so no other
// user can swap entries in it. ReapDrillDirs removes what a crash left.
func CreateDrillDir(override string) (DrillDir, error) {
	var bases, refused []string
	if override != "" {
		if problem := DrillStagingProblem(override); problem != "" {
			log.Printf("tempdir: not staging a Restore Drill in %s: %s", override, problem)
			refused = append(refused, override+": "+problem)
		} else {
			bases = append(bases, override)
		}
	}
	for _, base := range rankCandidatesByFreeSpace(cachePaths()) {
		if DrillStagingProblem(base) == "" {
			bases = append(bases, base)
		}
	}
	for _, base := range bases {
		dir, err := createDrillDirIn(base)
		if err == nil {
			return dir, nil
		}
		log.Printf("tempdir: Restore Drill staging in %s unusable: %v", base, err)
		refused = append(refused, err.Error())
	}
	if len(refused) > 0 {
		// Say which staging was refused and why: a .vault-stage another
		// user can change is refused, and the operator must see that.
		return DrillDir{}, fmt.Errorf("%w (refused: %s)", ErrNoDrillStaging, strings.Join(refused, "; "))
	}
	return DrillDir{}, ErrNoDrillStaging
}

func createDrillDirIn(base string) (DrillDir, error) {
	info, err := os.Stat(base)
	if err != nil || !info.IsDir() {
		return DrillDir{}, fmt.Errorf("%s is not a directory", base)
	}
	stageBase := filepath.Join(base, StageDirName)
	if err := ensureStageDir(stageBase); err != nil {
		return DrillDir{}, err
	}
	resolved, err := filepath.EvalSymlinks(stageBase)
	if err != nil {
		return DrillDir{}, fmt.Errorf("resolving %s: %w", stageBase, err)
	}
	if problem := DrillStagingProblem(resolved); problem != "" {
		return DrillDir{}, errors.New(problem)
	}
	if err := checkPrivateDir(resolved, false); err != nil {
		return DrillDir{}, err
	}
	stageRoot, err := os.OpenRoot(resolved)
	if err != nil {
		return DrillDir{}, fmt.Errorf("opening %s: %w", resolved, err)
	}
	// The .vault-stage just checked is the one the root holds.
	if held, err := stageRoot.Stat("."); err != nil || !sameDir(held, resolved) {
		_ = stageRoot.Close()
		return DrillDir{}, fmt.Errorf("%s changed while it was opened", resolved)
	}
	name, err := mkdirPinnedTemp(resolved, drillPrefix+"*")
	if err != nil {
		_ = stageRoot.Close()
		return DrillDir{}, fmt.Errorf("creating staging directory in %s: %w", resolved, err)
	}
	created, err := stageRoot.Lstat(name)
	if err != nil || !created.IsDir() {
		_ = stageRoot.RemoveAll(name)
		_ = stageRoot.Close()
		return DrillDir{}, fmt.Errorf("inspecting the new drill directory: %w", err)
	}
	dir := filepath.Join(resolved, name)
	if err := checkPrivateDir(dir, true); err != nil {
		_ = stageRoot.RemoveAll(name)
		_ = stageRoot.Close()
		return DrillDir{}, err
	}
	removed := false
	return DrillDir{
		Path: dir,
		Cleanup: func() {
			if removed {
				return
			}
			removed = true
			if err := stageRoot.RemoveAll(name); err != nil {
				log.Printf("tempdir: warning: failed to remove Restore Drill staging %s: %v", dir, err)
			}
			_ = stageRoot.Close()
			pruneEmpty(resolved)
		},
		Intact: func() error {
			now, err := stageRoot.Lstat(name)
			if err != nil {
				return fmt.Errorf("the drill staging directory is gone: %w", err)
			}
			if !now.IsDir() || !os.SameFile(now, created) {
				return errors.New("the drill staging directory was replaced")
			}
			// The path must still lead, with no link, to the directory the
			// root holds.
			if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
				return errors.New("a link now leads the drill staging path elsewhere")
			}
			if at, err := os.Lstat(dir); err != nil || !os.SameFile(at, created) {
				return errors.New("the drill staging path no longer names its directory")
			}
			return nil
		},
	}, nil
}

// checkPrivateDir refuses a directory that another user could change: it
// must be owned by root or this process and writable by nobody else. When
// exact is set the mode must also be 0700.
func checkPrivateDir(path string, exact bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspecting %s: %w", path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("refusing %s: it is not a real directory", path)
	}
	if uid, ok := ownerUID(info); ok && uid != 0 && uid != os.Geteuid() {
		return fmt.Errorf("refusing %s: it is owned by uid %d", path, uid)
	}
	perm := info.Mode().Perm()
	if perm&0o022 != 0 {
		return fmt.Errorf("refusing %s: other users can write to it (mode %04o)", path, perm)
	}
	if exact && perm != 0o700 {
		return fmt.Errorf("refusing %s: mode %04o, want 0700", path, perm)
	}
	return nil
}

func sameDir(info fs.FileInfo, path string) bool {
	at, err := os.Lstat(path)
	return err == nil && os.SameFile(info, at)
}
