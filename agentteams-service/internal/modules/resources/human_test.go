package resources

import (
	"encoding/json"
	"testing"
)

const humanDocJSON = `{
  "metadata": {"name": "alice", "labels": {"agentteams.io/system-admin": "true"}},
  "spec": {
    "displayName": "Alice", "email": "alice@example.com", "permissionLevel": 1,
    "accessibleTeams": ["team-a"], "accessibleWorkers": ["w1"],
    "capabilities": ["cap-x"], "note": "note",
    "modelAccess": {"scopes": [{"role": "worker", "table": "tab-1"}]}
  },
  "status": {"phase": "Active", "matrixUserID": "@alice:mtx", "initialPassword": "one-shot", "rooms": ["!r:mtx"], "message": "ok"}
}`

// TestHumanResponseControllerShape pins the HumanResponse field order and
// the detail/list initialPassword rule.
func TestHumanResponseControllerShape(t *testing.T) {
	rec := &HumanRecord{Username: "alice", Document: []byte(humanDocJSON)}
	got, err := json.Marshal(rec.Response(true))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"systemAdmin":true,"name":"alice","phase":"Active","displayName":"Alice","email":"alice@example.com","permissionLevel":1,"accessibleTeams":["team-a"],"accessibleWorkers":["w1"],"capabilities":["cap-x"],"note":"note","matrixUserID":"@alice:mtx","initialPassword":"one-shot","rooms":["!r:mtx"],"message":"ok","modelAccess":{"scopes":[{"role":"worker","table":"tab-1"}]}}`
	if string(got) != want {
		t.Fatalf("human response mismatch: got=%s want=%s", got, want)
	}

	listGot, _ := json.Marshal(rec.Response(false))
	if string(listGot) == want {
		t.Fatal("list response must omit initialPassword")
	}
	var list map[string]any
	_ = json.Unmarshal(listGot, &list)
	if _, ok := list["initialPassword"]; ok {
		t.Fatal("list response leaked initialPassword")
	}
	if list["systemAdmin"] != true || list["phase"] != "Active" {
		t.Fatalf("list response = %v", list)
	}

	empty := (&HumanRecord{Username: "bob"}).Response(true)
	if empty.Name != "bob" || empty.Phase != "Pending" || empty.PermissionLevel != 0 {
		t.Fatalf("empty human = %+v", empty)
	}
}
