package migration

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tinkerologie/vault/internal/db"
)

// AppData Backup group names become Vault Container Groups (#800). A name
// Vault would reject (too long, control characters) is shortened and
// cleaned so the converted Job stays saveable, with a review saying so.
func TestTranslateContainerItemsNormalisesGroupNames(t *testing.T) {
	long := strings.Repeat("médiá", 20) // 100 runes
	sc := ScheduleSettingsSummary{
		ScheduleKey:     "extra",
		ContainerOrder:  []string{"plex", "sonarr", "radarr"},
		ExtraContainers: []string{"plex", "sonarr", "radarr"},
		ContainerOverrides: map[string]ContainerOverride{
			"plex":   {Group: long},
			"sonarr": {Group: " tv\tstack\u0007 "},
			"radarr": {Group: "movies"},
		},
	}
	live := []ContainerInfo{{Name: "plex", ID: "p"}, {Name: "sonarr", ID: "s"}, {Name: "radarr", ID: "r"}}
	liveMap := map[string]ContainerInfo{}
	for _, c := range live {
		liveMap[c.Name] = c
	}
	items, _, reviews := translateContainerItems(sc, liveMap, live, false, false)
	got := map[string]string{}
	for _, it := range items {
		got[it.ItemName] = it.ContainerGroup()
	}
	if utf8.RuneCountInString(got["plex"]) != db.MaxContainerGroupNameRunes || !strings.HasPrefix(long, got["plex"]) {
		t.Errorf("plex group = %q (%d runes)", got["plex"], utf8.RuneCountInString(got["plex"]))
	}
	if got["sonarr"] != "tv stack" {
		t.Errorf("sonarr group = %q", got["sonarr"])
	}
	if got["radarr"] != "movies" {
		t.Errorf("radarr group = %q", got["radarr"])
	}
	var found *db.MigrationReview
	for i := range reviews {
		if reviews[i].ReviewKey == "container_group_names" {
			found = &reviews[i]
		}
	}
	if found == nil || !strings.Contains(found.Description, "plex") || !strings.Contains(found.Description, "sonarr") || strings.Contains(found.Description, "radarr") {
		t.Fatalf("review = %+v", found)
	}
}
