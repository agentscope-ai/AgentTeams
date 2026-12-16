package modelcatalog

import (
	"encoding/json"
	"testing"
)

func provenanceMap(t *testing.T, raw json.RawMessage) map[string]map[string]any {
	t.Helper()
	var out map[string]map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("provenance %s: %v", raw, err)
	}
	return out
}

func TestResolveDescriptorInheritsTemplateFields(t *testing.T) {
	doc, byID := loadSeedForTest(t)
	tpl := byID["qwen/qwen3.8-max"]
	catalog := &CatalogMeta{
		CatalogVersion: "2026.12.16.1",
		ImportedAt:     "2026-12-16T12:00:00Z",
	}
	templateID := tpl.ID
	entry := Descriptor{
		Provider:   "higress",
		Model:      "qwen3.8-max",
		TemplateID: &templateID,
		Provenance: json.RawMessage(`{}`),
	}
	out := resolveDescriptors([]Descriptor{entry}, doc.Templates, catalog)
	if len(out) != 1 {
		t.Fatalf("resolved entries = %d", len(out))
	}
	got := out[0]
	if got.ContextWindow == nil || *got.ContextWindow != 1000000 {
		t.Fatalf("contextWindow = %v", got.ContextWindow)
	}
	if got.MaxTokens == nil || *got.MaxTokens != 131072 {
		t.Fatalf("maxTokens = %v", got.MaxTokens)
	}
	if got.ToolCalling == nil || !*got.ToolCalling {
		t.Fatalf("toolCalling = %v", got.ToolCalling)
	}
	if len(got.Input) != 2 || got.Input[0] != "text" || got.Input[1] != "image" {
		t.Fatalf("input = %v", got.Input)
	}
	if !hasJSONValue(got.Reasoning) || !hasJSONValue(got.Cost) {
		t.Fatalf("reasoning/cost not inherited: %s / %s", got.Reasoning, got.Cost)
	}
	if got.Stale {
		t.Fatal("entry became stale with a present template")
	}
	prov := provenanceMap(t, got.Provenance)
	for _, field := range []string{"contextWindow", "maxTokens", "input", "toolCalling", "reasoning", "cost"} {
		if prov[field]["source"] != "template" {
			t.Fatalf("provenance.%s.source = %v, want template", field, prov[field]["source"])
		}
		if prov[field]["reference"] != "qwen/qwen3.8-max@2026.12.16.1" {
			t.Fatalf("provenance.%s.reference = %v", field, prov[field]["reference"])
		}
	}
	if prov["sampling"]["source"] != "unknown" || prov["compat"]["source"] != "unknown" {
		t.Fatalf("absent fields must stay unknown: sampling=%v compat=%v", prov["sampling"], prov["compat"])
	}
}

func TestResolveDescriptorExplicitFieldWins(t *testing.T) {
	_, byID := loadSeedForTest(t)
	tpl := byID["qwen/qwen3.8-max"]
	templateID := tpl.ID
	declaredContext := int64(12345)
	entry := Descriptor{
		Provider:      "higress",
		Model:         "custom",
		ContextWindow: &declaredContext,
		TemplateID:    &templateID,
		Provenance:    json.RawMessage(`{"contextWindow":{"source":"declared"}}`),
	}
	out := resolveDescriptors([]Descriptor{entry}, []Template{tpl}, nil)
	got := out[0]
	if got.ContextWindow == nil || *got.ContextWindow != declaredContext {
		t.Fatalf("contextWindow = %v, want declared override", got.ContextWindow)
	}
	if got.MaxTokens == nil || *got.MaxTokens != 131072 {
		t.Fatalf("maxTokens = %v, want template value", got.MaxTokens)
	}
	prov := provenanceMap(t, got.Provenance)
	if prov["contextWindow"]["source"] != "declared" {
		t.Fatalf("declared provenance was overwritten: %v", prov["contextWindow"])
	}
	if prov["maxTokens"]["source"] != "template" {
		t.Fatalf("inherited maxTokens provenance = %v", prov["maxTokens"])
	}
}

func TestResolveDescriptorMissingTemplateIsStaleAndUnknown(t *testing.T) {
	missing := "qwen/not-a-template"
	entry := Descriptor{
		Provider:   "higress",
		Model:      "custom",
		TemplateID: &missing,
		Provenance: json.RawMessage(`{}`),
	}
	out := resolveDescriptors([]Descriptor{entry}, nil, nil)
	got := out[0]
	if !got.Stale {
		t.Fatal("dangling templateId must mark the entry stale")
	}
	prov := provenanceMap(t, got.Provenance)
	for _, field := range descriptorFields {
		if prov[field]["source"] != "unknown" {
			t.Fatalf("provenance.%s = %v, want unknown", field, prov[field])
		}
	}
}

func TestResolveDescriptorPreservesTemplateUnknownModalities(t *testing.T) {
	doc, byID := loadSeedForTest(t)
	tpl := byID["deepseek/deepseek-chat"]
	templateID := tpl.ID
	entry := Descriptor{
		Provider:   "higress",
		Model:      "deepseek-chat",
		TemplateID: &templateID,
		Provenance: json.RawMessage(`{}`),
	}
	out := resolveDescriptors([]Descriptor{entry}, doc.Templates, nil)
	got := out[0]
	prov := provenanceMap(t, got.Provenance)
	unknown, ok := prov["input"]["unknownModalities"].([]any)
	if !ok || len(unknown) != 1 || unknown[0] != "audio" {
		t.Fatalf("provenance.input.unknownModalities = %v", prov["input"]["unknownModalities"])
	}
	if contains(got.Input, "audio") {
		t.Fatalf("resolved input fabricated audio: %v", got.Input)
	}
}
