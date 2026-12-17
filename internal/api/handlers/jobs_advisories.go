package handlers

import (
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/flash"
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

// JobAdvisories returns the advisories for job and its items. A Destination
// that cannot be read yields none: the advisory is a hint, not a check.
// Checks both Primary and Secondary Destinations (#803).
func JobAdvisories(database *db.DB, job db.Job, items []db.JobItem) []JobAdvisory {
	unencrypted := false
	for _, destID := range job.AllStorageDestIDs() {
		dest, err := database.GetStorageDestination(destID)
		if err != nil {
			continue
		}
		if flash.UnencryptedDestination(job, dest, items) {
			unencrypted = true
			break
		}
	}
	if !unencrypted {
		return nil
	}
	return []JobAdvisory{{
		Code:     AdvisoryFlashUnencrypted,
		Severity: "warning",
		Message: "This Job backs up the Flash Drive to a Destination without encryption. /boot/config holds server secrets " +
			"(licence key, passwords, WireGuard keys, vault.key). Turn on age encryption or use a Deduplicated Destination, " +
			"unless this Destination is already encrypted or kept offline.",
	}}
}

func (h *JobHandler) jobAdvisories(job db.Job, items []db.JobItem) []JobAdvisory {
	return JobAdvisories(h.db, job, items)
}
