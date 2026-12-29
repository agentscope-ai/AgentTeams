package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
)

var usesMaxCompletionTokens = regexp.MustCompile(`^(gpt-[56]|o[134](-|$)|MiniMax-)`)

// Probe a model connection independently of any Worker's model configuration.
func (h *gatewayAssets) probeModel(parent context.Context, req gatewayAssetRequest) (any, error) {
	var config struct {
		Model        string `json:"model"`
		Type         string `json:"type"`
		Protocol     string `json:"protocol"`
		Token        string `json:"token"`
		BaseURL      string `json:"baseUrl"`
		ProviderName string `json:"providerName"`
	}
	if len(req.Input) > 0 && json.Unmarshal(req.Input, &config) != nil {
		return nil, assetError(400, "invalid model probe input")
	}
	if config.ProviderName == "" {
		config.ProviderName = req.Name
	}
	if config.Model == "" {
		config.Model = req.Model
	}
	if strings.TrimSpace(config.Model) == "" {
		return nil, assetError(400, "model is required")
	}
	viaGateway := false
	if config.ProviderName != "" {
		if !validModelName(config.ProviderName) {
			return nil, assetError(400, "invalid model provider name")
		}
		value, err := h.ai(parent, "GET", "providers", config.ProviderName, nil)
		if err != nil {
			return nil, err
		}
		provider := object(value)
		if provider == nil {
			return nil, assetError(404, "model provider not found")
		}
		raw := object(provider["rawConfigs"])
		config.Type, config.Protocol, config.BaseURL = textField(provider["type"]), textField(provider["protocol"]), textField(raw["openaiCustomUrl"])
		if config.BaseURL != "" && raw["openaiCustomServicePort"] != nil {
			if u, err := url.Parse(config.BaseURL); err == nil && u.Port() == "" {
				u.Host = u.Hostname() + ":" + fmt.Sprint(raw["openaiCustomServicePort"])
				config.BaseURL = u.String()
			}
		}
		tokens, _ := provider["tokens"].([]any)
		if len(tokens) == 0 {
			tokens, _ = raw["apiTokens"].([]any)
		}
		config.Token = ""
		if len(tokens) > 0 {
			config.Token = textField(tokens[0])
		}
		tokenCount, _ := provider["tokenCount"].(float64)
		viaGateway = config.Token == "" && tokenCount > 0
		if target := textField(object(raw["modelMapping"])[config.Model]); target != "" {
			config.Model = target
		}
	}
	if config.Type == "" {
		config.Type = "openai"
	}
	if viaGateway && config.Protocol == "original" {
		return nil, assetError(400, "this saved native protocol cannot be probed through the gateway; test with a temporary API Key")
	}
	nativeClaude := config.Type == "claude" && (config.BaseURL == "" || config.Protocol == "original")
	nativeGemini := config.Type == "gemini" && config.Protocol == "original"
	if config.Protocol == "original" && !nativeClaude && !nativeGemini && config.Type != "openai" {
		return nil, assetError(400, "this native model protocol cannot be probed; use an OpenAI-compatible endpoint")
	}
	if config.BaseURL == "" {
		config.BaseURL = map[string]string{"openai": "https://api.openai.com/v1", "qwen": "https://dashscope.aliyuncs.com/compatible-mode/v1", "deepseek": "https://api.deepseek.com/v1", "moonshot": "https://api.moonshot.cn/v1", "zhipuai": "https://open.bigmodel.cn/api/paas/v4", "minimax": "https://api.minimaxi.com/v1", "claude": "https://api.anthropic.com/v1", "gemini": "https://generativelanguage.googleapis.com/v1beta/openai", "doubao": "https://ark.cn-beijing.volces.com/api/v3", "mistral": "https://api.mistral.ai/v1", "github": "https://models.inference.ai.azure.com"}[config.Type]
		if nativeGemini {
			config.BaseURL = "https://generativelanguage.googleapis.com/v1beta"
		}
	}
	u, err := url.Parse(strings.TrimRight(config.BaseURL, "/"))
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (!viaGateway && config.Token == "") {
		return nil, assetError(400, "valid model endpoint and credential are required")
	}
	policy := environmentModelProbePolicy()
	if h.resources != nil {
		policy, _, err = h.resources.readModelProbePolicy(parent)
		if err != nil {
			return nil, assetError(503, "cannot read model probe address configuration")
		}
	}
	if !policy.hostAllowed(u.Hostname()) {
		return nil, &gatewayAssetError{status: 400, message: "model probe endpoint is outside the configured network allowlist", code: "model_probe_host_not_allowed", host: u.Hostname()}
	}
	headers := map[string]string{"Content-Type": "application/json", "Authorization": "Bearer " + config.Token}
	payload := map[string]any{"model": config.Model, "messages": []any{map[string]string{"role": "user", "content": "Reply with only one word: OK"}}, "stream": false}
	endpoint := u.String() + "/chat/completions"
	if !viaGateway && nativeClaude {
		endpoint = u.String() + "/messages"
		delete(headers, "Authorization")
		headers["x-api-key"], headers["anthropic-version"] = config.Token, "2023-06-01"
		payload["max_tokens"] = 256
	} else if !viaGateway && nativeGemini {
		endpoint = u.String() + "/models/" + url.PathEscape(strings.TrimPrefix(config.Model, "models/")) + ":generateContent"
		delete(headers, "Authorization")
		headers["x-goog-api-key"] = config.Token
		payload = map[string]any{"contents": []any{map[string]any{"parts": []any{map[string]string{"text": "Reply with only one word: OK"}}}}, "generationConfig": map[string]int{"maxOutputTokens": 256}}
	} else {
		if config.Type == "azure" {
			delete(headers, "Authorization")
			headers["api-key"] = config.Token
		}
		budget := "max_tokens"
		if usesMaxCompletionTokens.MatchString(config.Model) {
			budget = "max_completion_tokens"
		}
		payload[budget] = 256
		if config.Model == "MiniMax-M3" {
			payload["thinking"] = map[string]string{"type": "disabled"}
		}
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	if viaGateway {
		return h.probeSavedModel(ctx, config.ProviderName, config.Model, payload)
	}
	return runModelProbe(ctx, endpoint, config.Model, payload, headers, "", 0)
}

const modelProbeRouteHeader = "X-AgentTeams-Model-Probe"

var errProbeRouteNotReady = assetError(http.StatusBadGateway, "gateway did not match the saved model probe route. Check gateway route synchronization.")

func (h *gatewayAssets) probeSavedModel(ctx context.Context, provider, model string, payload map[string]any) (any, error) {
	target, err := url.Parse(h.gatewayURL)
	if err != nil || target.Hostname() == "" || (target.Scheme != "http" && target.Scheme != "https") || target.User != nil || target.RawQuery != "" || target.Fragment != "" {
		return nil, assetError(503, "gateway URL not configured")
	}
	if h.modelProbeKey == nil {
		return nil, assetError(503, "gateway probe credentials unavailable")
	}
	key, err := h.modelProbeKey(ctx, "default")
	if err != nil || key == "" {
		return nil, assetError(503, "gateway probe credentials unavailable")
	}

	// An acknowledged Ingress can remain absent from the gateway's active
	// routes. Reconcile once with a fresh identity only after the first route
	// was removed and every response was an empty, unmarked routing 404.
	// Leave room for inference within the Dashboard's 10s request budget.
	result, err := h.probeWithTemporaryRoute(ctx, *target, key, provider, model, payload, 2*time.Second)
	if err == errProbeRouteNotReady && ctx.Err() == nil {
		return h.probeWithTemporaryRoute(ctx, *target, key, provider, model, payload, 4*time.Second)
	}
	return result, err
}

func (h *gatewayAssets) probeWithTemporaryRoute(ctx context.Context, target url.URL, key, provider, model string, payload map[string]any, propagation time.Duration) (result any, err error) {
	// Higress retains the upstream secret. Isolate the request from production
	// routes and prove it reached the requested provider before accepting a result.
	id := strings.ToLower(rand.Text())
	name := gateway.ModelProbeRoutePrefix + id
	target.Path = "/_agentteams/model-probe/" + id + "/v1/chat/completions"
	target.RawPath = ""
	route := map[string]any{
		"name":              name,
		"pathPredicate":     map[string]any{"matchType": "PRE", "matchValue": target.Path},
		"headerPredicates":  []any{map[string]any{"key": modelProbeRouteHeader, "matchType": "EQUAL", "matchValue": id, "caseSensitive": true}},
		"authConfig":        map[string]any{"enabled": true, "allowedCredentialTypes": []string{"key-auth"}, "allowedConsumers": []string{"manager"}},
		"headerControl":     map[string]any{"enabled": true, "response": map[string]any{"set": []any{map[string]string{"key": modelProbeRouteHeader, "value": id}}}},
		"upstreams":         []any{map[string]any{"provider": provider, "weight": 100}},
		"proxyNextUpstream": map[string]any{"enabled": false},
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, cleanupErr := h.ai(cleanup, http.MethodDelete, "routes", name, nil); cleanupErr != nil {
			result, err = nil, assetError(502, "gateway could not remove the temporary model probe route")
		}
	}()
	if _, err := h.ai(ctx, http.MethodPost, "routes", "", route); err != nil {
		return nil, err
	}
	headers := map[string]string{
		"Content-Type": "application/json", "Authorization": "Bearer " + key, modelProbeRouteHeader: id,
	}
	return runModelProbe(ctx, target.String(), model, payload, headers, id, propagation)
}

func runModelProbe(ctx context.Context, endpoint, model string, payload map[string]any, headers map[string]string, marker string, propagation time.Duration) (any, error) {
	body, _ := json.Marshal(payload)
	request, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, assetError(400, "invalid model endpoint")
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	started := time.Now()
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := hc.Do(request)
	scope := "upstream"
	if marker != "" {
		scope = "saved_connection"
		// The Console acknowledges a route before it propagates to Envoy.
		// Only retry unmatched responses. The selected provider is called once.
		until := started.Add(propagation)
		for err == nil && res.Header.Get(modelProbeRouteHeader) != marker {
			// A missing response marker alone does not prove that inference
			// never ran. Do not replay a potentially billable request.
			missing := res.StatusCode == http.StatusNotFound && res.Header.Get(modelProbeRouteHeader) == ""
			if missing {
				var b [1]byte
				n, readErr := io.ReadFull(res.Body, b[:])
				missing = n == 0 && readErr == io.EOF
			}
			res.Body.Close()
			if !missing {
				return nil, assetError(502, "gateway did not confirm the saved model probe route")
			}
			if time.Now().After(until) {
				return nil, errProbeRouteNotReady
			}
			select {
			case <-ctx.Done():
				return nil, assetError(502, "gateway did not confirm the saved model probe route")
			case <-time.After(250 * time.Millisecond):
			}
			retry := request.Clone(ctx)
			retry.Body = io.NopCloser(bytes.NewReader(body))
			res, err = hc.Do(retry)
		}
	}
	success := false
	message := "model upstream connection failed or timed out"
	if err == nil {
		defer res.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 2<<20))
		value := decodeObject(raw)
		if res.StatusCode >= 200 && res.StatusCode < 300 && value["error"] == nil && value["success"] != false {
			if items, ok := value["choices"].([]any); ok && len(items) > 0 {
				m := object(object(items[0])["message"])
				success = hasModelText(m["content"]) || hasModelText(m["reasoning_content"])
			}
			success = success || hasModelText(value["content"])
			if candidates, ok := value["candidates"].([]any); ok && len(candidates) > 0 {
				success = success || hasModelText(object(object(candidates[0])["content"])["parts"])
			}
			message = "model responded without generated content"
			if success {
				message = "model upstream generated content; Worker gateway authorization is not verified"
				if marker != "" {
					message = "saved model connection generated content through the gateway"
				}
			}
		} else if res.StatusCode == http.StatusTooManyRequests && modelQuotaExhausted(value) {
			return map[string]any{
				"success": false, "code": "insufficient_quota",
				"message": "model upstream returned HTTP 429: insufficient API quota; check the API project's credits and spending limit",
				"model":   model, "latencyMs": time.Since(started).Milliseconds(), "scope": scope,
			}, nil
		} else {
			message = fmt.Sprintf("model upstream returned HTTP %d; check endpoint, model, credential and quota", res.StatusCode)
		}
	}
	return map[string]any{"success": success, "message": message, "model": model, "latencyMs": time.Since(started).Milliseconds(), "scope": scope}, nil
}

// Only expose a fixed diagnostic. Provider messages can contain private data.
func modelQuotaExhausted(value map[string]any) bool {
	detail := object(value["error"])
	code := textField(detail["code"])
	return code == "credit_balance_exhausted" || code == "insufficient_quota" || textField(detail["type"]) == "insufficient_quota"
}

func hasModelText(value any) bool {
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text) != ""
	}
	if parts, ok := value.([]any); ok {
		for _, part := range parts {
			if strings.TrimSpace(textField(object(part)["text"])) != "" {
				return true
			}
		}
	}
	return false
}
