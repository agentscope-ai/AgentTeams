package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestInternalProvisionKineOffQueuesIntent verifies the R3-2 P6 no-kine
// path: provision/deprovision record an idempotent intent and return
// 202 instead of writing CRs.
func TestInternalProvisionKineOffQueuesIntent(t *testing.T) {
	api := &internalAPI{kineDisabled: true, now: time.Now}
	body := `{"name":"w1","generation":1,"incarnation":"inc-1","spec":{"runtime":"qwenpaw"}}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/workers/w1/provision", strings.NewReader(body))
	req.SetPathValue("name", "w1")
	api.provision(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("provision kine-off status = %d, want 202: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["status"] != "queued" || resp["kine"] != "off" || resp["op"] != "provision" {
		t.Fatalf("response = %v", resp)
	}

	// Redelivery is idempotent.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/internal/v1/workers/w1/provision", strings.NewReader(body))
	req.SetPathValue("name", "w1")
	api.provision(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("redelivery status = %d, want 202", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode redelivery: %v", err)
	}
	if resp["duplicate"] != true {
		t.Fatalf("redelivery response = %v, want duplicate=true", resp)
	}
}
