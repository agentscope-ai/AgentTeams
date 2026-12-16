package modelcatalog

import (
	"encoding/json"
)

// descriptorFields is the capability-field order used for provenance holes.
var descriptorFields = []string{
	"contextWindow", "maxTokens", "input", "toolCalling",
	"reasoning", "sampling", "cost", "compat",
}

// resolveDescriptors applies per-field template inheritance. Explicit entry
// values always win; a nil/absent field inherits from the referenced template
// when that template declares a value. The resolved values are returned to
// the caller only and are never written back to model_catalog.
func resolveDescriptors(entries []Descriptor, templates []Template, catalog *CatalogMeta) []Descriptor {
	if len(entries) == 0 {
		return entries
	}
	byID := make(map[string]*Template, len(templates))
	for i := range templates {
		byID[templates[i].ID] = &templates[i]
	}
	for i := range entries {
		entries[i] = resolveDescriptor(entries[i], byID, catalog)
	}
	return entries
}

func resolveDescriptor(d Descriptor, templates map[string]*Template, catalog *CatalogMeta) Descriptor {
	var template *Template
	if d.TemplateID != nil && *d.TemplateID != "" {
		template = templates[*d.TemplateID]
		if template == nil {
			// A catalog entry pointing at a template that is no longer in
			// the current library must not silently look fully known.
			d.Stale = true
		}
	}
	if template != nil && template.Stale {
		d.Stale = true
	}

	provenance := map[string]json.RawMessage{}
	if hasJSONValue(d.Provenance) {
		var existing map[string]json.RawMessage
		if err := json.Unmarshal(d.Provenance, &existing); err == nil {
			provenance = existing
		}
	}
	if template != nil {
		inherited := func(field string) json.RawMessage {
			return inheritedTemplateProvenance(template, catalog, field)
		}
		if d.ContextWindow == nil && template.ContextWindow != nil {
			value := *template.ContextWindow
			d.ContextWindow = &value
			provenance["contextWindow"] = inherited("contextWindow")
		}
		if d.MaxTokens == nil && template.MaxTokens != nil {
			value := *template.MaxTokens
			d.MaxTokens = &value
			provenance["maxTokens"] = inherited("maxTokens")
		}
		if d.Input == nil && template.Input != nil {
			d.Input = append([]string{}, template.Input...)
			provenance["input"] = inherited("input")
		}
		if d.ToolCalling == nil && template.ToolCalling != nil {
			value := *template.ToolCalling
			d.ToolCalling = &value
			provenance["toolCalling"] = inherited("toolCalling")
		}
		if !hasJSONValue(d.Reasoning) && hasJSONValue(template.Reasoning) {
			d.Reasoning = append(json.RawMessage{}, template.Reasoning...)
			provenance["reasoning"] = inherited("reasoning")
		}
		if !hasJSONValue(d.Sampling) && hasJSONValue(template.Sampling) {
			d.Sampling = append(json.RawMessage{}, template.Sampling...)
			provenance["sampling"] = inherited("sampling")
		}
		if !hasJSONValue(d.Cost) && hasJSONValue(template.Cost) {
			d.Cost = append(json.RawMessage{}, template.Cost...)
			provenance["cost"] = inherited("cost")
		}
		if !hasJSONValue(d.Compat) && hasJSONValue(template.Compat) {
			d.Compat = append(json.RawMessage{}, template.Compat...)
			provenance["compat"] = inherited("compat")
		}
	}

	// Keep the unsaid explicit: every capability field without a value gets
	// an unknown provenance entry unless the entry already recorded one.
	for _, field := range descriptorFields {
		if _, ok := provenance[field]; ok {
			continue
		}
		if descriptorFieldPresent(d, field) {
			continue
		}
		provenance[field] = json.RawMessage(`{"source":"unknown"}`)
	}
	if encoded, err := json.Marshal(provenance); err == nil {
		d.Provenance = encoded
	}
	return d
}

func inheritedTemplateProvenance(template *Template, catalog *CatalogMeta, field string) json.RawMessage {
	reference := template.ID
	p := map[string]any{
		"source":    "template",
		"reference": reference,
	}
	if catalog != nil {
		if catalog.CatalogVersion != "" {
			p["reference"] = template.ID + "@" + catalog.CatalogVersion
		}
		if catalog.ImportedAt != "" {
			p["updatedAt"] = catalog.ImportedAt
		}
	}
	if field == "input" {
		if unknown := templateInputUnknownModalities(template); len(unknown) > 0 {
			p["unknownModalities"] = unknown
		}
	}
	encoded, err := json.Marshal(p)
	if err != nil {
		return json.RawMessage(`{"source":"template","reference":"` + template.ID + `"}`)
	}
	return encoded
}

func templateInputUnknownModalities(template *Template) []string {
	var out []string
	for _, field := range template.UnknownFields {
		if len(field) > len("input.") && field[:len("input.")] == "input." {
			out = append(out, field[len("input."):])
		}
	}
	return out
}

func descriptorFieldPresent(d Descriptor, field string) bool {
	switch field {
	case "contextWindow":
		return d.ContextWindow != nil
	case "maxTokens":
		return d.MaxTokens != nil
	case "input":
		return d.Input != nil
	case "toolCalling":
		return d.ToolCalling != nil
	case "reasoning":
		return hasJSONValue(d.Reasoning)
	case "sampling":
		return hasJSONValue(d.Sampling)
	case "cost":
		return hasJSONValue(d.Cost)
	case "compat":
		return hasJSONValue(d.Compat)
	default:
		return false
	}
}
