package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func TestMainTaskTraceViewLoadsAggregateAgentPageAndSingleSpan(t *testing.T) {
	h := tracingFixture(t)
	if err := h.oss.PutObject(t.Context(), "teams/alpha/shared/tasks/main/meta.json", []byte(`{"task_id":"main","task_kind":"main","team_id":"alpha","status":"in_progress","tasks":[{"task_id":"exec-one"}]}`)); err != nil {
		t.Fatal(err)
	}
	good := strings.Repeat("a", 32)
	foreign := strings.Repeat("b", 32)
	var metrics, pages, bodies atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/public/traces":
			if got := r.URL.Query().Get("fields"); got != "core,io" {
				t.Errorf("discovery fields = %q", got)
			}
			rows := []map[string]any{}
			for _, p := range [][2]string{{good, "alpha"}, {foreign, "other"}} {
				rows = append(rows, map[string]any{"id": p[0], "userId": "deleted-worker", "timestamp": "2026-11-29T10:04:00Z", "metadata": map[string]any{"agentteams.main_task.id": "main", "agentteams.task.id": "exec-one", "agentteams.team.id": p[1]}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": rows, "meta": map[string]int{"totalPages": 1}})
		case "/api/public/metrics":
			metrics.Add(1)
			var payload map[string]any
			if err := json.Unmarshal([]byte(r.URL.Query().Get("query")), &payload); err != nil {
				t.Error(err)
			}
			if want := fmt.Sprintf(`"value":["%s"]`, good); !strings.Contains(r.URL.Query().Get("query"), want) || strings.Contains(r.URL.Query().Get("query"), foreign) {
				t.Error("aggregate not correctly scoped")
			}
			fmt.Fprintf(w, `{"data":[{"traceId":%q,"type":"SPAN","level":"ERROR","count_count":"7040","sum_totalTokens":"0"},{"traceId":%q,"type":"GENERATION","level":"DEFAULT","count_count":"109","sum_totalTokens":"9403384"}]}`, good, good)
		case "/api/public/observations":
			pages.Add(1)
			q := r.URL.Query()
			if q.Get("limit") != "25" || q.Get("page") != "2" || !strings.Contains(q.Get("filter"), good) || strings.Contains(q.Get("filter"), foreign) || !strings.Contains(q.Get("filter"), "http.request") {
				t.Errorf("bad page contract: %v", q)
			}
			fmt.Fprintf(w, `{"data":[{"id":"s1","traceId":%q,"type":"GENERATION","name":"model","input":"private-input","output":"private-output","metadata":{"x":"never-in-timeline"},"usageDetails":{"total":12}}],"meta":{"totalPages":9}}`, good)
		case "/api/public/observations/s1":
			bodies.Add(1)
			fmt.Fprintf(w, `{"id":"s1","traceId":%q,"input":"private-input"}`, good)
		case "/api/public/observations/mismatch":
			bodies.Add(1)
			fmt.Fprintf(w, `{"id":"mismatch","traceId":%q,"input":"foreign-content"}`, foreign)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer backend.Close()
	saveTraceBackend(t, h, backend.URL)
	call := func(team, query string) *httptest.ResponseRecorder {
		req := withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/tasks/main/trace-view?team=alpha&"+query, nil), &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Team: team, Username: "leader"})
		req.SetPathValue("id", "main")
		w := httptest.NewRecorder()
		h.GetMainTaskTraceView(w, req)
		return w
	}
	summary := call("alpha", "view=summary")
	var overview taskTraceOverview
	if summary.Code != 200 || json.Unmarshal(summary.Body.Bytes(), &overview) != nil || overview.Total.Tokens != 9403384 || overview.Total.ErrorSpans != 7040 || len(overview.Agents) != 1 || !overview.MetricsAvailable || metrics.Load() != 1 || pages.Load() != 0 || bodies.Load() != 0 || summary.Body.Len() > 1500 {
		t.Fatalf("summary contract: %d %s", summary.Code, summary.Body.String())
	}
	page := call("alpha", "view=timeline&agent=deleted-worker&page=2")
	if page.Code != 200 || pages.Load() != 1 || bodies.Load() != 0 || !strings.Contains(page.Body.String(), `"tokens":12`) {
		t.Fatalf("timeline: %d %s", page.Code, page.Body.String())
	}
	for _, forbidden := range []string{"private-input", "private-output", "never-in-timeline"} {
		if strings.Contains(page.Body.String(), forbidden) {
			t.Fatal("timeline leaked body")
		}
	}
	if denied := call("alpha", "view=span&trace_id="+foreign+"&span_id=s1"); denied.Code != 404 || bodies.Load() != 0 {
		t.Fatalf("foreign trace queried: %d", denied.Code)
	}
	if denied := call("beta", "view=span&trace_id="+good+"&span_id=s1"); denied.Code == 200 || bodies.Load() != 0 {
		t.Fatal("unauthorized caller reached backend detail")
	}
	if mismatch := call("alpha", "view=span&trace_id="+good+"&span_id=mismatch"); mismatch.Code != 404 || strings.Contains(mismatch.Body.String(), "foreign-content") {
		t.Fatal("foreign observation exposed")
	}
	if span := call("alpha", "view=span&trace_id="+good+"&span_id=s1"); span.Code != 200 || !strings.Contains(span.Body.String(), "private-input") {
		t.Fatalf("detail: %d %s", span.Code, span.Body.String())
	}
}

func TestTaskTraceOverviewNeverFallsBackToFullBodies(t *testing.T) {
	id := strings.Repeat("1", 32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/public/metrics" {
			t.Errorf("unexpected fallback %s", r.URL.Path)
		}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	out := makeTaskTraceOverview(t.Context(), langfuseQuery{LangfuseURL: server.URL}, taskTraceBundle{TaskID: "task", QueriedAt: "2026-11-29T11:00:00Z"}, []string{id}, map[string]map[string]any{id: {"userId": "worker", "timestamp": "2026-11-29T10:05:00Z"}})
	if out.MetricsAvailable || len(out.Agents) != 1 || out.Total.Traces != 1 {
		t.Fatalf("lost trace discovery: %+v", out)
	}
}

func TestTaskTraceViewRejectsUnsafeInputs(t *testing.T) {
	for _, test := range []string{"view=all", "view=timeline", "view=timeline&agent=a&page=0", "view=summary&trace_page=50000", "view=span&trace_id=bad&span_id=abc", "view=span&trace_id=" + strings.Repeat("a", 32) + "&span_id=../x"} {
		values, _ := url.ParseQuery(test)
		if _, err := parseTaskTraceView(values); err == nil {
			t.Errorf("accepted %s", test)
		}
	}
}
