package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/modelhealth"
)

// Resolve only on creation. Applying an unrelated edit must not change an existing binding.
func (c *APIClient) createWorker(body map[string]any, result any) error {
	runtime, _ := body["runtime"].(string)
	if runtime == "" {
		runtime = os.Getenv("AGENTTEAMS_DEFAULT_WORKER_RUNTIME")
	}
	if service, _ := body["subscription"].(string); service == "" && workerLoginProvider(runtime) == "" && os.Getenv("AGENTTEAMS_AGENT_ROLE") == "manager" {
		model, _ := body["model"].(string)
		if model == "" {
			model = defaultWorkerModel()
			body["model"] = model
		}
		provider, _ := body["modelProvider"].(string)
		selected, err := c.workerModelProvider(model, provider)
		if err != nil {
			return err
		}
		setIfNotEmpty(body, "modelProvider", selected)
	}
	return c.DoJSON("POST", "/api/v1/workers", body, result)
}

func (c *APIClient) workerModelProvider(model, provider string) (string, error) {
	var catalog []struct {
		Name string `json:"name"`
		Raw  struct {
			Mapping map[string]string `json:"modelMapping"`
		} `json:"rawConfigs"`
	}
	if err := c.DoJSON("POST", "/api/v1/gateway/assets/models", map[string]string{"action": "list"}, &catalog); err != nil {
		var api *APIError
		if errors.As(err, &api) && api.StatusCode == http.StatusNotImplemented {
			// Gateways without the management API use the deployment's existing CR settings.
			return provider, nil
		}
		return "", fmt.Errorf("read model connections for Worker model selection: %w", err)
	}
	var matches []string
	found := false
	for _, p := range catalog {
		if p.Name == provider {
			found = true
		}
		if p.Name != "" && p.Raw.Mapping[model] != "" {
			matches = append(matches, p.Name)
		}
	}
	if provider != "" {
		if !found {
			return "", fmt.Errorf("model connection %q not found", provider)
		}
		if len(matches) > 0 && !slices.Contains(matches, provider) {
			return "", fmt.Errorf("model %q is mapped to %s, not %q", model, strings.Join(matches, ", "), provider)
		}
	} else if len(matches) > 1 {
		return "", fmt.Errorf("model %q matches multiple connections (%s); specify --model-provider or spec.modelProvider", model, strings.Join(matches, ", "))
	} else if len(matches) == 1 {
		provider = matches[0]
	}
	var list struct {
		Routes []gateway.AIRouteInfo `json:"routes"`
	}
	if err := c.DoJSON("GET", "/api/v1/gateway/ai-routes", nil, &list); err != nil {
		return "", fmt.Errorf("read AI routes for Worker model selection: %w", err)
	}
	for _, route := range list.Routes {
		for _, up := range route.Upstreams {
			if up.Provider != "" && (provider != "" && up.Provider == provider || provider == "" && route.Name == "default-ai-route") {
				return provider, nil
			}
		}
	}
	if provider == "" {
		return "", fmt.Errorf("model %q has no mapped connection or default AI route", model)
	}
	return "", fmt.Errorf("model connection %q has no AI route for %q", provider, model)
}

// A queued probe only acknowledges receipt. Older reports can still be healthy.
func (c *APIClient) waitWorkerModel(ctx context.Context, worker string, pending map[string]any) (map[string]any, error) {
	id, _ := pending["request_id"].(string)
	expiry, _ := pending["expires_at"].(string)
	deadline, err := time.Parse(time.RFC3339Nano, expiry)
	if id == "" || err != nil {
		return nil, fmt.Errorf("invalid model probe receipt for worker/%s", worker)
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for ctx.Err() == nil {
		resp, err := c.doWithHeadersContext(ctx, "GET", "/api/v1/workers/"+worker+"/health", nil, nil)
		if err != nil {
			return nil, err
		}
		var report modelhealth.Report
		if err := decodeJSONResponse(resp, &report); err != nil {
			return nil, err
		}
		if report.RequestID == id {
			return map[string]any{"worker": worker, "request_id": id, "status": report.Status, "reason": report.Reason, "success": report.Status == "ok" && report.Reason == "ok"}, nil
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
	return nil, fmt.Errorf("worker/%s model verification did not complete: %w", worker, ctx.Err())
}

// Only the Manager's model-switch workflow probes the saved connection.
// The Controller still validates the exact model route before committing.
func (c *APIClient) preflightWorkerSwitch(worker string, body map[string]any, providerKey string) error {
	if os.Getenv("AGENTTEAMS_AGENT_ROLE") != "manager" {
		return nil
	}
	model, hasModel := body["model"].(string)
	provider, hasProvider := body[providerKey].(string)
	if (!hasModel || model == "") && !hasProvider {
		return nil
	}
	var prior struct {
		Model    string `json:"model"`
		Provider string `json:"modelProvider"`
	}
	if err := c.DoJSON("GET", "/api/v1/workers/"+worker, nil, &prior); err != nil {
		return fmt.Errorf("read worker/%s before model switch: %w", worker, err)
	}
	if model == "" {
		model = prior.Model
	}
	if model == prior.Model && (!hasProvider || provider == prior.Provider) {
		return nil
	}
	if hasProvider && provider == "" {
		return fmt.Errorf("worker/%s: specify a connection for a verified model switch", worker)
	}
	selected, err := c.workerModelProvider(model, provider)
	if err != nil {
		return err
	}
	if selected == "" || strings.TrimSpace(model) == "" {
		return fmt.Errorf("worker/%s: no verified connection for %q; check the saved model alias and route", worker, model)
	}
	var probe struct {
		Success bool   `json:"success"`
		Scope   string `json:"scope"`
		Model   string `json:"model"`
	}
	if err = c.DoJSON("POST", "/api/v1/gateway/assets/models", map[string]string{"action": "verify", "name": selected, "model": model}, &probe); err != nil {
		return fmt.Errorf("worker/%s unchanged: model check failed: %w", worker, err)
	}
	if !probe.Success || probe.Model == "" || (probe.Scope != "saved_connection" && probe.Scope != "upstream") {
		return fmt.Errorf("worker/%s unchanged: connection %q did not verify model %q", worker, selected, model)
	}
	body[providerKey] = selected
	return nil
}
