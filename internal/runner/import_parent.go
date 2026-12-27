package runner

import (
	"errors"
	"fmt"
	"log"
	"path"
	"path/filepath"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/safepath"
	"github.com/tinkerologie/vault/internal/storage"
)

// importChains works out the parent of a classic incremental or differential
// whose manifest does not name it (#1018): Vault wrote no parent_storage_path
// up to v2026.12.00. Those releases took the Job's newest Restore Point as the
// parent of an incremental, and its newest full as that of a differential, so
// the run folders of the Job directory tell which it was. All of them count,
// not only the submitted ones: a step that is not imported leaves a gap, and
// linking over it would restore wrong data.
type importChains struct {
	adapter storage.Adapter
	unseal  manifestUnsealer
	// verified holds the steps whose manifest the import has read already.
	verified map[string]chainStep
	dirs     map[string]*jobDirSteps
	answers  map[string]string
}

// chainStep is what one run folder's manifest says about its place in a chain.
type chainStep struct {
	path       string
	jobName    string
	backupType string
	createdAt  time.Time // zero when the manifest does not tell
	runID      float64
	needsGuess bool // a classic, dependent step that names no parent
}

// jobDirSteps is the content of one Job directory.
type jobDirSteps struct {
	steps []chainStep
	// unknown lists the run folders that hold data Vault cannot place.
	unknown []string
	err     error
}

func newChainStep(storagePath string, m map[string]any) chainStep {
	s := chainStep{path: storagePath}
	s.jobName, _ = m["job_name"].(string)
	s.backupType, _ = m["backup_type"].(string)
	if s.backupType == "" {
		s.backupType = "full"
	}
	s.runID, _ = m["run_id"].(float64)
	if v, ok := m["created_at"].(string); ok {
		s.createdAt, _ = time.Parse(time.RFC3339, v)
	}
	_, named := m["parent_storage_path"]
	s.needsGuess = !named && s.backupType != "full" && importedManifestHasClassicItems(m, db.SidecarItemManifests(m))
	return s
}

// before orders steps as the Restore Points were created. Steps that finished
// in the same second are told apart by their run.
func (s chainStep) before(o chainStep) bool {
	if !s.createdAt.Equal(o.createdAt) {
		return s.createdAt.Before(o.createdAt)
	}
	return s.runID < o.runID
}

func (c *importChains) note(storagePath string, manifest map[string]any) {
	if c.verified == nil {
		c.verified = map[string]chainStep{}
	}
	c.verified[storagePath] = newChainStep(storagePath, manifest)
}

// parentOf returns the storage path of the parent of the backup at
// storagePath, whether or not that parent is imported. It returns "" when the
// backup needs none, names one itself, or when its parent is not certain,
// which it logs.
func (c *importChains) parentOf(storagePath string) string {
	if parent, done := c.answers[storagePath]; done {
		return parent
	}
	parent, err := c.infer(storagePath)
	if err != nil {
		log.Printf("runner: import: %q names no parent backup and is left without one: %v", storagePath, err)
	}
	if c.answers == nil {
		c.answers = map[string]string{}
	}
	c.answers[storagePath] = parent
	return parent
}

func (c *importChains) infer(storagePath string) (string, error) {
	if s, ok := c.verified[storagePath]; ok && !s.needsGuess {
		return "", nil
	}
	dir := c.jobDir(path.Dir(storagePath))
	if dir.err != nil {
		return "", dir.err
	}
	var child chainStep
	for _, s := range dir.steps {
		if s.path == storagePath {
			child = s
		}
	}
	if child.path == "" {
		return "", errors.New("its manifest cannot be read or has no date")
	}
	if !child.needsGuess {
		return "", nil
	}
	var parent chainStep
	for _, s := range dir.steps {
		if s.path == child.path || s.jobName != child.jobName || (child.backupType == "differential" && s.backupType != "full") {
			continue
		}
		if s.createdAt.Equal(child.createdAt) && s.runID == child.runID {
			return "", fmt.Errorf("%q has the same date", s.path)
		}
		if s.before(child) && (parent.path == "" || parent.before(s)) {
			parent = s
		}
	}
	if parent.path == "" {
		return "", errors.New("no backup it can depend on is on the Destination")
	}
	for _, u := range dir.unknown {
		if mayLieBetween(u, parent.path, child.path) {
			return "", fmt.Errorf("it may depend on %q, which cannot be read", u)
		}
	}
	return parent.path, nil
}

// clockSlack is how far apart two run folder names must be to tell which backup
// came first. The names are in the local time of the server that wrote them,
// which goes back by up to two hours when daylight saving time ends.
const clockSlack = 3 * time.Hour

// mayLieBetween reports whether the unreadable run folder u can be a backup
// made after parent and before child. Only the folder names can tell.
func mayLieBetween(u, parent, child string) bool {
	at, _, dated := RunFolderOrder(u)
	if !dated {
		return true
	}
	if t, _, ok := RunFolderOrder(parent); ok && at.Before(t.Add(-clockSlack)) {
		return false
	}
	if t, _, ok := RunFolderOrder(child); ok && at.After(t.Add(clockSlack)) {
		return false
	}
	return true
}

// jobDir reads the run folders of a Job directory, once.
func (c *importChains) jobDir(dir string) *jobDirSteps {
	if d, ok := c.dirs[dir]; ok {
		return d
	}
	d := &jobDirSteps{}
	if c.dirs == nil {
		c.dirs = map[string]*jobDirSteps{}
	}
	c.dirs[dir] = d
	entries, err := c.adapter.List(dir)
	if err != nil {
		d.err = fmt.Errorf("list %q: %w", dir, err)
		return d
	}
	for _, e := range entries {
		if !e.IsDir {
			continue
		}
		runPath, err := safepath.NormalizeRestorePointPath(filepath.ToSlash(e.Path))
		if err != nil {
			continue
		}
		step, ok := c.verified[runPath]
		if !ok {
			manifest, _, err := readRunManifest(c.adapter, runPath, c.unseal)
			if err != nil {
				if c.mayBeBackup(runPath, err) {
					d.unknown = append(d.unknown, runPath)
				}
				continue
			}
			step = newChainStep(runPath, manifest)
		}
		if step.createdAt.IsZero() {
			d.unknown = append(d.unknown, runPath)
			continue
		}
		d.steps = append(d.steps, step)
	}
	return d
}

// mayBeBackup reports whether a folder whose manifest cannot be used, because
// of err, can still be a backup. Vault dates every run folder, and a run that
// recorded a Restore Point always left files, even when writing its manifest
// failed.
func (c *importChains) mayBeBackup(runPath string, err error) bool {
	if !errors.Is(err, errManifestInvalid) {
		return true
	}
	if _, _, dated := RunFolderOrder(runPath); !dated {
		return false
	}
	files := 0
	walkErr := walkStorage(c.adapter, runPath, func(string, int64) { files++ })
	return walkErr != nil || files > 0
}
