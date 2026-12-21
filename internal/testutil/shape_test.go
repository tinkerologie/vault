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
	// The list's elements merge: k from the first, other from the second.
	want := `{"b":"boolean","cats":{"*":"number"},"empty":[],"list":[{"k":"string","other":"number"}],"n":"number","s":"string","z":"null"}`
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

// TestShapeSkeletonMergesElements checks an omitempty field, a null and an
// empty list on an early element give way to a later element's shape, and a
// data-keyed map merges all of its values.
func TestShapeSkeletonMergesElements(t *testing.T) {
	t.Parallel()
	in := []any{
		map[string]any{"at": nil, "tags": []any{}, "n": 1.0},
		map[string]any{"at": "2026-01-01", "tags": []any{"x"}, "n": "mixed", "extra": map[string]any{"a": 1.0}},
		map[string]any{"extra": map[string]any{"b": true}, "tags": []any{}},
		"scalar",
	}
	got, _ := json.Marshal(ShapeSkeleton(in, "", nil))
	want := `[{"at":"string","extra":{"a":"number","b":"boolean"},"n":"number","tags":["string"]}]`
	if string(got) != want {
		t.Fatalf("skeleton = %s, want %s", got, want)
	}
	byName := map[string]any{"one": map[string]any{"x": 1.0}, "two": map[string]any{"y": "s"}}
	if got, _ := json.Marshal(ShapeSkeleton(byName, "", map[string]bool{"": true})); string(got) != `{"*":{"x":"number","y":"string"}}` {
		t.Fatalf("map skeleton = %s", got)
	}
	if got, _ := json.Marshal(ShapeSkeleton([]any{[]any{}, []any{1.0}}, "", nil)); string(got) != `[["number"]]` {
		t.Fatalf("nested list skeleton = %s", got)
	}
}
