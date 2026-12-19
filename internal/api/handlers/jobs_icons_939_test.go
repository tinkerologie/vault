package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// The restore wizard lists job items and historical items; each says whether
// it has an icon so the UI never requests a missing one (#939).
func TestJobList_ItemsReportHasIcon(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	jobID := seedJob(t, d)
	seedJobItem(t, d, jobID, "container", "sonarr")
	seedJobItem(t, d, jobID, "container", "radarr")
	seedHistoricalPoint(t, d, jobID, `{"item_sizes":{"plex":10,"gone":1},"item_types":{"plex":"container","gone":"container"}}`)

	type flagged struct {
		ItemName string `json:"item_name"`
		HasIcon  *bool  `json:"has_icon"`
	}
	type listed struct {
		Items           []flagged `json:"items"`
		HistoricalItems []flagged `json:"historical_items"`
	}
	read := func() map[string]*bool {
		t.Helper()
		w := httptest.NewRecorder()
		h.List(w, newReq(http.MethodGet, "/api/v1/jobs?details=true&history=true", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d; body: %s", w.Code, w.Body.String())
		}
		var jobs []listed
		if err := json.Unmarshal(w.Body.Bytes(), &jobs); err != nil || len(jobs) != 1 {
			t.Fatalf("decode %s: %v", w.Body.String(), err)
		}
		got := map[string]*bool{}
		for _, item := range append(jobs[0].Items, jobs[0].HistoricalItems...) {
			got[item.ItemName] = item.HasIcon
		}
		return got
	}
	check := func(got map[string]*bool, want map[string]bool) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("items = %v, want %v", got, want)
		}
		for name, has := range want {
			if got[name] == nil || *got[name] != has {
				t.Errorf("%s has_icon = %v, want %v", name, got[name], has)
			}
		}
	}

	// Without a locator (a read-only replica serves no icons) nothing has one.
	check(read(), map[string]bool{"sonarr": false, "radarr": false, "plex": false, "gone": false})

	h.SetIconLocator(stubIcons{"container:sonarr": true, "container:plex": true})
	check(read(), map[string]bool{"sonarr": true, "radarr": false, "plex": true, "gone": false})
}

// countingIcons counts lookups per "type:name" key.
type countingIcons struct {
	mu    sync.Mutex
	calls map[string]int
}

func (c *countingIcons) HasIcon(itemType, name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls[itemType+":"+name]++
	return name == "plex"
}

// One GET /jobs asks about each (type, name) once, however many Jobs and
// historical lists name it.
func TestJobList_LooksUpEachIconOncePerRequest(t *testing.T) {
	t.Parallel()
	h, d := newJobHandlerDB(t)
	for range 2 {
		jobID := seedJob(t, d)
		seedJobItem(t, d, jobID, "container", "plex")
		seedHistoricalPoint(t, d, jobID, `{"item_sizes":{"plex":1,"gone":1},"item_types":{"plex":"container","gone":"container"}}`)
	}
	icons := &countingIcons{calls: map[string]int{}}
	h.SetIconLocator(icons)
	w := httptest.NewRecorder()
	h.List(w, newReq(http.MethodGet, "/api/v1/jobs?details=true&history=true", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", w.Code, w.Body.String())
	}
	want := map[string]int{"container:plex": 1, "container:gone": 1}
	if len(icons.calls) != len(want) {
		t.Fatalf("lookups = %v, want %v", icons.calls, want)
	}
	for key, n := range want {
		if icons.calls[key] != n {
			t.Errorf("%s looked up %d times, want %d", key, icons.calls[key], n)
		}
	}
}
