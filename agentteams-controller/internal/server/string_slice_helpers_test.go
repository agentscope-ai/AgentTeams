package server

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

// equalStrings reports whether got and want hold the same values in order.
// Shared by the server tests (it previously lived beside the retired legacy
// Loop CR handler tests).
func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// decodeBody decodes a JSON response body into a generic object. Shared by
// the project-meta commit tests (it previously lived beside the retired
// legacy Loop CR handler tests).
func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v (body=%s)", err, rec.Body.String())
	}
	return resp
}
