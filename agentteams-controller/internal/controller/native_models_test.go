package controller

import (
	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"testing"
)

func TestNativePreferencesDoNotRecreateContainers(t *testing.T) {
	m := v1beta1.ManagerSpec{Runtime: "antigravity"}
	w := v1beta1.WorkerSpec{Runtime: "antigravity"}
	manager, worker := hashAppliedManagerSpec(m), hashAppliedWorkerSpecForRuntime(w, w.Runtime)
	m.NativeModel, m.NativeEffort = "gemini-helium", "low"
	w.NativeModel, w.NativeEffort = "gemini-4-carbon", "medium"
	if manager != hashAppliedManagerSpec(m) || worker != hashAppliedWorkerSpecForRuntime(w, w.Runtime) {
		t.Fatal("preference change unexpectedly triggers container rebuild")
	}
}
