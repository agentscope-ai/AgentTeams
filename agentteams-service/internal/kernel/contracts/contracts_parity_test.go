package contracts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// mirroredContracts are the upstream TeamHarness plugin contracts the Go
// kernel embeds as data copies under contracts/data. The plugin contract is
// the authority: after changing plugins/teamharness/contracts/<name>, re-copy
// it into contracts/data (do not hand-edit the Go copy).
var mirroredContracts = []string{"attention.json", "signal-mapping.json"}

// pluginContractPath resolves plugins/teamharness/contracts from the package
// directory (<repo>/agentteams-service/internal/kernel/contracts), the same
// repo-layout assumption as the controller's TestContractCoversAllEmitters.
func pluginContractPath(name string) string {
	return filepath.Join("..", "..", "..", "..", "plugins", "teamharness", "contracts", name)
}

// TestPluginContractParity pins the Go kernel's embedded contract copies to
// the upstream plugin contracts so drift is caught at test time. The copies
// are full mirrors: signal-mapping.json carries the Python-only `retention`
// block (#1702; status "enforced-in-python-mcp") and attention.json carries
// the notification / terminal semantics owned by the Python MCP. No JSON keys
// are excluded from the comparison, so any upstream edit that is not
// re-copied fails here instead of drifting silently.
//
// The intentional divergences are behavioral (documented, not JSON-level):
//   - signal-mapping.retention: the Go side reads version/events only; the
//     event-store retention sweep runs in the Python MCP (mcp/lifecycle/
//     signal_events.py). The Go read surface skips archive objects.
//   - attention.nmh_lock (task.nmhLock) and attention.nmh.notification_prefix:
//     the Go task module validates and persists the nmh envelope (including
//     its nested options / suggested / expires_at aliases) and returns
//     attention[].nmh, but does not render the [node/Qindex/total] Matrix
//     notification prefix and does not write the task-level nmhLock marker.
//   - attention.decision_options.resolve_paths.matrix and the
//     py:attention_raised event-identity rule: the Python MCP owns the Matrix
//     close and the stable-identity raised event; the Go guard mirrors the
//     raise-time options rule (decision_options.enforce_on) only.
func TestPluginContractParity(t *testing.T) {
	for _, name := range mirroredContracts {
		t.Run(name, func(t *testing.T) {
			embedded, err := Read(name)
			if err != nil {
				t.Fatalf("read embedded contracts/data/%s: %v", name, err)
			}
			plugin, err := os.ReadFile(pluginContractPath(name))
			if err != nil {
				t.Fatalf("read plugin contract %s: %v (this test needs the repo layout: plugins/teamharness/contracts next to agentteams-service)", pluginContractPath(name), err)
			}
			var got, want any
			if err := json.Unmarshal(embedded, &got); err != nil {
				t.Fatalf("parse embedded contracts/data/%s: %v", name, err)
			}
			if err := json.Unmarshal(plugin, &want); err != nil {
				t.Fatalf("parse plugin contract %s: %v", pluginContractPath(name), err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("contracts/data/%s drifted from plugins/teamharness/contracts/%s; re-copy the plugin contract into contracts/data (do not hand-edit the Go copy)", name, name)
			}
		})
	}
}

// TestAttentionContractCarriesGuardSections guards the sections the Go task
// module relies on: an upstream deletion of decision_options or nmh in BOTH
// copies would keep the parity test green but break the guard/NMH contract, so
// pin their presence here.
func TestAttentionContractCarriesGuardSections(t *testing.T) {
	raw, err := Read("attention.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, section := range []string{"decision_options", "nmh", "nmh_lock", "attention_record_fields"} {
		if _, ok := doc[section]; !ok {
			t.Fatalf("attention.json is missing the %q section the Go guard/NMH path mirrors", section)
		}
	}
	var nmh struct {
		Kind   string                     `json:"kind"`
		Fields map[string]json.RawMessage `json:"fields"`
	}
	if err := json.Unmarshal(doc["nmh"], &nmh); err != nil {
		t.Fatalf("parse attention.nmh: %v", err)
	}
	if nmh.Kind != "nmh_question" {
		t.Fatalf("attention.nmh.kind = %q, want nmh_question", nmh.Kind)
	}
	if _, ok := nmh.Fields["options"]; !ok {
		t.Fatalf("attention.nmh.fields is missing the nested options alias the Go guard accepts")
	}
}
