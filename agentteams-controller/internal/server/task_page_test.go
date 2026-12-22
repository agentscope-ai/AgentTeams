package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
)

func TestTaskPageScopesAndOffsets(t *testing.T) {
	rows := []teamTask{
		{projectTaskMeta: projectTaskMeta{TaskID: "a"}, MainTaskID: "a", RoomID: "room:!a"},
		{projectTaskMeta: projectTaskMeta{TaskID: "step"}, MainTaskID: "a"},
		{projectTaskMeta: projectTaskMeta{TaskID: "b"}, MainTaskID: "b"},
		{projectTaskMeta: projectTaskMeta{TaskID: "c"}, MainTaskID: "c", Deleted: true},
		{projectTaskMeta: projectTaskMeta{TaskID: "removed-child"}, MainTaskID: "c"},
		{projectTaskMeta: projectTaskMeta{TaskID: "d"}, MainTaskID: "d"},
		{projectTaskMeta: projectTaskMeta{TaskID: "gone"}, RoomID: "!gone"},
	}
	states := map[string]roomLifecycle{"!a": {archived: true}, "!gone": {deleted: true}}
	for _, tc := range []struct {
		query string
		total int
		first string
		count int
		next  any
	}{
		{"limit=1", 2, "b", 1, 1}, {"from=1&limit=1", 2, "d", 1, nil}, {"from=9", 2, "", 0, nil},
		{"scope=archived&limit=1", 1, "a", 2, nil}, {"scope=all&limit=1", 3, "a", 2, 1}, {"scope=all&from=1", 3, "b", 2, nil},
	} {
		p, e := parseTaskQuery(httptest.NewRequest("GET", "/?"+tc.query, nil))
		if e != nil {
			t.Fatal(e)
		}
		result := p.page(rows, states, 0)
		got := result["tasks"].([]teamTask)
		if result["total"] != tc.total || result["next_from"] != tc.next || result["has_more"] != (tc.next != nil) || len(got) != tc.count || len(got) > 0 && got[0].TaskID != tc.first || tc.first == "a" && !got[1].Archived {
			t.Errorf("%s: %+v", tc.query, result)
		}
	}
	for _, q := range []string{"from=-1", "limit=0", "limit=201", "scope=deleted", "from=bad"} {
		if _, e := parseTaskQuery(httptest.NewRequest("GET", "/?"+q, nil)); e == nil {
			t.Error(q)
		}
	}
}

func TestTaskPageMatrixIndex(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer service-admin" {
			t.Error("unexpected identity")
		}
		switch r.URL.Path {
		case "/_matrix/client/v3/joined_rooms":
			w.Write([]byte(`{"joined_rooms":["!live"]}`))
		case "/_matrix/client/unstable/org.agentteams/rooms/archived":
			w.Write([]byte(`{"rooms":[{"room_id":"!old"}]}`))
		default:
			if strings.Contains(r.URL.Path, "gone") {
				w.WriteHeader(404)
				w.Write([]byte(`{"errcode":"M_NOT_FOUND"}`))
				return
			}
			if strings.Contains(r.URL.Path, "unknown") {
				w.WriteHeader(503)
				return
			}
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer upstream.Close()
	h := NewTaskRoomArchiveHandler(ServerDeps{MatrixConfig: matrix.Config{ServerURL: upstream.URL}})
	h.adminToken = func(context.Context) (string, error) { return "service-admin", nil }
	states, e := h.taskRoomStates(t.Context(), []teamTask{{RoomID: "!live"}, {RoomID: "room:!old"}, {RoomID: "!gone"}})
	if e != nil || len(states) != 3 || states["!live"].archived || !states["!old"].archived || !states["!gone"].deleted {
		t.Fatal(states, e)
	}
	if _, e = h.taskRoomStates(t.Context(), []teamTask{{RoomID: "!unknown"}}); e == nil {
		t.Fatal("unknown lifecycle must not appear active")
	}
}
