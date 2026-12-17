package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func callerReq(t *testing.T, c *authpkg.CallerIdentity) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/ops/reme/agents", nil)
	if c != nil {
		req = req.WithContext(context.WithValue(req.Context(), authpkg.CallerKeyForTest(), c))
	}
	return req
}

func TestOpsReMeAgentsSanitizesAndForwards(t *testing.T) {
	var gotAuth, gotTS, gotReqID string
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/reme/agents" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		gotTS = r.Header.Get("X-AT-Timestamp")
		gotReqID = r.Header.Get("X-AT-Request-Id")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"agents": []map[string]any{{
				"agent_id": "dsh-lab-lead", "status": "running", "process_state": "running",
				"reme_port": 24000, "authToken": "secret-agent-token", "version": 6,
				"s3_generation": 0, "s3_pull_gen": 0, "workspace_dir": "/data/reme/dsh-lab-lead",
			}},
			"count": 1,
		})
	}))
	defer svc.Close()

	h := newOpsReMeHandler(svc.URL, "internal-token")
	rec := httptest.NewRecorder()
	h.Agents(rec, callerReq(t, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "secret-agent-token") || strings.Contains(body, "authToken") {
		t.Fatalf("agent token leaked on the ops face: %s", body)
	}
	var out struct {
		Agents []map[string]any `json:"agents"`
		Count  int              `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Count != 1 || len(out.Agents) != 1 || out.Agents[0]["agent_id"] != "dsh-lab-lead" {
		t.Fatalf("unexpected projection: %s", body)
	}
	if _, ok := out.Agents[0]["s3_generation"]; !ok {
		t.Fatalf("s3_generation must be present: %s", body)
	}
	if gotAuth != "Bearer internal-token" || gotTS == "" || gotReqID == "" {
		t.Fatalf("internal headers: auth=%q ts=%q reqid=%q", gotAuth, gotTS, gotReqID)
	}
}

func TestOpsReMeAgentsL1Only(t *testing.T) {
	h := newOpsReMeHandler("http://127.0.0.1:1", "tok")
	cases := []*authpkg.CallerIdentity{
		nil,
		{Role: authpkg.RoleHuman, HumanPermissionLevel: 2},
		{Role: authpkg.RoleHuman, HumanPermissionLevel: 3},
		{Role: authpkg.RoleManager},
		{Role: authpkg.RoleTeamLeader},
		{Role: authpkg.RoleWorker},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		h.Agents(rec, callerReq(t, c))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("caller %+v: status = %d, want 403", c, rec.Code)
		}
	}
}

func TestOpsReMeAgentsUpstreamFailureIs502(t *testing.T) {
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer svc.Close()
	h := newOpsReMeHandler(svc.URL, "tok")
	rec := httptest.NewRecorder()
	h.Agents(rec, callerReq(t, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin}))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
}
