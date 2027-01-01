package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLangfuseRoomUsage(t *testing.T) {
	for _, scenario := range []string{"usage", "foreign-room", "foreign-trace", "failed-page"} {
		t.Run(scenario, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/public/traces" {
					if r.URL.Query().Get("tags") != "room:!r:test" {
						t.Error("missing room filter")
					}
					tag := "room:!r:test"
					if scenario == "foreign-room" {
						tag = "room:!other:test"
					}
					fmt.Fprintf(w, `{"meta":{"totalPages":1},"data":[{"id":"a","userId":"one","tags":[%q]},{"id":"b","userId":"two","tags":[%q]}]}`, tag, tag)
					return
				}
				if scenario == "foreign-room" {
					t.Error("read observations for another room")
				}
				if scenario == "failed-page" && r.URL.Query().Get("page") == "2" {
					w.WriteHeader(503)
					return
				}
				id := "a"
				if scenario == "foreign-trace" {
					id = "unrelated"
				}
				fmt.Fprintf(w, `{"meta":{"totalPages":2},"data":[
 {"id":"1","traceId":%q,"type":"GENERATION","startTime":"2026-12-31T01:01:00Z","usageDetails":{"total":10,"input":1,"output":2,"input_cached_tokens":7}},
 {"id":"2","traceId":"a","type":"AGENT","startTime":"2026-12-31T01:01:00Z","usageDetails":{"total":10}},
 {"id":"3","traceId":"b","type":"AGENT","startTime":"2026-12-31T01:02:00Z","usageDetails":{"total":6,"output":4}}]}`, id)
			}))
			defer srv.Close()
			u, err := (langfuseQuery{LangfuseURL: srv.URL}).roomTokens(t.Context(), "!r:test")
			if scenario != "usage" {
				if err == nil {
					t.Fatal("expected failure")
				}
				return
			}
			if err != nil || u.Input != 10 || u.Output != 6 || u.Cached != 7 || u.Turns != 2 || u.Workers["one"] != 10 || u.Workers["two"] != 6 {
				t.Fatalf("%+v %v", u, err)
			}
		})
	}
}
