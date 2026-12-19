package service

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

// A model switch with --no-reasoning (or a direct edit) turns reasoning off
// for "m1" in the live openclaw.json; "m2" keeps it on and "old" is a model
// the Manager CR no longer lists.
const deployedReasoning = `{"models":{"providers":{"gateway":{"baseUrl":"http://gw/v1","models":[
  {"id":"m1","name":"m1","reasoning":false},
  {"id":"m2","name":"m2","reasoning":true},
  {"id":"old","name":"old","reasoning":false}
]}}},"channels":{"matrix":{"groupAllowFrom":[]}}}`

// The Controller regenerates the config from the Manager CR: the built-in
// default puts every custom model back on reasoning=true and lists "m3".
const generatedReasoning = `{"models":{"providers":{"gateway":{"baseUrl":"http://gw/v1","models":[
  {"id":"m1","name":"m1","contextWindow":150000,"reasoning":true},
  {"id":"m2","name":"m2","contextWindow":150000,"reasoning":true},
  {"id":"m3","name":"m3","contextWindow":150000,"reasoning":true}
]}}},"channels":{"matrix":{"groupAllowFrom":[]}}}`

func writeLocalManagerConfig(t *testing.T, root string, data []byte) string {
	t.Helper()
	path := filepath.Join(root, "manager", "openclaw.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir local: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("seed local: %v", err)
	}
	return path
}

func reasoningByModelID(t *testing.T, data []byte) map[string]interface{} {
	t.Helper()
	var cfg map[string]interface{}
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("unmarshal %s: %v", data, err)
	}
	out := map[string]interface{}{}
	for id, model := range openclawModelEntries(openclawModelProviders(cfg)["gateway"]) {
		out[id] = model["reasoning"]
	}
	return out
}

func putAndReadOSS(t *testing.T, cfg ManagerConfigStoreConfig, generated []byte) []byte {
	t.Helper()
	store := NewManagerConfigStore(cfg)
	if err := store.PutManagerConfig(generated); err != nil {
		t.Fatalf("PutManagerConfig: %v", err)
	}
	out, err := cfg.OSS.GetObject(context.Background(), "agents/manager/openclaw.json")
	if err != nil {
		t.Fatalf("read OSS: %v", err)
	}
	return out
}

func TestPutManagerConfig_PreservesPerModelReasoning(t *testing.T) {
	fake := ossfake.NewMemory()
	if err := fake.PutObject(context.Background(), "agents/manager/openclaw.json", []byte(deployedReasoning)); err != nil {
		t.Fatalf("seed OSS: %v", err)
	}
	cfg := ManagerConfigStoreConfig{OSS: fake, MatrixDomain: "agentteams.local", ManagerName: "manager"}

	out := putAndReadOSS(t, cfg, []byte(generatedReasoning))
	want := map[string]interface{}{"m1": false, "m2": true, "m3": true}
	if got := reasoningByModelID(t, out); !reflect.DeepEqual(got, want) {
		t.Fatalf("reasoning after reconcile: got %v, want %v", got, want)
	}
	// Generated fields stay as generated next to the carried flag.
	var stored map[string]interface{}
	if err := json.Unmarshal(out, &stored); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if model := openclawModelEntries(openclawModelProviders(stored)["gateway"])["m1"]; model["contextWindow"] != float64(150000) {
		t.Fatalf("generated fields lost: %v", model)
	}

	// Reconciles repeat: a second pass over the same result changes nothing.
	again := putAndReadOSS(t, cfg, []byte(generatedReasoning))
	if got := reasoningByModelID(t, again); !reflect.DeepEqual(got, want) {
		t.Fatalf("second reconcile changed reasoning: got %v, want %v", got, want)
	}
}

func TestPutManagerConfig_PrefersLiveLocalFileForReasoning(t *testing.T) {
	fake := ossfake.NewMemory()
	// The OSS copy is stale: the Manager's own push to storage did not land.
	stale := `{"models":{"providers":{"gateway":{"models":[{"id":"m1","reasoning":true}]}}}}`
	if err := fake.PutObject(context.Background(), "agents/manager/openclaw.json", []byte(stale)); err != nil {
		t.Fatalf("seed OSS: %v", err)
	}
	root := t.TempDir()
	live := []byte(`{"models":{"providers":{"gateway":{"models":[{"id":"m1","reasoning":false}]}}},"managerOwned":true}`)
	localPath := writeLocalManagerConfig(t, root, live)

	out := putAndReadOSS(t, ManagerConfigStoreConfig{
		OSS: fake, MatrixDomain: "agentteams.local", ManagerName: "manager", AgentFSDir: root,
	}, []byte(generatedReasoning))
	if got := reasoningByModelID(t, out)["m1"]; got != false {
		t.Fatalf("live file should win over the stale OSS copy: got reasoning=%v", got)
	}
	// The live file itself is never rewritten by a reconcile.
	gotLocal, err := os.ReadFile(localPath)
	if err != nil {
		t.Fatalf("read local: %v", err)
	}
	if !bytes.Equal(gotLocal, live) {
		t.Fatalf("live local config was replaced:\nwant %s\ngot  %s", live, gotLocal)
	}
}

func TestPutManagerConfig_PinnedModelReasoningKeepsGenerated(t *testing.T) {
	fake := ossfake.NewMemory()
	if err := fake.PutObject(context.Background(), "agents/manager/openclaw.json", []byte(deployedReasoning)); err != nil {
		t.Fatalf("seed OSS: %v", err)
	}
	// AGENTTEAMS_MODEL_REASONING is set: the generated value is policy.
	out := putAndReadOSS(t, ManagerConfigStoreConfig{
		OSS: fake, MatrixDomain: "agentteams.local", ManagerName: "manager", ModelReasoningPinned: true,
	}, []byte(generatedReasoning))
	want := map[string]interface{}{"m1": true, "m2": true, "m3": true}
	if got := reasoningByModelID(t, out); !reflect.DeepEqual(got, want) {
		t.Fatalf("pinned reasoning was overridden: got %v, want %v", got, want)
	}
}

func TestPutManagerConfig_UnreadableDeployedConfigFallsBack(t *testing.T) {
	valid := `{"models":{"providers":{"gateway":{"models":[{"id":"m1","reasoning":false}]}}}}`
	malformed := []byte(`{"models": {"providers":`)
	cases := []struct {
		name      string
		oss       []byte
		local     []byte
		withLocal bool
		wantM1    interface{}
	}{
		{name: "malformed local falls back to OSS", oss: []byte(valid), local: malformed, withLocal: true, wantM1: false},
		{name: "malformed OSS falls back to local", oss: malformed, local: []byte(valid), withLocal: true, wantM1: false},
		{name: "no deployed config keeps generated", oss: nil, local: nil, withLocal: false, wantM1: true},
		{name: "both malformed keeps generated", oss: malformed, local: malformed, withLocal: true, wantM1: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := ossfake.NewMemory()
			if tc.oss != nil {
				if err := fake.PutObject(context.Background(), "agents/manager/openclaw.json", tc.oss); err != nil {
					t.Fatalf("seed OSS: %v", err)
				}
			}
			cfg := ManagerConfigStoreConfig{OSS: fake, MatrixDomain: "agentteams.local", ManagerName: "manager"}
			if tc.withLocal {
				cfg.AgentFSDir = t.TempDir()
				writeLocalManagerConfig(t, cfg.AgentFSDir, tc.local)
			}
			out := putAndReadOSS(t, cfg, []byte(generatedReasoning))
			if got := reasoningByModelID(t, out)["m1"]; got != tc.wantM1 {
				t.Fatalf("reasoning for m1: got %v, want %v", got, tc.wantM1)
			}
		})
	}
}

func TestMergeModelReasoning(t *testing.T) {
	cases := []struct {
		name    string
		old     string
		carried int
	}{
		{name: "no models in the deployed config", old: `{"channels":{}}`, carried: 0},
		{name: "provider id changed", old: `{"models":{"providers":{"other":{"models":[{"id":"m1","reasoning":false}]}}}}`, carried: 0},
		{name: "model id changed", old: `{"models":{"providers":{"gateway":{"models":[{"id":"renamed","reasoning":false}]}}}}`, carried: 0},
		{name: "reasoning is not a boolean", old: `{"models":{"providers":{"gateway":{"models":[{"id":"m1","reasoning":"off"}]}}}}`, carried: 0},
		{name: "models list holds a non-object", old: `{"models":{"providers":{"gateway":{"models":["m1"]}}}}`, carried: 0},
		{name: "matching models are carried", old: deployedReasoning, carried: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var oldCfg, newCfg map[string]interface{}
			if err := json.Unmarshal([]byte(tc.old), &oldCfg); err != nil {
				t.Fatalf("unmarshal old: %v", err)
			}
			if err := json.Unmarshal([]byte(generatedReasoning), &newCfg); err != nil {
				t.Fatalf("unmarshal new: %v", err)
			}
			if got := mergeModelReasoning(oldCfg, newCfg); got != tc.carried {
				t.Fatalf("carried %d, want %d", got, tc.carried)
			}
			for id, model := range openclawModelEntries(openclawModelProviders(newCfg)["gateway"]) {
				if tc.carried == 0 && model["reasoning"] != true {
					t.Fatalf("nothing should be carried, %s=%v", id, model["reasoning"])
				}
			}
			if tc.carried == 2 {
				got := reasoningByModelID(t, mustJSON(t, newCfg))
				want := map[string]interface{}{"m1": false, "m2": true, "m3": true}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("got %v, want %v", got, want)
				}
			}
		})
	}
}

func mustJSON(t *testing.T, v interface{}) []byte {
	t.Helper()
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return out
}
