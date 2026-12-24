package resources

import (
	"encoding/json"
	"reflect"
	"testing"
)

func mustObject(t *testing.T, raw []byte, path ...string) map[string]any {
	t.Helper()
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("decode merged document: %v", err)
	}
	cur := root
	for _, key := range path {
		next, ok := cur[key].(map[string]any)
		if !ok {
			t.Fatalf("missing object at %v in %s", path, raw)
		}
		cur = next
	}
	return cur
}

func TestMergeProjectionDocumentTeam(t *testing.T) {
	merged, err := mergeProjectionDocument(
		[]byte(`{"metadata":{"name":"team-a","uid":"uid-1","annotations":{"x":"y"}},"spec":{"description":"old","workerMembers":[{"name":"w1","role":"worker"}],"channelPolicy":{"custom":"keep"}},"status":{"phase":"Old","members":[{"name":"w1"}]}}`),
		[]byte(`{"metadata":{"name":"team-a"},"spec":{"teamName":"Team A"},"status":{"phase":"Running"}}`),
		reflect.TypeOf(TeamSpec{}), reflect.TypeOf(TeamStatus{}), nil, nil,
	)
	if err != nil {
		t.Fatalf("merge team: %v", err)
	}
	meta := mustObject(t, merged, "metadata")
	if meta["uid"] != "uid-1" || meta["annotations"].(map[string]any)["x"] != "y" {
		t.Fatalf("metadata not preserved: %v", meta)
	}
	spec := mustObject(t, merged, "spec")
	if spec["description"] != "" || spec["teamName"] != "Team A" {
		t.Fatalf("known spec fields not authoritative: %v", spec)
	}
	if spec["workerMembers"] != nil || spec["channelPolicy"].(map[string]any)["custom"] != "keep" {
		t.Fatalf("spec merge = %v", spec)
	}
	status := mustObject(t, merged, "status")
	if status["phase"] != "Running" || status["members"] != nil {
		t.Fatalf("status merge = %v", status)
	}
}

func TestMergeProjectionDocumentHuman(t *testing.T) {
	doc := humanDocumentFromResponse(HumanResponse{
		Name: "alice", DisplayName: "Alice", PermissionLevel: 2, Phase: "Pending",
	})
	incoming, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("encode human response: %v", err)
	}
	merged, err := mergeProjectionDocument(
		[]byte(`{"metadata":{"name":"alice","uid":"uid-1","labels":{"agentteams.io/system-admin":"true"},"annotations":{"x":"y"}},"spec":{"displayName":"Old","username":"alice","accessibleTeams":["t1"],"workspaceScope":{"custom":"keep"}},"status":{"phase":"Old","managerRooms":{"manager":"!dm"},"message":"old"}}`),
		incoming,
		reflect.TypeOf(HumanDocument{}.Spec), reflect.TypeOf(HumanDocument{}.Status),
		[]string{"labels"}, []string{"username", "managerRooms"},
	)
	if err != nil {
		t.Fatalf("merge human: %v", err)
	}
	meta := mustObject(t, merged, "metadata")
	labels := meta["labels"].(map[string]any)
	if len(labels) != 0 || meta["uid"] != "uid-1" || meta["annotations"].(map[string]any)["x"] != "y" {
		t.Fatalf("metadata merge = %v", meta)
	}
	spec := mustObject(t, merged, "spec")
	if spec["displayName"] != "Alice" || spec["accessibleTeams"] != nil || spec["username"] != "alice" {
		t.Fatalf("spec merge = %v", spec)
	}
	if spec["workspaceScope"].(map[string]any)["custom"] != "keep" {
		t.Fatalf("unknown spec field lost: %v", spec)
	}
	status := mustObject(t, merged, "status")
	if status["managerRooms"].(map[string]any)["manager"] != "!dm" || status["message"] != "" {
		t.Fatalf("status merge = %v", status)
	}
}
