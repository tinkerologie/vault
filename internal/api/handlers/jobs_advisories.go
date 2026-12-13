package handlers

import (
	"github.com/tinkerologie/vault/internal/db"
	"github.com/tinkerologie/vault/internal/flash"
)

// jobAdvisory is a non-blocking note about a saved Job. Advisories never stop
// a Job from saving or running.
type jobAdvisory struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

// advisoryFlashUnencrypted flags a Flash Drive Backup that lands unencrypted.
const advisoryFlashUnencrypted = "flash_unencrypted_destination"

// jobAdvisories returns the advisories for job and its items. A Destination
// that cannot be read yields none: the advisory is a hint, not a check.
func (h *JobHandler) jobAdvisories(job db.Job, items []db.JobItem) []jobAdvisory {
	dest, err := h.db.GetStorageDestination(job.StorageDestID)
	if err != nil {
		return nil
	}
	if !flash.UnencryptedDestination(job, dest, items) {
		return nil
	}
	return []jobAdvisory{{
		Code:     advisoryFlashUnencrypted,
		Severity: "warning",
		Message: "This Job backs up the Flash Drive to a Destination without encryption. /boot/config holds server secrets " +
			"(licence key, passwords, WireGuard keys, vault.key). Turn on age encryption or use a Deduplicated Destination, " +
			"unless this Destination is already encrypted or kept offline.",
	}}
}
