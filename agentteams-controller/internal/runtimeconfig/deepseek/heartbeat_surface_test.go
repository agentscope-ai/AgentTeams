package deepseek

import (
	"testing"
)

// TestSurfaceDeclaresHeartbeatField pins the v7 surface contract: the
// heartbeat enable flag is a boolean field (the worker health loop consumes the
// mirrored Worker spec field, not a runtime.yaml scalar).
func TestSurfaceDeclaresHeartbeatField(t *testing.T) {
	surface := New().Surface()
	if surface.SurfaceVersion != "2026-12-16-v13" {
		t.Fatalf("surfaceVersion = %q, want 2026-12-16-v13", surface.SurfaceVersion)
	}
	found := false
	for _, face := range surface.Faces {
		if face.ID != "heartbeat" {
			continue
		}
		for _, field := range face.Fields {
			if field.Key == KeyHeartbeatEnabled {
				if field.Type != "bool" {
					t.Fatalf("heartbeat field type = %q, want bool", field.Type)
				}
				found = true
			}
		}
	}
	if !found {
		t.Fatal("heartbeat face does not declare KeyHeartbeatEnabled")
	}
}

// TestApplyHeartbeatKey pins the document write: one surface write sets both
// the heartbeat and autonomousChecks projections the worker contract carries.
func TestApplyHeartbeatKey(t *testing.T) {
	doc := map[string]any{}
	ok, reason, err := applyKey(doc, KeyHeartbeatEnabled, true)
	if err != nil || !ok || reason != "" {
		t.Fatalf("applyKey = %v %q %v, want true \"\" nil", ok, reason, err)
	}
	desired, _ := doc["desired"].(map[string]any)
	if desired == nil {
		t.Fatal("desired section missing")
	}
	for _, key := range []string{"heartbeat", "autonomousChecks"} {
		section, _ := desired[key].(map[string]any)
		if section == nil || section["enabled"] != true {
			t.Fatalf("%s.enabled = %v, want true", key, section["enabled"])
		}
	}
	if _, _, err := applyKey(doc, KeyHeartbeatEnabled, "true"); err == nil {
		t.Fatal("applyKey accepted a non-boolean heartbeat value")
	}
}

// TestProjectHeartbeatValues pins the read-back projection used by the
// runtime config panel.
func TestProjectHeartbeatValues(t *testing.T) {
	doc := map[string]any{"desired": map[string]any{
		"heartbeat": map[string]any{"enabled": true, "every": "30m"},
	}}
	values := projectValues(doc)
	hb, _ := values["heartbeat"].(map[string]any)
	if hb == nil {
		t.Fatal("projectValues dropped heartbeat")
	}
	if hb["enabled"] != true {
		t.Fatalf("heartbeat.enabled = %v, want true", hb["enabled"])
	}
	if hb["every"] != "30m" {
		t.Fatalf("heartbeat.every = %v, want 30m", hb["every"])
	}
}

// TestSurfaceDeclaresGatewayEndpoint pins the model gateway field: the
// endpoint is a runtime.yaml lever consumed by the per-turn bridge, while the
// model id remains a Worker field.
func TestSurfaceDeclaresGatewayEndpoint(t *testing.T) {
	field, ok := New().Surface().Field(KeyModelBaseURL)
	if !ok {
		t.Fatalf("surface does not declare %s", KeyModelBaseURL)
	}
	if string(field.Applies) != "next-turn" {
		t.Fatalf("model.baseUrl applies = %q, want next-turn", field.Applies)
	}
}

// TestSurfaceDeclaresTurnTimeout pins the v10 runtime limit: the bridge only
// enforces a turn timeout when the mirror sets
// AGENTTEAMS_DSH_TASK_TIMEOUT_SECONDS, so the field must stay a declared
// restart-applied integer with the 1800s default.
func TestSurfaceDeclaresTurnTimeout(t *testing.T) {
	field, ok := New().Surface().Field(KeyRuntimeTurnTimeoutSeconds)
	if !ok {
		t.Fatalf("surface does not declare %s", KeyRuntimeTurnTimeoutSeconds)
	}
	if field.Type != "int" || field.Default != 1800 || string(field.Applies) != "restart" {
		t.Fatalf("turn timeout field = %+v, want int/1800/restart", field)
	}
}

// TestApplyTurnTimeoutKey pins the document write and its bounds.
func TestApplyTurnTimeoutKey(t *testing.T) {
	doc := map[string]any{}
	ok, reason, err := applyKey(doc, KeyRuntimeTurnTimeoutSeconds, 900)
	if err != nil || !ok || reason != "" {
		t.Fatalf("applyKey = %v %q %v, want true \"\" nil", ok, reason, err)
	}
	if got := nestedNumber(doc, "desired", "runtime", "turnTimeoutSeconds"); got != 900 {
		t.Fatalf("stored timeout = %d, want 900", got)
	}
	if _, _, err := applyKey(doc, KeyRuntimeTurnTimeoutSeconds, 59); err == nil {
		t.Fatal("applyKey accepted a timeout below 60s")
	}
	if _, _, err := applyKey(doc, KeyRuntimeTurnTimeoutSeconds, 86401); err == nil {
		t.Fatal("applyKey accepted a timeout above 86400s")
	}
	if _, _, err := applyKey(doc, KeyRuntimeTurnTimeoutSeconds, "900"); err == nil {
		t.Fatal("applyKey accepted a string timeout")
	}
}

// TestProjectTurnTimeoutValues pins the read-back projection consumed by the
// member-config Worker env mirror.
func TestProjectTurnTimeoutValues(t *testing.T) {
	doc := map[string]any{"desired": map[string]any{
		"runtime": map[string]any{"turnTimeoutSeconds": 1800},
	}}
	values := projectValues(doc)
	rt, _ := values["runtime"].(map[string]any)
	if rt == nil || rt["turnTimeoutSeconds"] != 1800 {
		t.Fatalf("runtime projection = %v, want turnTimeoutSeconds 1800", values["runtime"])
	}
}

// nestedNumber reads an int from a nested document map for assertions.
func nestedNumber(doc map[string]any, path ...string) int {
	var cur any = doc
	for _, part := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return 0
		}
		cur = m[part]
	}
	if n, ok := cur.(int); ok {
		return n
	}
	return 0
}
