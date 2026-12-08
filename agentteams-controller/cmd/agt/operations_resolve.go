package main

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// pathPlaceholder matches one operation path parameter ({id}, {uid}, ...).
var pathPlaceholder = regexp.MustCompile("\\{[a-zA-Z0-9_]+\\}")

func parseKVFlags(values []string) (map[string]string, error) {
	out := map[string]string{}
	for _, raw := range values {
		kv := strings.SplitN(raw, "=", 2)
		if len(kv) != 2 || strings.TrimSpace(kv[0]) == "" {
			return nil, fmt.Errorf("expected key=value, got %q", raw)
		}
		out[strings.TrimSpace(kv[0])] = kv[1]
	}
	return out, nil
}

// resolveOperationPath substitutes every {param} placeholder with the supplied
// value and appends the query string. Missing path parameters are an error so
// a generated CLI call can never silently target the wrong resource.
func resolveOperationPath(pattern string, pathVals, queryVals map[string]string) (string, error) {
	var missing []string
	path := pathPlaceholder.ReplaceAllStringFunc(pattern, func(token string) string {
		name := strings.Trim(token, "{}")
		value, ok := pathVals[name]
		if !ok || value == "" {
			missing = append(missing, name)
			return token
		}
		return value
	})
	if len(missing) > 0 {
		sort.Strings(missing)
		return "", fmt.Errorf("missing required path parameter(s): %s", strings.Join(missing, ", "))
	}
	if len(queryVals) > 0 {
		q := url.Values{}
		for k, v := range queryVals {
			q.Set(k, v)
		}
		path += "?" + q.Encode()
	}
	return path, nil
}
