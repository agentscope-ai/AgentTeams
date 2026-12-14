package runtimeconfig

import "strings"

// SetPath assigns value at the dot-separated path inside doc, creating
// intermediate maps as needed.
func SetPath(doc map[string]any, path string, value any) {
	segs := strings.Split(path, ".")
	cur := doc
	for _, seg := range segs[:len(segs)-1] {
		next, ok := cur[seg].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[seg] = next
		}
		cur = next
	}
	cur[segs[len(segs)-1]] = value
}

// DeletePath removes the value at the dot-separated path. Missing intermediate
// maps are ignored (the field is already absent).
func DeletePath(doc map[string]any, path string) {
	segs := strings.Split(path, ".")
	cur := doc
	for _, seg := range segs[:len(segs)-1] {
		next, ok := cur[seg].(map[string]any)
		if !ok {
			return
		}
		cur = next
	}
	delete(cur, segs[len(segs)-1])
}

// StringAt resolves a string at a path inside the raw document.
func StringAt(doc map[string]any, path ...string) (string, bool) {
	var cur any = doc
	for _, seg := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", false
		}
		cur, ok = m[seg]
		if !ok {
			return "", false
		}
	}
	value, ok := cur.(string)
	return value, ok
}
