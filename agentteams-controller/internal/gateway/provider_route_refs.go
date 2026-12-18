package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

type ModelRouteReference struct {
	Route  string   `json:"route"`
	Models []string `json:"models,omitempty"`
}

type ModelRouteConflict struct {
	References []ModelRouteReference
}

func (e *ModelRouteConflict) Error() string {
	routes := make([]string, 0, len(e.References))
	for _, ref := range e.References {
		detail := ref.Route
		if len(ref.Models) > 0 {
			detail += " (" + strings.Join(ref.Models, ", ") + ")"
		}
		routes = append(routes, detail)
	}
	return "Update the affected AI routes before removing this model or connection. Affected routes include " + strings.Join(routes, ", ")
}

func providerModels(value any) map[string]string {
	raw, _ := value.(map[string]any)
	models := make(map[string]string, len(raw))
	for alias, value := range raw {
		if target, ok := value.(string); ok {
			models[alias] = target
		}
	}
	return models
}

func (c *HigressClient) checkProviderModelRemoval(ctx context.Context, name string, proposed map[string]string) error {
	response, status, err := c.doJSON(ctx, http.MethodGet, "/v1/ai/providers/"+url.PathEscape(name), nil)
	if err == nil && status == http.StatusNotFound {
		return nil
	}
	var existing struct {
		RawConfigs map[string]any
	}
	if err = decodeAIReferenceResponse(response, status, err, &existing); err != nil {
		return err
	}
	previous := providerModels(existing.RawConfigs["modelMapping"])
	proposedTargets := map[string]bool{}
	for alias, target := range proposed {
		if target == "" {
			target = alias
		}
		proposedTargets[target] = true
	}
	removedAliases, removedTargets := map[string]bool{}, map[string]bool{}
	for alias, target := range previous {
		if target == "" {
			target = alias
		}
		if _, retained := proposed[alias]; !retained && !strings.Contains(alias, "*") && !strings.HasPrefix(alias, "~") {
			removedAliases[alias] = true
		}
		if !proposedTargets[target] {
			removedTargets[target] = true
		}
	}
	if len(removedAliases)+len(removedTargets) == 0 {
		return nil
	}
	return c.checkProviderRoutes(ctx, name, &providerModelRemoval{
		aliases: removedAliases, targets: removedTargets, proposed: proposed,
	})
}

type providerModelRemoval struct {
	aliases  map[string]bool
	targets  map[string]bool
	proposed map[string]string
}

type providerRouteUpstream struct {
	Provider     string
	ModelMapping map[string]string
}

type providerRouteConfig struct {
	Upstreams       []providerRouteUpstream
	FallbackConfig  struct{ Upstreams []providerRouteUpstream }
	ModelPredicates []struct {
		MatchType  string
		MatchValue string
	}
}

func (c *HigressClient) checkProviderRoutes(ctx context.Context, provider string, removed *providerModelRemoval) error {
	response, status, err := c.doJSON(ctx, http.MethodGet, "/v1/ai/routes", nil)
	var routes []struct{ Name string }
	if err = decodeAIReferenceResponse(response, status, err, &routes); err != nil {
		return err
	}
	var conflicts []ModelRouteReference
	for _, item := range routes {
		if item.Name == "" {
			return fmt.Errorf("gateway returned an AI route without a name")
		}
		response, status, err := c.doJSON(ctx, http.MethodGet, "/v1/ai/routes/"+url.PathEscape(item.Name), nil)
		if err == nil && status == http.StatusNotFound {
			continue
		}
		var route providerRouteConfig
		if err = decodeAIReferenceResponse(response, status, err, &route); err != nil {
			return err
		}
		referenced := false
		models := map[string]bool{}
		for _, upstream := range append(route.Upstreams, route.FallbackConfig.Upstreams...) {
			if upstream.Provider != provider {
				continue
			}
			referenced = true
			if removed == nil {
				break
			}
			for alias, target := range upstream.ModelMapping {
				if target == "" {
					target = alias
				}
				if removed.targets[target] {
					models[target] = true
				}
			}
			if len(upstream.ModelMapping) == 0 {
				for alias := range removed.aliases {
					if route.matchesAlias(alias) {
						models[alias] = true
					}
				}
				for _, predicate := range route.ModelPredicates {
					if predicate.MatchType != "EQUAL" && predicate.MatchType != "EXACT" {
						continue
					}
					model := predicate.MatchValue
					if _, redirected := removed.proposed[model]; removed.targets[model] && !redirected {
						models[model] = true
					}
				}
			}
		}
		if len(models) > 0 || removed == nil && referenced {
			ref := ModelRouteReference{Route: item.Name}
			for model := range models {
				ref.Models = append(ref.Models, model)
			}
			sort.Strings(ref.Models)
			conflicts = append(conflicts, ref)
		}
	}
	if len(conflicts) > 0 {
		sort.Slice(conflicts, func(i, j int) bool { return conflicts[i].Route < conflicts[j].Route })
		return &ModelRouteConflict{References: conflicts}
	}
	return nil
}

func (route providerRouteConfig) matchesAlias(alias string) bool {
	if len(route.ModelPredicates) == 0 {
		return true
	}
	for _, predicate := range route.ModelPredicates {
		switch predicate.MatchType {
		case "EQUAL", "EXACT":
			if predicate.MatchValue == alias {
				return true
			}
		case "PRE":
			if strings.HasPrefix(alias, strings.TrimRight(predicate.MatchValue, "*")) {
				return true
			}
		}
	}
	return false
}

func decodeAIReferenceResponse(body []byte, status int, err error, destination any) error {
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("cannot check AI route references: gateway returned HTTP %d", status)
	}
	var response struct {
		Data    json.RawMessage
		Success *bool
	}
	if json.Unmarshal(body, &response) != nil || response.Success != nil && !*response.Success ||
		len(response.Data) == 0 || string(response.Data) == "null" || json.Unmarshal(response.Data, destination) != nil {
		return fmt.Errorf("invalid gateway response while checking AI route references")
	}
	return nil
}
