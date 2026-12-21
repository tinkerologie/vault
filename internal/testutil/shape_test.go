package testutil

import (
	"encoding/json"
	"testing"
)

func TestShapeSkeleton(t *testing.T) {
	t.Parallel()
	in := map[string]any{
		"s": "x", "n": 1.5, "b": true, "z": nil, "empty": []any{},
		"list": []any{map[string]any{"k": "v"}, map[string]any{"other": 1.0}},
		"cats": map[string]any{"vms": 2.0, "containers": 1.0},
	}
	got, _ := json.Marshal(ShapeSkeleton(in, "", map[string]bool{"cats": true}))
	want := `{"b":"boolean","cats":{"*":"number"},"empty":[],"list":[{"k":"string"}],"n":"number","s":"string","z":"null"}`
	if string(got) != want {
		t.Fatalf("skeleton = %s, want %s", got, want)
	}
	if got, _ := json.Marshal(ShapeSkeleton(map[string]any{}, "", map[string]bool{"": true})); string(got) != `{}` {
		t.Fatalf("empty map skeleton = %s", got)
	}
	nested, _ := json.Marshal(ShapeSkeleton(map[string]any{"a": map[string]any{"b": []any{map[string]any{"x": 1.0, "y": 2.0}}}}, "", map[string]bool{"a.b[]": true}))
	if string(nested) != `{"a":{"b":[{"*":"number"}]}}` {
		t.Fatalf("nested map skeleton = %s", nested)
	}
}
