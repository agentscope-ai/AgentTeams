// Package contracts embeds the upstream TeamHarness contract files
// (plugins/teamharness/contracts) so the kernel can test its behavior against
// the canonical data rather than prose. The copies under data/ are full
// mirrors of plugins/teamharness/contracts (JSON-identical; re-copy them
// rather than hand-editing) and TestPluginContractParity fails on any drift.
package contracts

import (
	"embed"
	"encoding/json"
	"fmt"
)

//go:embed data/*.json
var FS embed.FS

// Read returns one embedded contract file.
func Read(name string) ([]byte, error) {
	return FS.ReadFile("data/" + name)
}

// TaskTransitions is the canonical nine-state transition table.
type TaskTransitions struct {
	States      []string            `json:"states"`
	Terminal    []string            `json:"terminal"`
	Transitions map[string][]string `json:"transitions"`
}

// LoadTaskTransitions parses task-transitions.json.
func LoadTaskTransitions() (*TaskTransitions, error) {
	raw, err := Read("task-transitions.json")
	if err != nil {
		return nil, err
	}
	var out TaskTransitions
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("contracts: parse task-transitions: %w", err)
	}
	return &out, nil
}

// SignalMapping is the canonical 14-event signal contract.
type SignalMapping struct {
	Version string `json:"version"`
	Events  []struct {
		SourceEvents []string `json:"source_events"`
		EventType    string   `json:"event_type"`
		Level        string   `json:"level"`
	} `json:"events"`
}

// LoadSignalMapping parses signal-mapping.json.
func LoadSignalMapping() (*SignalMapping, error) {
	raw, err := Read("signal-mapping.json")
	if err != nil {
		return nil, err
	}
	var out SignalMapping
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("contracts: parse signal-mapping: %w", err)
	}
	return &out, nil
}
