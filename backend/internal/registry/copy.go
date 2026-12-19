package registry

// copyMap returns a deep copy of a JSON-shaped map: nested maps and slices are
// copied too, so the caller can mutate the result without touching the original.
func copyMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = copyValue(v)
	}
	return out
}

// copyValue deep-copies one JSON-shaped value: maps and slices are copied
// recursively, everything else is returned as-is.
func copyValue(v any) any {
	switch node := v.(type) {
	case map[string]any:
		return copyMap(node)
	case []any:
		out := make([]any, len(node))
		for i, child := range node {
			out[i] = copyValue(child)
		}
		return out
	}
	return v
}
