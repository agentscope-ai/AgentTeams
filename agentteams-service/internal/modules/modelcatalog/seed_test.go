package modelcatalog

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func loadSeedForTest(t *testing.T) (*SeedCatalog, map[string]Template) {
	t.Helper()
	doc, digest, err := LoadSeed()
	if err != nil {
		t.Fatalf("LoadSeed: %v", err)
	}
	if len(digest) != 64 {
		t.Fatalf("seed digest = %q, want 64 hex chars", digest)
	}
	byID := make(map[string]Template, len(doc.Templates))
	for _, template := range doc.Templates {
		byID[template.ID] = template
	}
	return doc, byID
}

func TestEmbeddedSeedShapeAndCounts(t *testing.T) {
	doc, byID := loadSeedForTest(t)
	if doc.SchemaVersion != SchemaVersion || doc.Kind != TemplateCatalogKind {
		t.Fatalf("seed identity = %d/%q", doc.SchemaVersion, doc.Kind)
	}
	if doc.CatalogVersion != "2026.12.16.1" {
		t.Fatalf("catalogVersion = %q", doc.CatalogVersion)
	}
	if len(doc.Templates) != 197 {
		t.Fatalf("templates = %d, want 197", len(doc.Templates))
	}
	if len(byID) != 197 {
		t.Fatalf("unique template ids = %d, want 197", len(byID))
	}
	wantFamilies := map[string]int{
		"qwen": 63, "openai": 43, "google": 40, "zhipu": 16, "anthropic": 14,
		"minimax": 8, "deepseek": 6, "moonshotai": 5, "xiaomi": 2,
	}
	gotFamilies := map[string]int{}
	for _, template := range doc.Templates {
		gotFamilies[template.ProviderFamily]++
	}
	for family, want := range wantFamilies {
		if gotFamilies[family] != want {
			t.Fatalf("family %s templates = %d, want %d", family, gotFamilies[family], want)
		}
	}
	meta, err := parseSeedSource(doc)
	if err != nil {
		t.Fatalf("parseSeedSource: %v", err)
	}
	if meta.ProjectLicense != "Apache-2.0" || meta.ProjectLicenseFile == "" {
		t.Fatalf("QwenPaw license metadata = %+v", meta)
	}
	if meta.ModelsDev.License != "MIT" || meta.ModelsDev.LicenseFile == "" {
		t.Fatalf("models.dev license metadata = %+v", meta.ModelsDev)
	}
	if !strings.Contains(string(doc.Source), "https://models.dev/api.json") {
		t.Fatalf("seed source lacks models.dev attribution")
	}

	tpl, ok := byID["qwen/qwen3.8-max"]
	if !ok {
		t.Fatal("qwen/qwen3.8-max missing from seed")
	}
	if tpl.ContextWindow == nil || *tpl.ContextWindow != 1000000 ||
		tpl.MaxTokens == nil || *tpl.MaxTokens != 131072 {
		t.Fatalf("qwen3.8-max limits = %v/%v", tpl.ContextWindow, tpl.MaxTokens)
	}
	if tpl.ToolCalling == nil || !*tpl.ToolCalling {
		t.Fatalf("qwen3.8-max toolCalling = %v", tpl.ToolCalling)
	}
	if got := strings.Join(tpl.Input, ","); got != "text,image" {
		t.Fatalf("qwen3.8-max input = %s", got)
	}
	var reasoning struct {
		Supported bool `json:"supported"`
		Control   struct {
			Kind string `json:"kind"`
		} `json:"control"`
	}
	if err := json.Unmarshal(tpl.Reasoning, &reasoning); err != nil {
		t.Fatalf("qwen3.8-max reasoning: %v", err)
	}
	if !reasoning.Supported || reasoning.Control.Kind != "budget" {
		t.Fatalf("qwen3.8-max reasoning = %+v", reasoning)
	}
	var cost struct {
		Billing string `json:"billing"`
	}
	if err := json.Unmarshal(tpl.Cost, &cost); err != nil || cost.Billing != "paid" {
		t.Fatalf("qwen3.8-max cost = %+v, %v", cost, err)
	}

	// Unknown is represented by absence, not a synthetic default.
	veo := byID["google/veo-3.1-generate-preview"]
	if veo.ContextWindow != nil {
		t.Fatalf("veo contextWindow = %v, want nil", *veo.ContextWindow)
	}
	if !contains(veo.UnknownFields, "contextWindow") {
		t.Fatalf("veo unknownFields = %v", veo.UnknownFields)
	}
	deepseekChat := byID["deepseek/deepseek-chat"]
	if contains(deepseekChat.Input, "audio") {
		t.Fatalf("deepseek-chat input claims unknown audio: %v", deepseekChat.Input)
	}
	if !contains(deepseekChat.UnknownFields, "input.audio") {
		t.Fatalf("deepseek-chat unknownFields = %v", deepseekChat.UnknownFields)
	}
	if deepseekChat.ToolCalling != nil {
		t.Fatalf("deepseek-chat toolCalling = %v, want nil", *deepseekChat.ToolCalling)
	}
}

func TestSeedLicenseFilesAreEmbedded(t *testing.T) {
	doc, _ := loadSeedForTest(t)
	modelsDev, err := seedFS.ReadFile(seedModelsDevLicensePath)
	if err != nil {
		t.Fatalf("read models.dev license: %v", err)
	}
	if !strings.Contains(string(modelsDev), "MIT License") ||
		!strings.Contains(string(modelsDev), "Copyright (c) 2025 models.dev") {
		t.Fatal("embedded models.dev license lacks attribution")
	}
	qwenpaw, err := seedFS.ReadFile(seedQwenPawLicensePath)
	if err != nil {
		t.Fatalf("read QwenPaw license: %v", err)
	}
	if !strings.Contains(string(qwenpaw), "Apache License") {
		t.Fatal("embedded QwenPaw license lacks Apache text")
	}
	var source struct {
		Files []struct {
			Path   string `json:"path"`
			SHA256 string `json:"sha256"`
			Role   string `json:"role"`
		} `json:"files"`
	}
	if err := json.Unmarshal(doc.Source, &source); err != nil {
		t.Fatalf("decode source files: %v", err)
	}
	hashes := map[string]string{}
	for _, file := range source.Files {
		hashes[file.SHA256] = file.Path
	}
	for name, content := range map[string][]byte{
		"models.dev": modelsDev,
		"QwenPaw":    qwenpaw,
	} {
		sum := sha256.Sum256(content)
		digest := fmt.Sprintf("%x", sum[:])
		if _, ok := hashes[digest]; !ok {
			t.Fatalf("embedded %s license digest %s is not recorded in catalog source.files", name, digest)
		}
	}
}

func TestValidateSeedRejectsBrokenShape(t *testing.T) {
	doc, _ := loadSeedForTest(t)
	cases := []struct {
		name   string
		mutate func(*SeedCatalog)
	}{
		{"kind", func(d *SeedCatalog) { d.Kind = "other" }},
		{"schema", func(d *SeedCatalog) { d.SchemaVersion = 2 }},
		{"empty catalog version", func(d *SeedCatalog) { d.CatalogVersion = "" }},
		{"no templates", func(d *SeedCatalog) { d.Templates = nil }},
		{"duplicate id", func(d *SeedCatalog) {
			d.Templates = append(d.Templates, d.Templates[0])
		}},
		{"bad id shape", func(d *SeedCatalog) {
			clone := d.Templates[0]
			d.Templates = append(d.Templates, clone)
			d.Templates[len(d.Templates)-1].ID = "wrong"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clone := *doc
			clone.Templates = append([]Template{}, doc.Templates...)
			tc.mutate(&clone)
			if err := validateSeed(&clone); err == nil {
				t.Fatalf("validateSeed accepted %s", tc.name)
			}
		})
	}
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
