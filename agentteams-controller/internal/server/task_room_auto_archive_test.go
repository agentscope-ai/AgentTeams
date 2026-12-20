package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

func TestArchiveWindow(t *testing.T) {
	for input, want := range map[string]int{"": 15, "0": 0, "1": 1, "365": 365, "-1": -1, "366": -1, "bad": -1} {
		got, err := archiveWindow(input)
		if (err != nil) != (want < 0) || (err == nil && got != time.Duration(want)*24*time.Hour) {
			t.Errorf("%q: %v, %v", input, got, err)
		}
	}
}

func TestEffectiveRoomMessage(t *testing.T) {
	for raw, want := range map[string]bool{
		`{"msgtype":"m.text","body":"follow up"}`:                                       true,
		`{"msgtype":"m.text","body":"  "}`:                                              false,
		`{"msgtype":"m.image","url":"mxc://a/b"}`:                                       true,
		`{"msgtype":"m.file","body":"result.zip"}`:                                      true,
		`{"msgtype":"m.notice","body":"Worker went offline"}`:                           false,
		`{"msgtype":"m.notice","body":"Tool result: done"}`:                             true,
		`{"msgtype":"m.text","body":"dispatch","org.agentteams.coordination":{}}`:       false,
		`{"msgtype":"m.text","body":"ping","org.agentteams.heartbeat":{}}`:              false,
		`{"msgtype":"m.text","body":"online","org.agentteams.presence":{}}`:             false,
		`{"msgtype":"m.notice","org.agentteams.run":{"blocks":[{"type":"thinking"}]}}`:  true,
		`{"msgtype":"m.notice","org.agentteams.run":{"blocks":[{"type":"tool_call"}]}}`: true,
		`{"m.new_content":{"org.agentteams.run":{"blocks":[{"type":"tool_result"}]}}}`:  true,
	} {
		var c map[string]any
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			t.Fatal(err)
		}
		if effectiveRoomMessage(c) != want {
			t.Errorf("%s: want %v", raw, want)
		}
	}
}

func TestAutoArchiveTaskRooms(t *testing.T) {
	now := time.Now().UTC()
	const window = 15 * 24 * time.Hour
	cutoff := now.Add(-window)
	for _, tc := range []struct {
		name string
		want int
	}{
		{"boundary", 1}, {"recent", 0}, {"encrypted", 0}, {"restored", 0}, {"running", 0}, {"active child", 0}, {"archived", 0}, {"wrong task", 0}, {"wrong team", 0}, {"unreadable", 0}, {"missing history", 0}, {"repeated cursor", 0}, {"no messages", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := ossfake.NewMemory()
			status := "completed"
			if tc.name == "running" {
				status = "in_progress"
			}
			put := func(id, body string) {
				if err := store.PutObject(t.Context(), "shared/tasks/"+id+"/meta.json", []byte(body)); err != nil {
					t.Fatal(err)
				}
			}
			put("main", fmt.Sprintf(`{"task_id":"main","status":%q,"task_kind":"main","room_id":"room:!task:test","completed_at":%q}`, status, cutoff.Add(-time.Hour).Format(time.RFC3339)))
			if tc.name == "active child" {
				put("child", `{"task_id":"child","main_task_id":"main","status":"in_progress"}`)
			}
			if tc.name == "restored" {
				audit.NewClient(store).Record(t.Context(), audit.Event{Action: "task_room_unarchive", Target: "!task:test", When: now.Add(-time.Hour)})
			}
			writes := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer fixture" {
					t.Error("missing admin token")
				}
				switch {
				case strings.HasSuffix(r.URL.Path, "/!task:test/archive"):
					if r.Method == "POST" {
						writes++
						fmt.Fprint(w, "{}")
						return
					}
					id, team := "main", ""
					if tc.name == "wrong task" {
						id = "other"
					}
					if tc.name == "wrong team" {
						team = "other"
					}
					fmt.Fprintf(w, `{"is_task_room":true,"archived":%t,"room_meta":{"roomKind":"task_room","taskId":%q,"teamName":%q}}`, tc.name == "archived", id, team)
				case r.URL.Path == "/_synapse/admin/v1/rooms/!task:test/messages":
					if r.URL.Query().Get("dir") != "b" {
						t.Error("expected newest first")
					}
					if tc.name == "unreadable" {
						w.WriteHeader(403)
						return
					}
					if tc.name == "missing history" {
						fmt.Fprint(w, "{}")
						return
					}
					if r.URL.Query().Get("from") == "" || tc.name == "repeated cursor" {
						fmt.Fprint(w, `{"chunk":[{"type":"m.room.name"},{"type":"m.room.member"},{"type":"m.presence"},{"type":"m.reaction"},{"type":"m.receipt"},{"type":"m.room.message","content":{"msgtype":"m.notice","body":"Worker online"}}],"end":"next"}`)
						return
					}
					if tc.name == "no messages" {
						fmt.Fprint(w, `{"chunk":[]}`)
						return
					}
					ts, kind := cutoff.UnixMilli(), "m.room.message"
					if tc.name == "recent" {
						ts++
					}
					if tc.name == "encrypted" {
						ts++
						kind = "m.room.encrypted"
					}
					fmt.Fprintf(w, `{"chunk":[{"type":%q,"origin_server_ts":%d,"content":{"msgtype":"m.text","body":"result"}}]}`, kind, ts)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
				}
			}))
			defer upstream.Close()
			h := NewTaskRoomArchiveHandler(ServerDeps{OSS: store, MatrixConfig: matrix.Config{ServerURL: upstream.URL}})
			h.adminToken = func(context.Context) (string, error) { return "fixture", nil }
			if err := h.archiveIdleRooms(t.Context(), now, window); err != nil {
				t.Fatal(err)
			}
			if writes != tc.want {
				t.Fatalf("archive calls %d, want %d", writes, tc.want)
			}
		})
	}
}
