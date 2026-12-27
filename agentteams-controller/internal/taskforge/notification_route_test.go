package taskforge

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The R1 gateway forwards the caller body verbatim to the service transition
// API, which only knows snake_case. The public CLI body (camelCase
// submissionId/note) therefore reached the service with no submission
// identity and every accept/reject died with 409 submission_identity_required.
// The gateway is the compatibility boundary: it must normalize the public
// body before forwarding, on both the accept and reject routes.
func TestGatewayNormalizesPublicReviewBodyForServiceTransition(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_ = json.NewEncoder(w).Encode(map[string]any{"review": map[string]any{"id": "review-1"}})
	}))
	defer upstream.Close()
	client, err := NewClient(upstream.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	g := NewGateway(client)
	g.Health.TTL = time.Minute
	for _, action := range []string{"accept", "reject"} {
		t.Run(action, func(t *testing.T) {
			gotPath, gotBody = "", nil
			req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/t1/"+action, strings.NewReader(`{"submissionId":"candidate-1","note":"independent evidence"}`))
			req = req.WithContext(WithClaims(req.Context(), Claims{ActorType: ActorLeader, ActorID: "lead-1", IssuedAt: time.Now().Unix()}))
			rec := httptest.NewRecorder()
			g.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s = %d %s", action, rec.Code, rec.Body.String())
			}
			if gotPath != "/internal/v1/tasks/t1/"+action {
				t.Fatalf("upstream path = %q", gotPath)
			}
			if gotBody["submission_id"] != "candidate-1" {
				t.Fatalf("submission identity did not reach the service: %v", gotBody)
			}
			if gotBody["reason"] != "independent evidence" {
				t.Fatalf("supporting note did not reach the service reason field: %v", gotBody)
			}
		})
	}
}

// Submit follows the same compatibility boundary as accept/reject: the public
// CLI body (camelCase summary/status/report/artifacts) must reach the service
// transition body (result_status/result). Losing status silently defaulted the
// candidate to SUCCESS; losing summary dropped the candidate result text.
func TestGatewayNormalizesPublicSubmitBodyForServiceTransition(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "t1", "status": "submitted"})
	}))
	defer upstream.Close()
	client, err := NewClient(upstream.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	g := NewGateway(client)
	g.Health.TTL = time.Minute
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/t1/submit", strings.NewReader(`{"summary":"result text","report":"details","status":"SUCCESS_WITH_NOTES","artifacts":["a1"]}`))
	req = req.WithContext(WithClaims(req.Context(), Claims{ActorType: ActorWorker, ActorID: "w-1", IssuedAt: time.Now().Unix()}))
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("submit = %d %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/internal/v1/tasks/t1/submit" {
		t.Fatalf("upstream path = %q", gotPath)
	}
	if gotBody["result_status"] != "SUCCESS_WITH_NOTES" {
		t.Fatalf("public status did not reach service result_status: %v", gotBody)
	}
	result, _ := gotBody["result"].(map[string]any)
	if result["summary"] != "result text" {
		t.Fatalf("public summary did not reach service result: %v", gotBody)
	}
	if gotBody["report"] != "details" {
		t.Fatalf("report lost: %v", gotBody)
	}
	if artifacts, _ := gotBody["artifacts"].([]any); len(artifacts) != 1 || artifacts[0] != "a1" {
		t.Fatalf("artifacts lost: %v", gotBody)
	}
}

func TestPublicSubmitBodyOnlyAddsMissingServiceFields(t *testing.T) {
	unchanged := []byte(`{"result_status":"SUCCESS","result":{"summary":"s"},"report":"r","artifacts":["a"]}`)
	if got := publicSubmitBody(unchanged); string(got) != string(unchanged) {
		t.Fatalf("already-normalized submit body rewritten: %s", got)
	}
	if got := publicSubmitBody([]byte(`not-json`)); string(got) != "not-json" {
		t.Fatalf("invalid body rewritten: %s", got)
	}
	if got := publicSubmitBody(nil); got != nil {
		t.Fatalf("empty body allocated: %v", got)
	}
	var fields map[string]any
	if err := json.Unmarshal(publicSubmitBody([]byte(`{"summary":"s","status":"SUCCESS"}`)), &fields); err != nil {
		t.Fatal(err)
	}
	if fields["result_status"] != "SUCCESS" {
		t.Fatalf("result_status missing: %v", fields)
	}
	if result, _ := fields["result"].(map[string]any); result["summary"] != "s" {
		t.Fatalf("result.summary missing: %v", fields)
	}
	if fields["summary"] != "s" || fields["status"] != "SUCCESS" {
		t.Fatalf("public fields should be preserved: %v", fields)
	}
}

// An already-normalized body must pass through byte-for-byte (no re-encoding
// churn for service-native callers), and non-object bodies must not be
// rewritten or dropped.
func TestPublicTransitionBodyOnlyAddsMissingServiceFields(t *testing.T) {
	unchanged := []byte(`{"submission_id":"s1","reason":"ok"}`)
	if got := publicTransitionBody(unchanged); string(got) != string(unchanged) {
		t.Fatalf("already-normalized body rewritten: %s", got)
	}
	if got := publicTransitionBody([]byte(`not-json`)); string(got) != "not-json" {
		t.Fatalf("invalid body rewritten: %s", got)
	}
	if got := publicTransitionBody(nil); got != nil {
		t.Fatalf("empty body allocated: %v", got)
	}
	var fields map[string]any
	if err := json.Unmarshal(publicTransitionBody([]byte(`{"submissionId":"s1","note":"n"}`)), &fields); err != nil {
		t.Fatal(err)
	}
	if fields["submission_id"] != "s1" || fields["reason"] != "n" || fields["submissionId"] != "s1" || fields["note"] != "n" {
		t.Fatalf("compat fields lost: %v", fields)
	}
}

// The controller owns the service-side notification route that feeds its
// internal webhook; the client must upsert it with the stable route identity
// and the signed claims headers the service guard requires.
func TestUpsertNotificationRouteSendsSignedRoute(t *testing.T) {
	var gotPath, gotSignature, gotActor string
	var gotRoute NotificationRoute
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotSignature, gotActor = r.URL.Path, r.Header.Get("X-Atf-Signature"), r.Header.Get("X-Atf-Actor")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotRoute)
		_ = json.NewEncoder(w).Encode(gotRoute)
	}))
	defer upstream.Close()
	client, err := NewClient(upstream.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	client.Token = "internal-token"
	route := NotificationRoute{RouteID: "00000000000000000000000002", ScopeType: "global", EventKinds: []string{"task.submit", "task.accept"}, Channel: "webhook", Target: "http://controller:8090/internal/v1/notify/task-submitted?token=t", Enabled: true}
	if err := client.UpsertNotificationRoute(t.Context(), Claims{ActorType: ActorSystem, ActorID: "controller-notify-route", Audience: "agentteams-service", IssuedAt: time.Now().Unix()}, route); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/internal/v1/notifications/routes" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotSignature == "" || gotActor != "controller-notify-route" {
		t.Fatalf("signed claims headers missing: signature=%q actor=%q", gotSignature, gotActor)
	}
	if gotRoute.RouteID != route.RouteID || len(gotRoute.EventKinds) != 2 || gotRoute.Channel != "webhook" || gotRoute.Target != route.Target || !gotRoute.Enabled {
		t.Fatalf("route body = %+v", gotRoute)
	}
}

func TestUpsertNotificationRouteReportsServiceFailure(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
	}))
	defer upstream.Close()
	client, _ := NewClient(upstream.URL, "0123456789abcdef")
	err := client.UpsertNotificationRoute(t.Context(), Claims{ActorType: ActorSystem, ActorID: "controller", IssuedAt: time.Now().Unix()}, NotificationRoute{ScopeType: "global", Channel: "webhook", Enabled: true})
	if err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("expected status error, got %v", err)
	}
}
