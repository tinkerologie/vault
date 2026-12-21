package testutil

import "sort"

// ShapeSkeleton reduces a decoded JSON value to its shape for the daemon
// contracts (#890, #963): every scalar becomes its JSON type name, each array
// becomes one element merging all of its elements, and the object paths named
// in maps (fields keyed by data, such as item names) collapse to a single "*"
// entry merging all of their values. Merging records an omitempty field that
// only some elements carry. The result only changes when a field is added,
// removed, renamed or changes type.
// tests/helpers/shape-contract.ts mirrors it for the Playwright mock.
func ShapeSkeleton(v any, path string, maps map[string]bool) any {
	switch t := v.(type) {
	case map[string]any:
		if maps[path] {
			if len(t) == 0 {
				return map[string]any{}
			}
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			var merged any
			for i, k := range keys {
				merged = mergeShape(merged, ShapeSkeleton(t[k], path+".*", maps), i == 0)
			}
			return map[string]any{"*": merged}
		}
		out := make(map[string]any, len(t))
		for k, val := range t {
			child := k
			if path != "" {
				child = path + "." + k
			}
			out[k] = ShapeSkeleton(val, child, maps)
		}
		return out
	case []any:
		if len(t) == 0 {
			return []any{}
		}
		var merged any
		for i, el := range t {
			merged = mergeShape(merged, ShapeSkeleton(el, path+"[]", maps), i == 0)
		}
		return []any{merged}
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	default:
		return "null"
	}
}

// mergeShape merges skeleton b into a: objects take the union of their keys,
// arrays merge their elements, and "null" or an empty array gives way to a
// recorded shape. Otherwise a, the earlier element, wins.
func mergeShape(a, b any, first bool) any {
	if first {
		return b
	}
	switch at := a.(type) {
	case map[string]any:
		bt, ok := b.(map[string]any)
		if !ok {
			return a
		}
		for k, bv := range bt {
			if av, seen := at[k]; seen {
				at[k] = mergeShape(av, bv, false)
			} else {
				at[k] = bv
			}
		}
		return at
	case []any:
		bt, ok := b.([]any)
		if !ok || len(bt) == 0 {
			return a
		}
		if len(at) == 0 {
			return bt
		}
		return []any{mergeShape(at[0], bt[0], false)}
	}
	if a == "null" {
		return b
	}
	return a
}
