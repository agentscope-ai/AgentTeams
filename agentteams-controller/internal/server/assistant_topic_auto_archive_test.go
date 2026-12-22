package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

func TestIdleAssistantTopicDirectories(t *testing.T) {
	coord, _, _ := assistantFixture(t, "codex")
	deps := coord.deps
	deps.OSS = ossfake.NewMemory()
	now := time.Now()
	old := now.Add(-16 * 24 * time.Hour).UnixMilli()
	recent := now.Add(-time.Hour).UnixMilli()
	key := "teams/alpha/roles/leader/users/" + strings.Repeat("a", 32) + "/topics/" + strings.Repeat("b", 64) + ".json"
	in := []assistantTopic{
		{ID: "idle", RoomID: "!old:s", CreatedAt: old},
		{ID: "active", RoomID: "!recent:s", CreatedAt: old},
		{ID: "restored", RoomID: "!restored:s", CreatedAt: old, RestoredAt: recent},
		{ID: "unavailable", RoomID: "!unknown:s", CreatedAt: old},
		{ID: "archived", RoomID: "!archived:s", ArchivedAt: old, CreatedAt: old},
		{ID: "deleted", Deleted: true},
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("unexpected mutation %s", r.Method)
		}
		ts := old
		switch r.URL.Path {
		case "/_synapse/admin/v1/rooms/!recent:s/messages":
			ts = recent
		case "/_synapse/admin/v1/rooms/!old:s/messages":
		case "/_synapse/admin/v1/rooms/!unknown:s/messages":
			w.WriteHeader(503)
			return
		default:
			t.Errorf("unexpected history lookup %s", r.URL.Path)
		}
		fmt.Fprintf(w, `{"chunk":[{"type":"m.room.message","origin_server_ts":%d,"content":{"msgtype":"m.text","body":"progress"}}]}`, ts)
	}))
	defer upstream.Close()
	deps.MatrixConfig.ServerURL = upstream.URL
	a := NewAssistantHandler(deps)
	if _, err := a.save(t.Context(), key, in, ""); err != nil {
		t.Fatal(err)
	}
	h := NewTaskRoomArchiveHandler(deps)
	h.adminToken = func(context.Context) (string, error) { return "fixture", nil }
	if err := h.archiveIdleTopics(t.Context(), now, 15*24*time.Hour); err == nil {
		t.Error("should report the failed history lookup")
	}
	var out []assistantTopic
	if _, err := a.load(t.Context(), key, &out); err != nil || len(out) != len(in) {
		t.Fatal(err, out)
	}
	in[0].ArchivedAt = now.UnixMilli()
	for i := range out {
		if out[i] != in[i] {
			t.Errorf("topic %s was %+v", in[i].ID, out[i])
		}
	}
}
