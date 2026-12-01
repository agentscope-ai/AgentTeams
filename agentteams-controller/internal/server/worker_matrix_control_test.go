package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

func TestGroupControlSettlementDoesNotReplayTheNativeAction(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	_, etag, _ := f.h.store.Load(t.Context(), "runtime-alice")
	input := service.WorkerMatrixInput{RoomID: "!room:test", EventID: "$control", Intent: "control",
		Input: service.WorkerMatrixContent{Sender: "@human:test", Type: "com.agentteams.group_control",
			Content: map[string]any{"version": 1, "action": "steer", "body": "additional input",
				"targets": []any{map[string]any{"agent_id": "@alice:test", "run_id": "run"}}}}}
	if _, _, err := f.h.store.Ingest(t.Context(), "runtime-alice", f.start, etag, service.WorkerMatrixConsumer{}, []service.WorkerMatrixInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	key := service.WorkerMatrixEventKey(input.RoomID, input.EventID)
	call := func(action, status string) map[string]any {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"action": action, "status": status,
			"instance_id": f.start.InstanceID, "process_id": f.start.ProcessID})
		r := withCaller(httptest.NewRequest("POST", "/api/v1/runtime/matrix/events/"+key+"/group-control", strings.NewReader(string(body))),
			&authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alice"})
		r.SetPathValue("key", key)
		r.Header.Set("X-AgentTeams-Process-ID", f.start.ProcessID)
		w := httptest.NewRecorder()
		f.h.UpdateGroupControl(w, r)
		return sessionBody(t, w)
	}
	if call("claim", "")["apply"] != true || call("claim", "")["apply"] != false {
		t.Fatal("repeated requests must claim the native operation once")
	}
	call("finish", "accepted")
	if call("claim", "")["status"] != "accepted" {
		t.Fatal("retry must recover the durable result")
	}
	call("ack", "")
	state, _, err := f.h.store.Load(t.Context(), "runtime-alice")
	if err != nil || len(state.Pending) != 1 || state.Pending[0] != f.key {
		t.Fatalf("expected only the original ordinary message pending: %+v %v", state, err)
	}
}
