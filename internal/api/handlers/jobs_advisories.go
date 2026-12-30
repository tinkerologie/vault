package handlers

import (
	"context"
	"fmt"
	"slices"

	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/deststore"
	"github.com/tinkerologie/vault/internal/flash"
	"github.com/tinkerologie/vault/internal/pbsdest"
	"github.com/tinkerologie/vault/internal/runner"
)

// JobAdvisory is a non-blocking note about a saved Job. Advisories never stop
// a Job from saving or running.
type JobAdvisory struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

// AdvisoryFlashUnencrypted flags a Flash Drive Backup that lands unencrypted.
const AdvisoryFlashUnencrypted = "flash_unencrypted_destination"

// advisoryRestorePointsOnFormerDestination flags Restore Points left on a
// Destination the Job no longer backs up to (#857).
const advisoryRestorePointsOnFormerDestination = "restore_points_on_former_destination"

// restorePointDestination is where some of a Job's Restore Points are stored.
type restorePointDestination struct {
	StorageDestID     int64  `json:"storage_dest_id"`
	StorageDestName   string `json:"storage_dest_name"`
	RestorePointCount int    `json:"restore_point_count"`
}

// restorePointDestinations lists the Destinations holding the Job's Restore
// Points, by Destination id (#857). The Job Editor warns from it when a
// Destination change would leave points behind. A read error yields none.
func restorePointDestinations(database *db.DB, job db.Job) []restorePointDestination {
	counts, err := database.CountJobRestorePointsByDestination(context.Background(), job.ID)
	if err != nil {
		return nil
	}
	out := make([]restorePointDestination, 0, len(counts))
	for destID, n := range counts {
		entry := restorePointDestination{StorageDestID: destID, RestorePointCount: n}
		if dest, err := database.GetStorageDestination(destID); err == nil {
			entry.StorageDestName = dest.Name
		}
		out = append(out, entry)
	}
	slices.SortFunc(out, func(a, b restorePointDestination) int { return int(a.StorageDestID - b.StorageDestID) })
	return out
}

// formerDestinationAdvisories warns once per Destination that still holds
// the Job's Restore Points but is no longer its Primary or a Secondary.
func formerDestinationAdvisories(database *db.DB, job db.Job) []JobAdvisory {
	current := job.AllStorageDestIDs()
	fate := "Vault can still restore from them. This Job has no retention policy, so Vault keeps them there."
	if runner.StaleRetentionApplies(job) {
		fate = "Vault can still restore from them, and this Job's retention policy still applies there. " +
			"After each completed run, Vault deletes the Restore Points there that the policy does not keep."
	}
	var out []JobAdvisory
	for _, rd := range restorePointDestinations(database, job) {
		if slices.Contains(current, rd.StorageDestID) {
			continue
		}
		note := fate
		if dest, err := database.GetStorageDestination(rd.StorageDestID); err == nil && dest.Type == pbsdest.Type && !deststore.AppliesRetention(dest) {
			note = "Vault can still restore from them. Proxmox Backup Server manages the retention there, so Vault deletes none of them."
		}
		name := rd.StorageDestName
		if name == "" {
			name = fmt.Sprintf("Destination %d", rd.StorageDestID)
		}
		what := fmt.Sprintf("%d Restore Points are", rd.RestorePointCount)
		if rd.RestorePointCount == 1 {
			what = "1 Restore Point is"
		}
		out = append(out, JobAdvisory{
			Code:     advisoryRestorePointsOnFormerDestination,
			Severity: "warning",
			Message:  fmt.Sprintf("%s still stored on %s, which this Job no longer backs up to. %s", what, name, note),
		})
	}
	return out
}

// advisoryScriptUnusable flags a pre- or post-script that a run could not start.
const advisoryScriptUnusable = "script_unusable"

// scriptAdvisories warns about a script that is not there now (#1048). The Job
// is saved all the same: the script can be on a disk that is not mounted yet.
func scriptAdvisories(job db.Job) []JobAdvisory {
	var out []JobAdvisory
	for _, s := range []struct{ what, path, effect string }{
		{"Pre-Backup Script", job.PreScript, "Until it is, every Backup Run of this Job fails."},
		{"Post-Backup Script", job.PostScript, "Until it is, it does not run after a backup."},
	} {
		if s.path == "" {
			continue
		}
		if err := runner.CheckScript(s.path); err != nil {
			out = append(out, JobAdvisory{
				Code:     advisoryScriptUnusable,
				Severity: "warning",
				Message:  fmt.Sprintf("The %s cannot run: %s. %s", s.what, err, s.effect),
			})
		}
	}
	return out
}

// JobAdvisories returns the advisories for job and its items. A Destination
// that cannot be read yields none: the advisory is a hint, not a check.
// Checks both Primary and Secondary Destinations (#803), and the Destinations
// still holding the Job's Restore Points (#857).
func JobAdvisories(database *db.DB, job db.Job, items []db.JobItem) []JobAdvisory {
	advisories := append(formerDestinationAdvisories(database, job), scriptAdvisories(job)...)
	unencrypted := false
	for _, destID := range job.AllStorageDestIDs() {
		dest, err := database.GetStorageDestination(destID)
		if err != nil {
			continue
		}
		if !deststore.HasKeyfile(dest) && flash.UnencryptedDestination(job, dest, items) {
			unencrypted = true
			break
		}
	}
	if !unencrypted {
		return advisories
	}
	return append(advisories, JobAdvisory{
		Code:     AdvisoryFlashUnencrypted,
		Severity: "warning",
		Message: "This Job backs up the Flash Drive to a Destination without encryption. /boot/config holds server secrets " +
			"(licence key, passwords, WireGuard keys, vault.key). Encrypt the Job, or use a Destination that encrypts what it stores, " +
			"such as a Deduplicated Destination, unless this Destination is already encrypted or kept offline.",
	})
}

func (h *JobHandler) jobAdvisories(job db.Job, items []db.JobItem) []JobAdvisory {
	return JobAdvisories(h.db, job, items)
}
