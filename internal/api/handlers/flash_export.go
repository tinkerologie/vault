package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/engine"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/runner"
	"github.com/tinkerologie/vault/internal/safepath"
)

// FlashExportWriteTimeout bounds a Flash Drive download: the whole item is
// restored into staging before the first byte is sent, then streamed.
const FlashExportWriteTimeout = 30 * time.Minute

// maxFlashExportBody and maxFlashExportPaths bound the request body.
const (
	maxFlashExportBody  = 64 << 10
	maxFlashExportPaths = 1000
)

// flashBootOverwriteCode is the stable error code of a refused restore onto
// the live boot drive.
const flashBootOverwriteCode = "flash_boot_overwrite"
const bootDriveTargetCode = "boot_drive_target"

// FlashExportHandler serves the Flash Drive Backup downloads: the Unraid USB
// Creator compatible ZIP and single files.
type FlashExportHandler struct {
	db       *db.DB
	runner   *runner.Runner
	hostname func() (string, error)
}

// NewFlashExportHandler creates the handler.
func NewFlashExportHandler(database *db.DB, r *runner.Runner) *FlashExportHandler {
	return &FlashExportHandler{db: database, runner: r, hostname: os.Hostname}
}

type flashExportRequest struct {
	Item             string   `json:"item"`
	DisableAutostart *bool    `json:"disable_autostart"`
	Passphrase       string   `json:"passphrase"`
	Paths            []string `json:"paths"`
	Path             string   `json:"path"`
}

// FlashZIP streams a Flash Drive Restore Point as an Unraid USB Creator
// compatible ZIP: root-relative entries for a full-drive backup, config/...
// entries for a config-only one. disable_autostart (default true) sets
// startArray="no" in the ZIP's config/disk.cfg; the stored Restore Point is
// never changed. paths optionally limits the ZIP to chosen entries.
//
//	POST /api/v1/restore-points/{id}/flash-zip
func (h *FlashExportHandler) FlashZIP(w http.ResponseWriter, r *http.Request) {
	rp, req, ok := h.parse(w, r)
	if !ok {
		return
	}
	if req.Path != "" {
		respondError(w, http.StatusBadRequest, "use paths to choose entries for a ZIP")
		return
	}
	paths, err := cleanFlashPaths(req.Paths)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	export, ok := h.stage(w, r, rp, req, paths)
	if !ok {
		return
	}
	defer export.Cleanup()
	if !holdsAFile(export.Dir) {
		respondError(w, http.StatusNotFound, "none of the chosen entries are in this Restore Point")
		return
	}
	host, _ := h.hostname()
	name := flash.ExportFileName(host, export.Options, rp.CreatedAt.Local())
	setDownloadHeaders(w, "application/zip", name)
	w.WriteHeader(http.StatusOK)
	if _, err := flash.WriteZIP(r.Context(), w, export.Dir); err != nil {
		// Headers are gone: the client sees a truncated download.
		log.Printf("api: flash ZIP export of restore point %d stopped: %v", rp.ID, err)
	}
}

// FlashFile streams one file of a Flash Drive Restore Point. path is
// archive-relative, as the restore file picker lists it. config/disk.cfg
// gets the same startArray safeguard as the ZIP.
//
//	POST /api/v1/restore-points/{id}/flash-file
func (h *FlashExportHandler) FlashFile(w http.ResponseWriter, r *http.Request) {
	rp, req, ok := h.parse(w, r)
	if !ok {
		return
	}
	if len(req.Paths) > 0 {
		respondError(w, http.StatusBadRequest, "use path to choose one file")
		return
	}
	paths, err := cleanFlashPaths([]string{req.Path})
	if err != nil || len(paths) != 1 || paths[0] == "." {
		respondError(w, http.StatusBadRequest, "path must name one file in the backup")
		return
	}
	export, ok := h.stage(w, r, rp, req, paths)
	if !ok {
		return
	}
	defer export.Cleanup()
	rel := export.Options.ArchivePrefix() + paths[0]
	root, err := os.OpenRoot(export.Dir)
	if err != nil {
		respondError(w, http.StatusNotFound, "that file is not in this Restore Point")
		return
	}
	defer root.Close()
	info, err := root.Lstat(rel)
	if err != nil || !info.Mode().IsRegular() {
		respondError(w, http.StatusNotFound, "that file is not in this Restore Point")
		return
	}
	f, err := root.Open(rel)
	if err != nil {
		respondInternalError(w, err)
		return
	}
	defer f.Close()
	setDownloadHeaders(w, "application/octet-stream", path.Base(rel))
	w.Header().Set("Content-Length", fmt.Sprint(info.Size()))
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, f); err != nil {
		log.Printf("api: flash file download from restore point %d stopped: %v", rp.ID, err)
	}
}

// parse reads the Restore Point and the bounded, strict request body.
func (h *FlashExportHandler) parse(w http.ResponseWriter, r *http.Request) (db.RestorePoint, flashExportRequest, bool) {
	var req flashExportRequest
	id, ok := parseID(w, r, "id")
	if !ok {
		return db.RestorePoint{}, req, false
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, maxFlashExportBody+1))
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&req)
	if err == nil {
		err = decoder.Decode(new(json.RawMessage))
		if errors.Is(err, io.EOF) {
			err = nil
		} else if err == nil {
			err = errors.New("trailing data")
		}
	} else if errors.Is(err, io.EOF) {
		err = nil
	}
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return db.RestorePoint{}, req, false
	}
	if len(req.Paths) > maxFlashExportPaths {
		respondError(w, http.StatusBadRequest, fmt.Sprintf("choose at most %d entries", maxFlashExportPaths))
		return db.RestorePoint{}, req, false
	}
	rp, err := h.db.GetRestorePoint(id)
	if errors.Is(err, db.ErrNotFound) {
		respondError(w, http.StatusNotFound, "restore point not found")
		return db.RestorePoint{}, req, false
	}
	if err != nil {
		respondInternalError(w, err)
		return db.RestorePoint{}, req, false
	}
	item, status, msg := h.flashItem(rp, strings.TrimSpace(req.Item))
	if status != 0 {
		respondError(w, status, msg)
		return db.RestorePoint{}, req, false
	}
	req.Item = item
	return rp, req, true
}

// flashItem picks the Flash Drive item: the named one, or the only one.
func (h *FlashExportHandler) flashItem(rp db.RestorePoint, named string) (string, int, string) {
	var candidates []string
	if named != "" {
		candidates = []string{named}
	} else {
		seen := map[string]bool{}
		members, _ := rp.BackedUpItems()
		for name := range members {
			seen[name] = true
		}
		if items, err := h.db.GetJobItems(rp.JobID); err == nil {
			for _, it := range items {
				seen[it.ItemName] = true
			}
		}
		for name := range seen {
			candidates = append(candidates, name)
		}
		sort.Strings(candidates)
	}
	var found []string
	lacks := rp.Lacks()
	for _, name := range candidates {
		if lacks(name) {
			continue
		}
		_, ok, err := h.runner.FlashRestorePoint(rp, name, "folder")
		if err != nil {
			return "", http.StatusInternalServerError, "internal server error"
		}
		if ok {
			found = append(found, name)
		}
	}
	switch {
	case len(found) == 1:
		return found[0], 0, ""
	case named != "":
		return "", http.StatusBadRequest, runner.ErrNotFlashBackup.Error()
	case len(found) == 0:
		return "", http.StatusNotFound, "this Restore Point holds no Flash Drive Backup"
	default:
		return "", http.StatusBadRequest, "this Restore Point holds more than one Flash Drive Backup; choose one with item"
	}
}

// stage restores the item into private staging, answering the error itself.
func (h *FlashExportHandler) stage(w http.ResponseWriter, r *http.Request, rp db.RestorePoint, req flashExportRequest, paths []string) (runner.FlashExport, bool) {
	keep := req.DisableAutostart != nil && !*req.DisableAutostart
	export, err := h.runner.StageFlashExport(r.Context(), rp, req.Item, req.Passphrase, paths, keep)
	switch {
	case err == nil:
		return export, true
	case errors.Is(err, runner.ErrRunnerBusy):
		respondError(w, http.StatusConflict, err.Error())
	case errors.Is(err, runner.ErrRunnerDraining):
		respondError(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, runner.ErrNotFlashBackup):
		respondError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, engine.ErrEntriesMissing):
		respondError(w, http.StatusNotFound, "one or more of the chosen files are not in this Restore Point")
	case respondDedupLocked(w, err), respondContentsError(w, rp.ID, err):
	case errors.Is(err, context.Canceled):
		log.Printf("api: flash export of restore point %d cancelled by the client", rp.ID)
	default:
		log.Printf("api: flash export of restore point %d failed: %v", rp.ID, err)
		respondError(w, http.StatusInternalServerError, "the Flash Drive Backup could not be prepared for download; check the Vault log and that the Backup Passphrase is set if the Job is encrypted")
	}
	return runner.FlashExport{}, false
}

// respondContentsError answers a backup on Proxmox Backup Server that cannot be
// read: 410 when it is gone, 503 for another problem. It is false for any other
// error.
func respondContentsError(w http.ResponseWriter, pointID int64, err error) bool {
	problem, ok := errors.AsType[*runner.ContentsError](err)
	if !ok {
		return false
	}
	log.Printf("api: restore point %d: reading its contents: %v", pointID, problem) // #nosec G706 //nolint:gosec // IDs are validated int64s, the text is redacted
	status := http.StatusServiceUnavailable
	if problem.Gone {
		status = http.StatusGone
	}
	respondError(w, status, problem.Error())
	return true
}

// cleanFlashPaths validates archive-relative entry paths from the client.
func cleanFlashPaths(paths []string) ([]string, error) {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimPrefix(p, "/")
		if err := safepath.RejectControlChars(p); err != nil {
			return nil, fmt.Errorf("invalid path: %w", err)
		}
		rel, err := safepath.NormalizeEntry(p, true)
		if err != nil {
			return nil, fmt.Errorf("invalid path %q: %w", p, err)
		}
		out = append(out, path.Clean(filepath.ToSlash(rel)))
	}
	return out, nil
}

func setDownloadHeaders(w http.ResponseWriter, contentType, name string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

// respondFlashRestoreError answers a restore the boot-drive boundary refused
// with 409 and a stable code (flash_boot_overwrite for a Flash Drive Backup,
// boot_drive_target for any folder over /boot or /boot/config), and anything
// else as an internal error.
func respondFlashRestoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, flash.ErrBootOverwrite):
		respondJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": flashBootOverwriteCode})
	case errors.Is(err, flash.ErrBootDriveRoot):
		respondJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": bootDriveTargetCode})
	default:
		respondInternalError(w, err)
	}
}

// holdsAFile reports whether the staged tree has at least one regular file,
// so a selection the Restore Point does not hold is a 404, not an empty ZIP.
func holdsAFile(dir string) bool {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false
	}
	defer root.Close()
	found := false
	_ = fs.WalkDir(root.FS(), ".", func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}
