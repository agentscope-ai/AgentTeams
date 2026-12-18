package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
)

// ModelBindingValidator is implemented by gateways that dispatch a shared
// endpoint by model ID, independently of the Agent's configured connection.
type ModelBindingValidator interface {
	ValidateModelBinding(ctx context.Context, provider, model string) error
}

type ModelBindingConflict struct {
	message string
}

func (e *ModelBindingConflict) Error() string { return e.message }

type aiRoutePredicate struct {
	MatchType  string
	MatchValue string
}

func (p aiRoutePredicate) matches(value string) bool {
	switch p.MatchType {
	case "EQUAL", "EXACT":
		return p.MatchValue == value
	case "PRE":
		return strings.HasPrefix(value, strings.TrimRight(p.MatchValue, "*"))
	}
	return false
}

func (p aiRoutePredicate) overlaps(q aiRoutePredicate) bool {
	return p.matches(strings.TrimRight(q.MatchValue, "*")) || q.matches(strings.TrimRight(p.MatchValue, "*"))
}

func (route providerRouteConfig) servesHost(host string) bool {
	return len(route.Domains) == 0 || slices.ContainsFunc(route.Domains, func(domain string) bool {
		return domain == "*" || strings.EqualFold(domain, host) ||
			strings.HasPrefix(domain, "*.") && strings.HasSuffix(strings.ToLower(host), strings.ToLower(domain[1:]))
	})
}

func (route providerRouteConfig) servesPath(path string) bool {
	return route.PathPredicate.MatchValue == "" || route.PathPredicate.matches(path)
}

var agentModelPaths = []string{"/v1/chat/completions", "/v1/responses"}

func (c *HigressClient) modelRouteConfigs(ctx context.Context) ([]providerRouteConfig, error) {
	response, status, err := c.doJSON(ctx, http.MethodGet, "/v1/ai/routes", nil)
	var entries []struct{ Name string }
	if err := decodeAIReferenceResponse(response, status, err, &entries); err != nil {
		return nil, err
	}
	routes := make([]providerRouteConfig, 0, len(entries))
	for _, entry := range entries {
		if entry.Name == "" || strings.HasPrefix(entry.Name, ModelProbeRoutePrefix) {
			continue
		}
		response, status, err := c.doJSON(ctx, http.MethodGet, "/v1/ai/routes/"+url.PathEscape(entry.Name), nil)
		if err == nil && status == http.StatusNotFound {
			continue
		}
		var route providerRouteConfig
		if err := decodeAIReferenceResponse(response, status, err, &route); err != nil {
			return nil, err
		}
		route.Name = entry.Name
		routes = append(routes, route)
	}
	return routes, nil
}

func (c *HigressClient) ValidateModelBinding(ctx context.Context, provider, model string) error {
	if provider == "" || model == "" {
		return nil
	}
	_, status, err := c.doJSON(ctx, http.MethodGet, "/v1/ai/providers/"+url.PathEscape(provider), nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return &ModelBindingConflict{fmt.Sprintf("Model connection %q does not exist. Select an existing connection.", provider)}
	}
	if status != http.StatusOK {
		return fmt.Errorf("checking model connection %q: HTTP %d", provider, status)
	}
	routes, err := c.modelRouteConfigs(ctx)
	if err != nil {
		return err
	}
	endpoint, err := url.Parse(c.config.DataPlaneURL)
	if err != nil {
		return err
	}
	host := endpoint.Hostname()
	for _, path := range agentModelPaths {
		var specific, defaults []providerRouteConfig
		for _, route := range routes {
			if !route.servesHost(host) || !route.servesPath(path) || !route.matchesAlias(model) {
				continue
			}
			if len(route.ModelPredicates) == 0 {
				defaults = append(defaults, route)
			} else {
				specific = append(specific, route)
			}
		}
		// A route with a model predicate takes precedence over the default route.
		matching := specific
		if len(matching) == 0 {
			matching = defaults
		}
		names := make([]string, 0, len(matching))
		for _, route := range matching {
			names = append(names, route.Name)
		}
		sort.Strings(names)
		switch {
		case len(matching) > 1:
			return &ModelBindingConflict{fmt.Sprintf("Model %q matches multiple AI routes (%s). Choose a unique model alias for connection %q.", model, strings.Join(names, ", "), provider)}
		case len(matching) == 0:
			return &ModelBindingConflict{fmt.Sprintf("Model %q has no AI route for %s. Add a route for connection %q first.", model, path, provider)}
		case !slices.ContainsFunc(matching[0].Upstreams, func(upstream providerRouteUpstream) bool { return upstream.Provider == provider }):
			return &ModelBindingConflict{fmt.Sprintf("Model %q matches AI route %q, which does not use connection %q. Choose a model alias routed to that connection.", model, names[0], provider)}
		}
	}
	return nil
}

func (c *HigressClient) CheckModelRouteOverlap(ctx context.Context, name string, body json.RawMessage) error {
	var proposed providerRouteConfig
	if err := json.Unmarshal(body, &proposed); err != nil {
		return err
	}
	if name == "" && len(proposed.ModelPredicates) == 0 {
		return nil
	}
	// Route PUT accepts partial edits. Read the effective route before checking
	// a change to its selectors; auth and upstream-only edits keep working.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return err
	}
	if fields["modelPredicates"] == nil && fields["domains"] == nil && fields["pathPredicate"] == nil {
		return nil
	}
	routes, err := c.modelRouteConfigs(ctx)
	if err != nil {
		return err
	}
	var previous providerRouteConfig
	for _, route := range routes {
		if route.Name == name {
			previous = route
			break
		}
	}
	proposed = previous
	proposed.ModelPredicates = slices.Clone(previous.ModelPredicates)
	if err := json.Unmarshal(body, &proposed); err != nil {
		return err
	}
	endpoint, err := url.Parse(c.config.DataPlaneURL)
	if err != nil {
		return err
	}
	host := endpoint.Hostname()
	if !proposed.servesHost(host) {
		return nil
	}
	for _, other := range routes {
		if other.Name == name || !other.servesHost(host) {
			continue
		}
		for _, path := range agentModelPaths {
			if !other.servesPath(path) || !proposed.servesPath(path) {
				continue
			}
			for _, candidate := range proposed.ModelPredicates {
				if previous.servesHost(host) && previous.servesPath(path) && slices.Contains(previous.ModelPredicates, candidate) {
					continue
				}
				if slices.ContainsFunc(other.ModelPredicates, candidate.overlaps) {
					return &ModelBindingConflict{fmt.Sprintf("Model match %q overlaps AI route %q. Use a unique model alias.", candidate.MatchValue, other.Name)}
				}
			}
		}
	}
	return nil
}
