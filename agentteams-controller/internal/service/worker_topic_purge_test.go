package service

import (
	"encoding/json"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"testing"
)

func TestWorkerTopicPurge(t *testing.T) {
	ctx := t.Context()
	mem := ossfake.NewMemory()
	s := WorkerMatrixStore{Storage: mem}
	state, etag, err := s.Start(ctx, "lead", WorkerStart{InstanceID: "local", ProcessID: "one", Runtime: "codex"}, "")
	if err != nil {
		t.Fatal(err)
	}
	var keep, remove []string
	for _, room := range []string{"!topic:test", "!main:test"} {
		input := WorkerMatrixInput{SchemaVersion: 1, Kind: "WorkerMatrixEvent", MemberPrefix: state.MemberPrefix, RoomID: room, EventID: "$evt"}
		key := WorkerMatrixEventKey(room, input.EventID)
		state.Pending = append(state.Pending, key)
		state.Rooms[room] = WorkerMatrixRoom{}
		data, _ := json.Marshal(input)
		files := []string{state.MemberPrefix + "/runtime/matrix/events/" + key + ".json", input.ResultPrefix() + "x", state.MemberPrefix + "/runtime/sessions/codex/" + WorkerMessageSessionKey(state.MemberPrefix, room, input.EventID) + ".json"}
		for _, runtime := range []string{"qwenpaw", "hermes", "claudecode", "deepseek-harness", "openhuman"} {
			files = append(files, state.MemberPrefix+"/runtime/sessions/"+runtime+"/"+WorkerMessageSessionKey(state.MemberPrefix, room, input.EventID)+".json")
		}
		for _, file := range files {
			if err = mem.PutObject(ctx, file, data); err != nil {
				t.Fatal(err)
			}
		}
		if room == "!topic:test" {
			remove = files
		} else {
			keep = files
		}
	}
	if _, _, err = s.commit(ctx, state, etag); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = s.PurgeTopic(ctx, "lead", "!topic:test"); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range remove {
		if _, e := mem.GetObject(ctx, file); e == nil {
			t.Error(file)
		}
	}
	for _, file := range keep {
		if _, e := mem.GetObject(ctx, file); e != nil {
			t.Error(file)
		}
	}
	after, _, err := s.Load(ctx, "lead")
	if err != nil || len(after.Pending) != 1 || len(after.Rooms) != 1 || after.Pending[0] != WorkerMatrixEventKey("!main:test", "$evt") {
		t.Fatal(after, err)
	}
}
