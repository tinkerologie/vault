package health

import (
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/tinkerologie/vault/internal/db"
)

// SetupChecklistCompletedSetting records, as RFC 3339 UTC, when every Setup
// Readiness Checklist step was first met (#789). Once set the checklist stays
// collapsed, so a later regression is left to the dedicated warnings
// (server_key_at_risk, no_offsite_copy, Anomalies). Only the health summary
// writes it.
const SetupChecklistCompletedSetting = "setup_checklist_completed_at"

// SetupChecklistDismissedSetting is the operator's "Hide checklist" choice:
// "true" keeps the checklist collapsed on the Dashboard, anything else does
// not. It is reversible through PUT /settings.
const SetupChecklistDismissedSetting = "setup_checklist_dismissed"

// ChecklistStep is one Setup Readiness Checklist step. ID is stable and is
// what clients key on; the text may change between releases.
type ChecklistStep struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	// Href is the in-app route that completes the step, without the leading #.
	Href string `json:"href"`
	// Action labels the link to Href.
	Action   string `json:"action"`
	Complete bool   `json:"complete"`
}

// SetupChecklist is the guided path to a trustworthy setup that the health
// summary serves as setup_checklist (#789). Steps is ordered and may grow:
// clients must handle any number of steps and ignore IDs they don't know.
type SetupChecklist struct {
	Steps          []ChecklistStep `json:"steps"`
	CompletedSteps int             `json:"completed_steps"`
	TotalSteps     int             `json:"total_steps"`
	// AllComplete is true while every step is met right now.
	AllComplete bool `json:"all_complete"`
	// CompletedAt is when every step was first met; nil until then.
	CompletedAt *time.Time `json:"completed_at"`
	// Dismissed is the operator's "Hide checklist" choice.
	Dismissed bool `json:"dismissed"`
	// Collapsed tells the Dashboard to keep the checklist out of the way:
	// every step is or once was met, or the operator hid it.
	Collapsed bool `json:"collapsed"`
}

// checklistFacts are the inputs the steps are judged on. BuildSummary fills
// them from what it already loads, so the checklist adds no storage listing
// or network call. A new step adds a field here and an entry below.
type checklistFacts struct {
	firstCleanBackup     bool
	offsiteCopy          bool
	alertsConfigured     bool
	recoveryKeyProtected bool
	drKitExported        bool
	// databaseDumps is true when any Backup Item records a Database Dump;
	// only then does the Restore Drill step apply (#795).
	databaseDumps bool
	drillPassed   bool
}

type checklistStepDef struct {
	step ChecklistStep
	met  func(checklistFacts) bool
	// applies, when set, leaves the step out unless it returns true.
	applies func(checklistFacts) bool
	// reopens marks a step added after a site may already have completed
	// the checklist: while it applies and is unmet, a recorded completion no
	// longer collapses the checklist (#795).
	reopens bool
}

// checklistSteps is the ordered step list. Milestone 2 appended the Restore
// Drill step (#795), shown only on installations with Database Dumps; IDs
// must never be reused or renumbered.
var checklistSteps = []checklistStepDef{
	{ChecklistStep{
		ID:          "first_clean_backup",
		Title:       "First clean Backup Run",
		Description: "A Job has finished a successful Backup Run and kept its Restore Point.",
		Href:        "/jobs",
		Action:      "Go to Jobs",
	}, func(f checklistFacts) bool { return f.firstCleanBackup }, nil, false},
	{ChecklistStep{
		ID:          "offsite_copy",
		Title:       "Offsite copy configured",
		Description: "A Restore Point is kept on an offsite Destination, or you have confirmed that backups are copied offsite another way.",
		Href:        "/storage",
		Action:      "Go to Storage",
	}, func(f checklistFacts) bool { return f.offsiteCopy }, nil, false},
	{ChecklistStep{
		ID:          "alerts",
		Title:       "Alerts configured",
		Description: "A Notification Channel you added, or a Dead Man's Switch, is enabled, so a failure reaches you away from the Unraid web UI.",
		Href:        "/settings/notifications",
		Action:      "Set up alerts",
	}, func(f checklistFacts) bool { return f.alertsConfigured }, nil, false},
	{ChecklistStep{
		ID:          "recovery_key",
		Title:       "Recovery key protected",
		Description: "A copy of vault.key is kept off this server, or a Backup Passphrase protects your deduplicated backups.",
		Href:        "/settings/security",
		Action:      "Protect the key",
	}, func(f checklistFacts) bool { return f.recoveryKeyProtected }, nil, false},
	{ChecklistStep{
		ID:          "dr_kit",
		Title:       "Disaster Recovery Kit exported",
		Description: "You have exported a Disaster Recovery Kit. Including vault.key in the export also protects the recovery key.",
		Href:        "/recovery/dr-kit",
		Action:      "Export the kit",
	}, func(f checklistFacts) bool { return f.drKitExported }, nil, false},
	{ChecklistStep{
		ID:          "first_restore_drill",
		Title:       "First Restore Drill verified",
		Description: "A Restore Drill has restored a Database Dump into throwaway staging and proved it loads. Shown when a Backup Item has a Database Dump.",
		Href:        "/recovery/drills",
		Action:      "Run a Restore Drill",
	}, func(f checklistFacts) bool { return f.drillPassed }, func(f checklistFacts) bool { return f.databaseDumps }, true},
}

// buildChecklist judges every step and applies the persisted state. When all
// steps are met for the first time it records the completion time, except on
// a read-only replica, which never writes. Read errors keep a step or flag at
// its safe default: shown and incomplete.
func buildChecklist(database *db.DB, facts checklistFacts, readOnly bool, now time.Time) SetupChecklist {
	cl := SetupChecklist{Steps: make([]ChecklistStep, 0, len(checklistSteps))}
	reopened := false
	for _, def := range checklistSteps {
		if def.applies != nil && !def.applies(facts) {
			continue
		}
		step := def.step
		step.Complete = def.met(facts)
		if step.Complete {
			cl.CompletedSteps++
		} else if def.reopens {
			reopened = true
		}
		cl.Steps = append(cl.Steps, step)
	}
	cl.TotalSteps = len(cl.Steps)
	cl.AllComplete = cl.CompletedSteps == cl.TotalSteps

	if raw, err := database.GetSetting(SetupChecklistCompletedSetting, ""); err != nil {
		log.Printf("health summary: reading %s: %v", SetupChecklistCompletedSetting, err)
	} else if at, perr := time.Parse(time.RFC3339, strings.TrimSpace(raw)); perr == nil {
		at = at.UTC()
		cl.CompletedAt = &at
	}
	if cl.AllComplete && cl.CompletedAt == nil && !readOnly {
		at := now.UTC().Truncate(time.Second)
		if err := database.SetSetting(SetupChecklistCompletedSetting, at.Format(time.RFC3339)); err != nil {
			log.Printf("health summary: recording setup checklist completion: %v", err)
		} else {
			cl.CompletedAt = &at
		}
	}

	if raw, err := database.GetSetting(SetupChecklistDismissedSetting, ""); err != nil {
		log.Printf("health summary: reading %s: %v", SetupChecklistDismissedSetting, err)
	} else if dismissed, perr := strconv.ParseBool(strings.TrimSpace(raw)); perr == nil {
		cl.Dismissed = dismissed
	}

	// A recorded completion keeps the checklist collapsed through
	// regressions, except while a step added since is still unmet.
	cl.Collapsed = cl.AllComplete || (cl.CompletedAt != nil && !reopened) || cl.Dismissed
	return cl
}

// drKitExported reports whether a Disaster Recovery Kit export is recorded.
func drKitExported(database *db.DB) bool {
	raw, err := database.GetSetting(db.DRKitExportedAtSetting, "")
	if err != nil {
		log.Printf("health summary: reading %s: %v", db.DRKitExportedAtSetting, err)
		return false
	}
	_, perr := time.Parse(time.RFC3339, strings.TrimSpace(raw))
	return perr == nil
}
