package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/secureenv"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Only keep a fingerprint of the resolved target in the pending ticket.
// Re-read it under the gateway lock on submit, before any side effects.
type inputBinding struct {
	endpoint string
	snapshot [32]byte
}

var inputName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

func validInputName(s secureInputSpec) bool {
	if s.Provider == "model-key" || s.Provider == "agent-env" {
		return inputName.MatchString(s.Name)
	}
	return assetName.MatchString(s.Name)
}

func bindTarget(endpoint string, target any) inputBinding {
	raw, _ := json.Marshal(target)
	return inputBinding{endpoint, sha256.Sum256(raw)}
}

func (s *secureInputs) bindInput(ctx context.Context, spec *secureInputSpec) (inputBinding, error) {
	s.assets.mu.Lock()
	defer s.assets.mu.Unlock()
	switch spec.Provider {
	case "agent-env":
		spec.Display = &secureInputDisplay{Title: "Agent 环境变量", Description: "值将提供给此 Agent 及其运行的工具。保存后可能重启该 Agent。", Label: "变量值", Placeholder: "输入变量值", SubmitLabel: "保存并应用"}
	case "mcp-header":
		spec.Display = &secureInputDisplay{Title: "MCP 请求头", Description: "此值将随请求发给下方服务。请核对地址和请求头名称。", Label: "请求头值", Placeholder: "输入完整请求头值"}
	case "model-key":
		spec.Display = &secureInputDisplay{Title: "模型 API Key", Description: "更新此连接的 API Key，影响使用该连接的所有 Agent。", Label: "API Key", Placeholder: "输入 API Key"}
	}
	b, _, err := s.assets.inputDestination(ctx, *spec)
	return b, err
}

func (h *gatewayAssets) inputDestination(ctx context.Context, spec secureInputSpec) (inputBinding, any, error) {
	switch spec.Provider {
	case "agent-env":
		if !secureenv.Allowed(spec.Field) {
			return inputBinding{}, nil, assetError(400, "invalid or reserved environment variable")
		}
		if h.resources == nil || h.resources.client == nil {
			return inputBinding{}, nil, assetError(503, "worker registry unavailable")
		}
		var w v1.Worker
		if err := h.resources.client.Get(ctx, client.ObjectKey{Namespace: h.resources.namespace, Name: spec.Name}, &w); err != nil || w.UID == "" || !w.DeletionTimestamp.IsZero() {
			return inputBinding{}, nil, assetError(404, "existing Worker required")
		}
		if _, exists := w.Spec.Env[spec.Field]; exists {
			return inputBinding{}, nil, assetError(409, "ordinary environment variable already exists")
		}
		return bindTarget("agent-env://"+spec.Name+"/"+spec.Field, []any{w.UID, w.Generation, w.Spec}), &w, nil
	case "mcp-header":
		record, err := h.readMCP(ctx, spec.Name)
		if err != nil {
			return inputBinding{}, nil, err
		}
		if record == nil || !record.Managed || record.Connection.Kind == "database" || validateMCP(record) != nil {
			return inputBinding{}, nil, assetError(400, "registered HTTP MCP required")
		}
		binding := bindTarget(record.Connection.BackendURL, record)
		scratch := record.Connection
		scratch.Headers = append([]mcpParameter(nil), scratch.Headers...)
		if !setInputHeader(&scratch, spec.Field, "Bearer check") {
			return inputBinding{}, nil, assetError(400, "invalid, reserved or conflicting MCP header")
		}
		return binding, record, nil
	case "model-key":
		value, err := h.ai(ctx, "GET", "providers", spec.Name, nil)
		if err != nil {
			return inputBinding{}, nil, err
		}
		p := object(value)
		typ := textField(p["type"])
		if textField(p["name"]) != spec.Name || !inputName.MatchString(typ) {
			return inputBinding{}, nil, assetError(404, "registered model connection required")
		}
		raw := object(p["rawConfigs"])
		for _, list := range []any{p["tokens"], raw["apiTokens"]} {
			if tokens, ok := list.([]any); ok && len(tokens) > 1 {
				return inputBinding{}, nil, assetError(409, "multiple keys configured; use connection settings")
			}
		}
		endpoint := textField(raw["openaiCustomUrl"])
		if endpoint == "" {
			endpoint = "model://" + spec.Name + "/" + typ
		} else {
			u, e := url.Parse(endpoint)
			if e != nil || u.User != nil || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
				return inputBinding{}, nil, assetError(400, "invalid model endpoint")
			}
			if port := raw["openaiCustomServicePort"]; port != nil && u.Port() == "" {
				endpoint = restoreModelPort(u, port)
			}
		}
		return bindTarget(endpoint, p), p, nil
	}
	return inputBinding{}, nil, assetError(400, "unknown target")
}

func setInputHeader(c *mcpConnection, field, value string) bool {
	if !mcpParameterName.MatchString(field) {
		return false
	}
	if c.Auth.Type == "api-key" && c.Auth.In == "header" && strings.EqualFold(c.Auth.Name, field) {
		c.Auth.Secret = value
		return true
	}
	if strings.EqualFold(field, "Authorization") {
		if c.Auth.Type == "none" {
			c.Auth = mcpAuth{Type: "api-key", In: "header", Name: "Authorization", Secret: value}
			return true
		}
		if c.Auth.Type == "bearer" {
			scheme, token, ok := strings.Cut(value, " ")
			if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
				return false
			}
			c.Auth.Secret = token
			return true
		}
		return false
	}
	if protectedMCPHeader.MatchString(field) {
		return false
	}
	for i, p := range c.Headers {
		if strings.EqualFold(field, p.Name) {
			c.Headers[i] = mcpParameter{Name: p.Name, Value: value, Secret: true}
			return true
		}
	}
	if len(c.Headers)+len(c.Query) >= 32 {
		return false
	}
	c.Headers = append(c.Headers, mcpParameter{Name: field, Value: value, Secret: true})
	return true
}

func (s *secureInputs) saveBinding(ctx context.Context, req *secureInput, secret string) string {
	h := s.assets
	b, record, err := h.inputDestination(ctx, req.secureInputSpec)
	if err != nil || b != req.binding {
		return "conflict"
	}
	switch req.Provider {
	case "agent-env":
		return h.resources.storePrivateEnv(ctx, record.(*v1.Worker), req.Field, secret)
	case "mcp-header":
		m := record.(*managedMCP)
		if !setInputHeader(&m.Connection, req.Field, secret) {
			return "failed"
		}
		raw, _ := json.Marshal(m)
		_, err = h.saveMCP(ctx, raw)
	case "model-key":
		p := record.(map[string]any)
		raw := object(p["rawConfigs"])
		if raw != nil {
			delete(raw, "apiTokens")
			if textField(raw["openaiCustomUrl"]) != "" {
				raw["openaiCustomUrl"] = b.endpoint
			}
		}
		p["tokens"] = []string{secret}
		_, err = h.ai(ctx, "PUT", "providers", req.Name, p)
	default:
		return "failed"
	}
	if err != nil {
		return "failed"
	}
	return "saved"
}

func (h *ResourceHandler) storePrivateEnv(ctx context.Context, w *v1.Worker, field, value string) string {
	old, err := secureenv.Read(ctx, h.client, w.Namespace, w.Name, w.UID, w.Spec.SecureEnvRevision)
	if err != nil {
		return "failed"
	}
	values := map[string][]byte{}
	if old != nil {
		for k, v := range old.Data {
			values[k] = v
		}
	}
	values[field] = []byte(value)
	rev, err := randomHex(16)
	if err != nil {
		return "failed"
	}
	next := secureenv.New(w, rev, values)
	if h.client.Create(ctx, next) != nil {
		return "failed"
	}
	w.Spec.SecureEnvRevision = rev
	if err := h.client.Update(ctx, w); err != nil {
		// A timeout may hide a committed update. Only delete on a definitive rejection.
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			_ = h.client.Delete(ctx, next)
			return "conflict"
		}
		return "failed"
	}
	if w.Spec.SecureEnvRevision != rev {
		_ = h.client.Delete(ctx, next)
		return "failed"
	}
	if old != nil {
		_ = h.client.Delete(ctx, old)
	}
	return "saved"
}

func restoreModelPort(u *url.URL, port any) string {
	if n, ok := port.(float64); ok && n >= 1 && n <= 65535 && !(n == 443 && u.Scheme == "https" || n == 80 && u.Scheme == "http") {
		u.Host = net.JoinHostPort(u.Hostname(), strconv.Itoa(int(n)))
	}
	return u.String()
}

// An ordinary settings update must never shadow an injected value or
// prevent the Worker from starting by defining a second value for its key.
func (h *ResourceHandler) checkPrivateEnvCollision(out http.ResponseWriter, r *http.Request, w *v1.Worker, env map[string]string) bool {
	if w.Spec.SecureEnvRevision == "" || len(env) == 0 {
		return true
	}
	stored, err := secureenv.Read(r.Context(), h.client, w.Namespace, w.Name, w.UID, w.Spec.SecureEnvRevision)
	if err != nil {
		httputil.WriteError(out, 503, "cannot check private environment")
		return false
	}
	for k := range env {
		if _, taken := stored.Data[k]; taken {
			httputil.WriteError(out, 409, "use secure input to change a private variable")
			return false
		}
	}
	return true
}
