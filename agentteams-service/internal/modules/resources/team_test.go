package resources

import (
	"encoding/json"
	"testing"
)

const teamDocJSON = `{
  "metadata": {"name": "alpha", "uid": "crd-uid-1"},
  "spec": {
    "description": "Team A",
    "teamName": "Alpha Display",
    "admin": {"name": "admin", "matrixUserId": "@admin:mtx"},
    "humanMembers": [{"name": "h1", "matrixUserId": "@h1:mtx", "role": "coordinator"}],
    "workerMembers": [{"name": "leader", "role": "team_leader"}, {"name": "w1", "role": "worker"}],
    "heartbeatEvery": "30m",
    "subagentModel": "mini",
    "llmStreamFirstContentTimeout": "300s",
    "llmMaxQpm": "60"
  },
  "status": {
    "phase": "Active",
    "teamRoomID": "!team:mtx",
    "leaderDMRoomID": "!dm:mtx",
    "leaderReady": true,
    "readyWorkers": 2,
    "totalWorkers": 3,
    "message": "ok",
    "members": [{"name": "w1", "exposedPorts": [{"port": 8080, "domain": "w1.example"}]}]
  }
}`

// TestTeamResponseControllerShape pins field order and derivation against
// the controller teamToResponse: leader/worker split, exposed-port map,
// EffectiveTeamName fallback and Phase default.
func TestTeamResponseControllerShape(t *testing.T) {
	rec := &TeamRecord{Slug: "alpha", DisplayName: "Alpha", Status: "Active", Document: []byte(teamDocJSON)}
	got, err := json.Marshal(rec.Response())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"name":"alpha","teamName":"Alpha Display","phase":"Active","description":"Team A","admin":{"name":"admin","matrixUserId":"@admin:mtx"},"humanMembers":[{"name":"h1","matrixUserId":"@h1:mtx","role":"coordinator"}],"workerMembers":[{"name":"leader","role":"team_leader"},{"name":"w1","role":"worker"}],"leaderName":"leader","heartbeatEvery":"30m","teamRoomID":"!team:mtx","leaderDMRoomID":"!dm:mtx","leaderReady":true,"readyWorkers":2,"totalWorkers":3,"message":"ok","workerNames":["w1"],"workerExposedPorts":{"w1":[{"port":8080,"domain":"w1.example"}]},"subagentModel":"mini","llmStreamFirstContentTimeout":"300s","llmMaxQpm":"60"}`
	if string(got) != want {
		t.Fatalf("team response mismatch: got=%s want=%s", got, want)
	}
}

// TestTeamResponseCarriesExternalAgentMembers: the roster survives the
// service projection and serializes right after workerMembers, matching the
// controller TeamResponse field order.
func TestTeamResponseCarriesExternalAgentMembers(t *testing.T) {
	doc := `{
  "metadata": {"name": "alpha"},
  "spec": {
    "workerMembers": [{"name": "leader", "role": "team_leader"}],
    "externalAgentMembers": [{"name": "ext-w", "role": "worker"}, {"name": "ext-a", "role": "assistant"}]
  },
  "status": {"phase": "Active"}
}`
	rec := &TeamRecord{Slug: "alpha", Document: []byte(doc)}
	got, err := json.Marshal(rec.Response())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"name":"alpha","teamName":"alpha","phase":"Active","workerMembers":[{"name":"leader","role":"team_leader"}],"externalAgentMembers":[{"name":"ext-w","role":"worker"},{"name":"ext-a","role":"assistant"}],"leaderName":"leader","leaderReady":false,"readyWorkers":0,"totalWorkers":0}`
	if string(got) != want {
		t.Fatalf("response mismatch: got=%s want=%s", string(got), want)
	}
}

// TestTeamDocumentFromResponseKeepsExternalAgentMembers: the controller
// response round-trips the roster through the projection importer.
func TestTeamDocumentFromResponseKeepsExternalAgentMembers(t *testing.T) {
	resp := TeamResponse{
		Name:                 "alpha",
		WorkerMembers:        []TeamWorkerRef{{Name: "leader", Role: "team_leader"}},
		ExternalAgentMembers: []TeamExternalAgentRef{{Name: "ext-a", Role: "assistant"}},
	}
	doc := teamDocumentFromResponse(resp)
	if len(doc.Spec.ExternalAgentMembers) != 1 || doc.Spec.ExternalAgentMembers[0].Name != "ext-a" {
		t.Fatalf("external agents dropped: %#v", doc.Spec.ExternalAgentMembers)
	}
}

// TestTeamResponseFallbacks covers a team without an imported projection and
// a malformed projection: both must render a minimal, valid response.
func TestTeamResponseFallbacks(t *testing.T) {
	rec := &TeamRecord{Slug: "beta", DisplayName: "Beta", Status: "Active"}
	got, err := json.Marshal(rec.Response())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"name":"beta","teamName":"Beta","phase":"Active","workerMembers":null,"leaderName":"","leaderReady":false,"readyWorkers":0,"totalWorkers":0}`
	if string(got) != want {
		t.Fatalf("fallback mismatch: got=%s want=%s", got, want)
	}

	bad := &TeamRecord{Slug: "gamma", Status: "", Document: []byte("{not-json")}
	resp := bad.Response()
	if resp.Name != "gamma" || resp.Phase != "Pending" || resp.TeamName != "gamma" {
		t.Fatalf("malformed fallback = %+v", resp)
	}
}

// TestTeamResponseEmptyTeamName: empty spec.teamName falls back to name.
func TestTeamResponseEmptyTeamName(t *testing.T) {
	doc := `{"metadata":{"name":"delta"},"spec":{},"status":{}}`
	rec := &TeamRecord{Slug: "delta", Document: []byte(doc)}
	resp := rec.Response()
	if resp.TeamName != "delta" || resp.Phase != "Pending" || resp.LeaderName != "" {
		t.Fatalf("empty team = %+v", resp)
	}
	if resp.WorkerMembers != nil {
		t.Fatalf("workerMembers = %v, want nil", resp.WorkerMembers)
	}
}
