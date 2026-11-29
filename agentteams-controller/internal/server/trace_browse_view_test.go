package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func TestTraceBrowseListAggregatesOnlyTheVisiblePage(t *testing.T) {
	h := tracingFixture(t)
	first, second := strings.Repeat("a", 32), strings.Repeat("b", 32)
	var observations atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/public/traces":
			if filter := r.URL.Query().Get("filter"); !strings.Contains(filter, "team:alpha") || !strings.Contains(filter, "2026-11-29T10:00:00Z") || !strings.Contains(filter, "2026-11-29T11:00:00Z") {
				t.Error("missing team/time filter")
			}
			fmt.Fprintf(w, `{"data":[{"id":%q,"userId":"worker","timestamp":"2026-11-29T10:15:00Z","metadata":{"agentteams.team.id":"alpha"}},{"id":%q,"userId":"worker","name":"worker.turn","timestamp":"2026-11-29T10:10:00Z","metadata":{"agentteams.team.id":"alpha"}}],"meta":{"totalPages":1}}`, first, second)
		case "/api/public/metrics":
			filter := r.URL.Query().Get("query")
			if strings.Contains(filter, first) || !strings.Contains(filter, second) {
				t.Error("queried metrics outside selected page")
			}
			if strings.Contains(filter, "latency") {
				fmt.Fprintf(w, `{"data":[{"traceId":%q,"name":"worker.turn","count_count":"1","max_latency":"500"}]}`, second)
				return
			}
			fmt.Fprintf(w, `{"data":[{"traceId":%q,"type":"GENERATION","level":"DEFAULT","count_count":"2","sum_totalTokens":"120","min_totalTokens":"60"},{"traceId":%q,"type":"GENERATION","level":"ERROR","count_count":"1","sum_totalTokens":"0","min_totalTokens":"0"},{"traceId":%q,"type":"TOOL","level":"ERROR","count_count":"1"},{"traceId":%q,"type":"TOOL","level":"DEFAULT","count_count":"3"}]}`, second, second, second, second)
		default:
			observations.Add(1)
			http.Error(w, "unexpected", 500)
		}
	}))
	defer backend.Close()
	saveTraceBackend(t, h, backend.URL)
	req := withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/traces?view=summary&team=alpha&worker=worker&page=2&limit=1&since=2026-11-29T10:00:00Z&until=2026-11-29T11:00:00Z", nil), &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Team: "alpha"})
	rec := httptest.NewRecorder()
	h.ListTraces(rec, req)
	var result struct {
		Data []struct {
			ID, EndTime string
			Stats       traceListStats
		}
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || len(result.Data) != 1 || result.Data[0].ID != second || observations.Load() != 0 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	data := result.Data[0]
	if data.Stats.ModelCalls != 3 || data.Stats.FailedModels != 1 || data.Stats.ToolCalls != 4 || data.Stats.FailedTools != 1 || data.Stats.Tokens == nil || *data.Stats.Tokens != 120 || !data.Stats.TokenPartial || data.EndTime != "2026-11-29T10:10:00.5Z" {
		t.Fatalf("bad list row: %+v", data)
	}
}

func TestTraceBrowseUsesOnePageAndAuthorizesSingleSpan(t *testing.T) {
	h := tracingFixture(t)
	id, foreign := strings.Repeat("a", 32), strings.Repeat("b", 32)
	var pages, spans atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/public/traces":
			filter := r.URL.Query().Get("filter")
			if strings.Contains(filter, foreign) {
				fmt.Fprintf(w, `{"data":[{"id":%q,"userId":"worker","metadata":{"agentteams.team.id":"beta"}}]}`, foreign)
				return
			}
			if !strings.Contains(filter, id) || r.URL.Query().Get("fields") != "core,io" {
				t.Error("trace authorization lookup was not bounded")
			}
			fmt.Fprintf(w, `{"data":[{"id":%q,"userId":"worker","metadata":{"agentteams.team.id":"alpha"}}]}`, id)
		case "/api/public/observations":
			pages.Add(1)
			if q := r.URL.Query(); q.Get("page") != "2" || q.Get("limit") != "25" || !strings.Contains(q.Get("filter"), id) {
				t.Error("expected one bounded observation page")
			}
			fmt.Fprintf(w, `{"data":[{"id":"s1","traceId":%q,"input":"on-demand-only"}],"meta":{"totalPages":3}}`, id)
		case "/api/public/observations/s1":
			spans.Add(1)
			fmt.Fprintf(w, `{"id":"s1","traceId":%q,"output":"on-demand-only"}`, id)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer backend.Close()
	saveTraceBackend(t, h, backend.URL)
	call := func(id, query string) *httptest.ResponseRecorder {
		req := withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/traces/"+id+"?"+query, nil), &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Team: "alpha"})
		req.SetPathValue("traceId", id)
		rec := httptest.NewRecorder()
		h.GetTrace(rec, req)
		return rec
	}
	if rec := call(id, "view=timeline&page=2"); rec.Code != 200 || strings.Contains(rec.Body.String(), "on-demand-only") || pages.Load() != 1 || spans.Load() != 0 {
		t.Fatalf("timeline %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(foreign, "view=span&span_id=s1"); rec.Code != 404 || spans.Load() != 0 {
		t.Fatalf("foreign detail %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(id, "view=span&span_id=s1"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "on-demand-only") || spans.Load() != 1 {
		t.Fatalf("span detail %d %s", rec.Code, rec.Body.String())
	}
}

func TestTraceBrowseStopsAfterAuthorizedLookAhead(t *testing.T) {
	h := tracingFixture(t)
	first, second := strings.Repeat("a", 32), strings.Repeat("b", 32)
	var discovery atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/public/traces":
			if discovery.Add(1) != 1 {
				t.Error("must not load all 400 upstream pages")
			}
			fmt.Fprintf(w, `{"data":[{"id":%q,"userId":"worker","metadata":{"agentteams.team.id":"alpha"}},{"id":%q,"userId":"worker","metadata":{"agentteams.team.id":"alpha"}}],"meta":{"totalPages":400}}`, first, second)
		case "/api/public/metrics":
			fmt.Fprint(w, `{"data":[]}`)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer backend.Close()
	saveTraceBackend(t, h, backend.URL)
	req := withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/traces?view=summary&limit=1&team=alpha", nil), &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Team: "alpha"})
	rec := httptest.NewRecorder()
	h.ListTraces(rec, req)
	if rec.Code != 200 || discovery.Load() != 1 || !strings.Contains(rec.Body.String(), `"hasMore":true`) ||
		!strings.Contains(rec.Body.String(), `"totalExact":false`) || strings.Contains(rec.Body.String(), second) {
		t.Fatalf("unexpected list: %d %s", rec.Code, rec.Body.String())
	}
}
