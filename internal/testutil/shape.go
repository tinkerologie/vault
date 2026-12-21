package testutil

import "sort"

// ShapeSkeleton reduces a decoded JSON value to its shape for the daemon
// contracts (#890, #963): every scalar becomes its JSON type name, each array
// keeps its first element, and the object paths named in maps (fields keyed by
// data, such as item names) collapse to a single "*" entry. The result only
// changes when a field is added, removed, renamed or changes type.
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
			return map[string]any{"*": ShapeSkeleton(t[keys[0]], path+".*", maps)}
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
		return []any{ShapeSkeleton(t[0], path+"[]", maps)}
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
