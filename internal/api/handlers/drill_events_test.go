package handlers

import (
	"net/http"
	"slices"
	"testing"
)

// A channel created without an event list gets every event except the
// opt-in drill.success; the catalog marks it opt_in (#795).
func TestNewChannelLeavesOutOffByDefaultDrillSuccess(t *testing.T) {
	f := newChannelFixture(t)
	chID := f.create(`{"name":"Ops","type":"discord","config":{"webhook_url":"` + hookA + `"}}`)
	_, out := f.do(http.MethodGet, "/channels/"+id(chID), "")
	var events []string
	for _, e := range out["events"].([]any) {
		events = append(events, e.(string))
	}
	if !slices.Contains(events, "drill.failure") || slices.Contains(events, "drill.success") {
		t.Fatalf("default events = %v", events)
	}

	_, catalog := f.do(http.MethodGet, "/events", "")
	offByDefault := map[string]bool{}
	for _, raw := range catalog["events"].([]any) {
		e := raw.(map[string]any)
		offByDefault[e["key"].(string)] = e["opt_in"] == true
	}
	if !offByDefault["drill.success"] || offByDefault["drill.failure"] {
		t.Fatalf("opt_in flags = %v", offByDefault)
	}
}
