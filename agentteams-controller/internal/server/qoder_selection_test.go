package server

import (
	"net/http/httptest"
	"testing"
)

func TestQoderSubscriptionOnly(t *testing.T) {
	for _, runtime := range []string{"qoder", "Qoder", " qoder "} {
		w := httptest.NewRecorder()
		if validateNativeSelection(w, runtime, "", "") || w.Code != 400 {
			t.Fatalf("accepted %q", runtime)
		}
	}
	for _, runtime := range []string{"qoder-subscription", "codex", "qwenpaw"} {
		if !validateNativeSelection(httptest.NewRecorder(), runtime, "", "") {
			t.Fatal(runtime)
		}
	}
}
