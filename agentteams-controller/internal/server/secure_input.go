package server

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Manager-authored copy is plain text, never a destination, input type or default value.
type secureInputDisplay struct {
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	Label       string `json:"label,omitempty"`
	Placeholder string `json:"placeholder,omitempty"`
	SubmitLabel string `json:"submitLabel,omitempty"`
}

func (d *secureInputDisplay) valid() bool {
	if d == nil {
		return true
	}
	for _, field := range []struct {
		text  *string
		limit int
	}{
		{&d.Title, 64}, {&d.Description, 160}, {&d.Label, 32}, {&d.Placeholder, 80}, {&d.SubmitLabel, 16},
	} {
		for _, r := range *field.text {
			if !unicode.IsPrint(r) {
				return false
			}
		}
		*field.text = strings.TrimSpace(*field.text)
		if utf8.RuneCountInString(*field.text) > field.limit {
			return false
		}
	}
	return true
}

// Only the authenticated recipient receives a key. No credential, even
// encrypted, belongs in the request registry or in a Matrix message.
type secureInputSpec struct {
	Field     string              `json:"field,omitempty"`
	Recipient string              `json:"recipient"`
	Name      string              `json:"name"`
	Provider  string              `json:"provider"`
	Model     string              `json:"model,omitempty"`
	Display   *secureInputDisplay `json:"display,omitempty"`
}

type secureInput struct {
	nativeBusy, started bool
	persisted           bool
	ConfirmedAt         time.Time `json:"confirmedAt,omitzero"`
	secureInputSpec
	ID             string    `json:"id"`
	Target         string    `json:"target"`
	Endpoint       string    `json:"endpoint"`
	CredentialType string    `json:"credentialType,omitempty"`
	Status         string    `json:"status"`
	ExpiresAt      time.Time `json:"expiresAt"`
	PublicKey      []byte    `json:"publicKey,omitempty"`
	key            *rsa.PrivateKey
	mcpTarget      secureMCPTarget
	binding        inputBinding
	loginTarget    nativeDestination
	loginAttempt   uint64
}

type secureMCPTarget struct {
	endpoint, createdAt, updatedAt, authType, username, parameter, location string
}

func registeredSecureMCPTarget(record *managedMCP) secureMCPTarget {
	c := record.Connection
	return secureMCPTarget{c.BackendURL, record.CreatedAt, record.UpdatedAt, c.Auth.Type, c.Auth.Username, c.Auth.Name, c.Auth.In}
}

type secureInputs struct {
	prefix    auth.ResourcePrefix
	reader    client.Reader
	namespace string
	assets    *gatewayAssets
	mu        sync.Mutex
	entries   map[string]*secureInput
}

func newSecureInputs(assets *gatewayAssets, reader client.Reader, namespace string) *secureInputs {
	return &secureInputs{reader: reader, namespace: namespace, assets: assets, entries: make(map[string]*secureInput)}
}

// Match Matrix authentication by the reconciled identity, never by display
// name or the localpart supplied in a conversation.
func (s *secureInputs) eligibleRecipient(ctx context.Context, id string) (bool, error) {
	var humans v1.HumanList
	if s.reader == nil {
		return false, errors.New("identity reader unavailable")
	}
	if err := s.reader.List(ctx, &humans, client.InNamespace(s.namespace)); err != nil {
		return false, err
	}
	for _, human := range humans.Items {
		if human.Status.MatrixUserID == id && human.DeletionTimestamp.IsZero() && human.Spec.PermissionLevel == 1 {
			return true, nil
		}
	}
	return false, nil
}

var inputModel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,127}$`)
var inputRecipient = regexp.MustCompile(`^@[^:\s]+:[^\s]+$`)

// Bind each provider to a trusted destination. Never accept an Agent-supplied
// URL, field schema, token or arbitrary gateway payload.
func (s *secureInputs) create(w http.ResponseWriter, r *http.Request) {
	var spec secureInputSpec
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	dec.DisallowUnknownFields()
	if dec.Decode(&spec) != nil || !spec.Display.valid() || !inputRecipient.MatchString(spec.Recipient) || !validInputName(spec) {
		httputil.WriteError(w, 400, "invalid secure input request")
		return
	}
	caller := auth.CallerFromContext(r.Context())
	if caller != nil && caller.Role == auth.RoleAdmin && (!nativeInput(spec.Provider) || spec.Recipient != caller.MatrixUserID) {
		httputil.WriteError(w, 403, "administrator may only request personal native sign-in")
		return
	}
	if spec.Provider == "model-key" && spec.Field == "" {
		spec.Field = "apiKey"
	}
	needsField := spec.Provider == "agent-env" || spec.Provider == "mcp-header" || spec.Provider == "model-key"
	if needsField != (spec.Field != "") || len(spec.Field) > 128 || (spec.Provider == "model-key" && spec.Field != "apiKey") {
		httputil.WriteError(w, 400, "expected apiKey for model-key, a header for mcp-header or a variable for agent-env")
		return
	}
	if spec.Provider == "agent-env" && s.assets.resources != nil && !s.assets.resources.validateWorkerEnvRequest(w, r, map[string]string{spec.Field: ""}) {
		return
	}
	var binding inputBinding
	var loginTarget nativeDestination
	var endpoint string
	if adapter := subscriptionFor(spec.Provider); adapter != nil {
		var err error
		binding, loginTarget, err = s.nativeTarget(r.Context(), spec)
		if err != nil {
			httputil.WriteError(w, 409, "select an existing compatible member")
			return
		}
		endpoint = binding.endpoint
		display := adapter.display
		spec.Display = &display
	} else {
		switch spec.Provider {
		case "github":
			endpoint = "https://api.githubcopilot.com/mcp/"
		case "bailian":
			endpoint = "https://dashscope.aliyuncs.com/compatible-mode/v1"
		case "openai":
			endpoint = "https://api.openai.com/v1"
		case "agent-env", "model-key", "mcp-header":
			var err error
			binding, err = s.bindInput(r.Context(), &spec)
			if err != nil {
				var a *gatewayAssetError
				if errors.As(err, &a) {
					httputil.WriteError(w, a.status, a.message)
				} else {
					httputil.WriteError(w, 503, "cannot check secure input destination")
				}
				return
			}
			endpoint = binding.endpoint
		case "mcp":
		default:
			httputil.WriteError(w, 400, "unsupported provider; use model-key, mcp-header, agent-env, bailian, openai, github or mcp")
			return
		}
	}
	modelConnection := spec.Provider == "bailian" || spec.Provider == "openai"
	if modelConnection && !inputModel.MatchString(spec.Model) {
		httputil.WriteError(w, 400, "invalid model; provide the upstream model ID with --model")
		return
	}
	if !modelConnection && spec.Model != "" {
		httputil.WriteError(w, 400, "model is only accepted for model providers")
		return
	}
	eligible, err := s.eligibleRecipient(r.Context(), spec.Recipient)
	if err != nil {
		httputil.WriteError(w, 503, "cannot verify recipient")
		return
	}
	if !eligible {
		httputil.WriteError(w, 403, "administrator recipient required")
		return
	}
	target, err := s.checkConnection(r.Context(), spec)
	if err != nil {
		var asset *gatewayAssetError
		if errors.As(err, &asset) {
			httputil.WriteError(w, asset.status, asset.message)
		} else {
			httputil.WriteError(w, 503, "cannot check the gateway connection")
		}
		return
	}
	if spec.Provider == "mcp" {
		endpoint = target.endpoint
		label := map[string]string{"bearer": "Bearer Token", "api-key": "API Key", "basic": "密码"}[target.authType]
		spec.Display = &secureInputDisplay{
			Title: "更新 MCP 认证", Description: "用于更新此 MCP 连接的后端认证。",
			Label: label, Placeholder: "输入" + label,
		}
	}
	// Probe login before inference becomes Ready. Do not hold the ticket
	// lock during Docker calls or start OAuth on the administrator's behalf.
	if adapter := subscriptionFor(spec.Provider); adapter != nil && spec.Provider == adapter.worker && r.URL.Query().Get("waitForLogin") == "true" {
		probeID, err := randomHex(16)
		if err != nil {
			httputil.WriteError(w, 500, "cannot create request")
			return
		}
		probe := &secureInput{secureInputSpec: spec, ID: probeID, binding: binding}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		for {
			if _, err := s.nativeAction(ctx, probe, "status", ""); err == nil {
				break
			}
			select {
			case <-ctx.Done():
				httputil.WriteError(w, 503, "worker login service unavailable")
				return
			case <-time.After(time.Second):
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.entries) >= 128 {
		httputil.WriteError(w, 429, "too many secure input requests")
		return
	}
	id, err := randomHex(16)
	if err != nil {
		httputil.WriteError(w, 500, "cannot create request")
		return
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		httputil.WriteError(w, 500, "cannot generate key")
		return
	}
	const ttl = 10 * time.Minute
	req := &secureInput{secureInputSpec: spec, ID: id, Endpoint: endpoint, CredentialType: target.authType,
		Status: "pending", ExpiresAt: time.Now().Add(ttl), key: key, mcpTarget: target}
	req.binding = binding
	req.loginTarget = loginTarget
	req.Target = spec.Name
	if spec.Field != "" {
		req.Target += " · " + spec.Field
	}
	if spec.Model != "" {
		req.Target += " · " + spec.Model
	}
	s.entries[id] = req
	time.AfterFunc(ttl, func() { s.expireLogin(id) })
	httputil.WriteJSON(w, http.StatusCreated, req)
}

func (s *secureInputs) checkConnection(ctx context.Context, spec secureInputSpec) (secureMCPTarget, error) {
	if nativeInput(spec.Provider) {
		return secureMCPTarget{}, nil
	}
	h := s.assets
	h.mu.Lock()
	defer h.mu.Unlock()
	switch spec.Provider {
	case "agent-env", "mcp-header", "model-key":
		return secureMCPTarget{}, nil
	case "github", "mcp":
		record, err := h.readMCP(ctx, spec.Name)
		if err != nil {
			return secureMCPTarget{}, err
		}
		if spec.Provider == "mcp" {
			if record == nil || !record.Managed {
				return secureMCPTarget{}, assetError(404, "managed MCP connection not found")
			}
			c := record.Connection
			if (c.Kind != "proxy" && c.Kind != "rest") || c.Auth.Type == "none" || validateMCP(record) != nil {
				return secureMCPTarget{}, assetError(400, "register a valid HTTP MCP connection with backend authentication first")
			}
			return registeredSecureMCPTarget(record), nil
		}
		if record != nil {
			return secureMCPTarget{}, assetError(409, "MCP connection name already exists; choose a new name or use mcp to update the registered credential")
		}
	default:
		existing, err := h.ai(ctx, "GET", "providers", spec.Name, nil)
		if err != nil {
			return secureMCPTarget{}, err
		}
		if existing != nil {
			return secureMCPTarget{}, assetError(409, "model connection name already exists; choose a new name or update it in Dashboard settings")
		}
	}
	return secureMCPTarget{}, nil
}

type sealedInput struct {
	WrappedKey []byte `json:"wrappedKey"`
	IV         []byte `json:"iv"`
	Ciphertext []byte `json:"ciphertext"`
}

func (in sealedInput) open(key *rsa.PrivateKey, id string, password bool) (string, error) {
	invalid := errors.New("invalid encrypted input")
	dek, err := rsa.DecryptOAEP(sha256.New(), rand.Reader, key, in.WrappedKey, nil)
	if err != nil || len(dek) != 32 {
		return "", invalid
	}
	block, err := aes.NewCipher(dek)
	if err != nil {
		return "", invalid
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || len(in.IV) != gcm.NonceSize() {
		return "", invalid
	}
	plain, err := gcm.Open(nil, in.IV, in.Ciphertext, []byte(id))
	if err != nil || len(plain) == 0 || len(plain) > 4096 {
		return "", invalid
	}
	value := string(plain)
	if password {
		if !utf8.Valid(plain) || strings.ContainsFunc(value, unicode.IsControl) {
			return "", invalid
		}
	} else if strings.ContainsFunc(value, func(r rune) bool { return r < 33 || r > 126 }) {
		return "", invalid
	}
	return value, nil
}

func (s *secureInputs) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	caller := auth.CallerFromContext(r.Context())
	if caller == nil {
		httputil.WriteError(w, 401, "login required")
		return
	}
	id, action := r.PathValue("id"), r.PathValue("action")
	if id == "" {
		if caller.Role != auth.RoleManager && caller.Role != auth.RoleAdmin {
			httputil.WriteError(w, 403, "manager required")
			return
		}
		s.create(w, r)
		return
	}
	var envelope sealedInput
	if (action == "submit" || action == "complete") && caller.Role == auth.RoleAdmin {
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 12<<10)).Decode(&envelope) != nil {
			httputil.WriteError(w, 400, "invalid input")
			return
		}
	}
	s.mu.Lock()
	req := s.entries[id]
	if req == nil || !time.Now().Before(req.ExpiresAt) {
		s.mu.Unlock()
		if s.serveLoginReceipt(w, r, caller, id) {
			return
		}
		httputil.WriteError(w, 410, "request expired")
		return
	}
	recipient := caller.Role == auth.RoleAdmin && caller.MatrixUserID == req.Recipient
	if !recipient && !(caller.Role == auth.RoleManager && r.Method == "GET") {
		s.mu.Unlock()
		httputil.WriteError(w, 403, "wrong recipient")
		return
	}
	if r.Method == "GET" {
		view := *req
		s.mu.Unlock()
		if err := s.saveLoginReceipt(r.Context(), view); err != nil {
			httputil.WriteError(w, 503, "login receipt unavailable")
			return
		}
		if recipient && view.key != nil {
			view.PublicKey, _ = x509.MarshalPKIXPublicKey(&view.key.PublicKey)
		}
		httputil.WriteJSON(w, 200, view)
		return
	}
	// The watcher can settle a ticket just before the returning client checks
	// status. Allow a live read on the original ticket until its deadline.
	if nativeInput(req.Provider) && (req.Status == "pending" || (req.deviceLogin() && req.Status == "saved" && action == "status")) {
		if req.nativeBusy {
			s.mu.Unlock()
			httputil.WriteError(w, 409, "login operation in progress")
			return
		}
		browser := backend.BrowserSubscription(subscriptionFor(req.Provider).runtime)
		if (browser || req.Provider == "qoder-subscription-worker") && action == "submit" {
			s.mu.Unlock()
			httputil.WriteError(w, 400, "complete sign-in at the provider")
			return
		}
		if action == "start" || action == "status" || action == "logout" || (action == "cancel" && req.started) || (browser && action == "complete" && req.started) {
			var payload string
			operation := action
			if browser && action == "start" {
				payload = r.URL.Query().Get("port")
				if payload == "" {
					s.mu.Unlock()
					httputil.WriteError(w, 400, "local dashboard port required")
					return
				}
			}
			if action == "complete" {
				var err error
				payload, err = envelope.open(req.key, id, false)
				if err != nil {
					s.mu.Unlock()
					httputil.WriteError(w, 400, "invalid callback")
					return
				}
				operation = "submit"
			}
			mutate := action != "status"
			if mutate {
				req.nativeBusy = true
			}
			if action == "start" && !req.deviceLogin() {
				req.started = true
			}
			view := *req
			s.mu.Unlock()
			w.Header().Set("Cache-Control", "no-store")
			ctx := r.Context()
			if mutate {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
				defer cancel()
			}
			result, err := s.nativeAction(ctx, &view, operation, payload)
			s.mu.Lock()
			if mutate {
				req.nativeBusy = false
			}
			if err == nil && action == "start" && req.deviceLogin() {
				req.loginAttempt++
				req.started = true
			} else if err == nil && action == "status" && result.Authenticated && req.deviceLogin() {
				req.confirmDeviceLogin(view)
			} else if err == nil && (action == "cancel" || action == "logout" || result.Authenticated) {
				req.started = false
			}
			if err == nil && action == "cancel" {
				req.Status, req.key = "cancelled", nil
			}
			view = *req
			expired := !time.Now().Before(req.ExpiresAt)
			s.mu.Unlock()
			if expired {
				s.expireLogin(id)
				httputil.WriteError(w, 410, "request expired")
			} else if err != nil {
				httputil.WriteError(w, 409, "native login unavailable")
			} else if action == "start" && view.deviceLogin() && view.started {
				s.watchDeviceLogin(id, view.loginAttempt, s.nativeAction)
				httputil.WriteJSON(w, 200, result)
			} else if saveErr := s.saveLoginReceipt(ctx, view); saveErr != nil {
				httputil.WriteError(w, 503, "login receipt unavailable")
			} else if action == "cancel" {
				httputil.WriteJSON(w, 200, view)
			} else {
				httputil.WriteJSON(w, 200, result)
			}
			return
		}
	}
	if req.Status != "pending" {
		s.mu.Unlock()
		httputil.WriteError(w, 409, "request already handled")
		return
	}
	var verificationURL string
	switch action {
	case "cancel":
		req.Status, req.key = "cancelled", nil
	case "submit":
		secret, err := envelope.open(req.key, id, req.CredentialType == "basic" || req.Provider == "agent-env" || req.Provider == "mcp-header")
		if err != nil {
			s.mu.Unlock()
			httputil.WriteError(w, 400, "invalid encrypted input")
			return
		}
		req.Status, req.key = "processing", nil
		s.mu.Unlock()
		// A disconnected browser must not cause a second save on retry.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 60*time.Second)
		defer cancel()
		var status string
		if nativeInput(req.Provider) {
			result, err := s.nativeAction(ctx, req, "submit", secret)
			switch {
			case err != nil:
				status = "failed"
			case result.Reason == "verification_required":
				status, verificationURL = result.Reason, result.URL
			case result.Reason == "region_unavailable":
				status = result.Reason
			case result.Authenticated:
				status = "saved"
			default:
				status = "failed"
			}
		} else {
			status = s.save(ctx, req, secret)
		}
		s.mu.Lock()
		req.Status = status
	default:
		s.mu.Unlock()
		httputil.WriteError(w, 404, "unknown action")
		return
	}
	result := *req
	s.mu.Unlock()
	// Only return the challenge to the submitting human. Never persist it in the ticket.
	httputil.WriteJSON(w, 200, struct {
		secureInput
		VerificationURL string `json:"verificationURL,omitempty"`
	}{result, verificationURL})
}

// The existing gateway handlers own persistence. Do not echo their response
// bodies or upstream errors, which may contain credential material.
func (s *secureInputs) save(ctx context.Context, req *secureInput, secret string) string {
	h := s.assets
	h.mu.Lock()
	defer h.mu.Unlock()
	if req.binding.endpoint != "" {
		return s.saveBinding(ctx, req, secret)
	}
	if req.Provider == "mcp" {
		record, err := h.readMCP(ctx, req.Name)
		if err != nil {
			return "failed"
		}
		if record == nil || !record.Managed || registeredSecureMCPTarget(record) != req.mcpTarget {
			return "conflict"
		}
		record.Connection.Auth.Secret = secret
		raw, _ := json.Marshal(record)
		if _, err := h.saveMCP(ctx, raw); err != nil {
			return "failed"
		}
	} else if req.Provider == "github" {
		old, err := h.readMCP(ctx, req.Name)
		if err != nil {
			return "failed"
		}
		if old != nil {
			return "conflict"
		}
		raw, _ := json.Marshal(managedMCP{Name: req.Name, Connection: mcpConnection{
			Kind: "proxy", BackendURL: req.Endpoint, Transport: "streaminghttp", Timeout: 15000,
			Auth:    mcpAuth{Type: "bearer", Secret: secret},
			Headers: []mcpParameter{{Name: "X-MCP-Toolsets", Value: "repos,issues,pull_requests"}},
		}})
		if _, err := h.saveMCP(ctx, raw); err != nil {
			return "failed"
		}
	} else {
		old, err := h.ai(ctx, "GET", "providers", req.Name, nil)
		if err != nil {
			return "failed"
		}
		if old != nil {
			return "conflict"
		}
		raw, _ := json.Marshal(map[string]any{"name": req.Name, "type": "openai", "protocol": "openai/v1", "tokens": []string{secret},
			"rawConfigs": map[string]any{"openaiCustomUrl": req.Endpoint, "modelMapping": map[string]string{req.Model: req.Model}}})
		if _, err := h.models(ctx, gatewayAssetRequest{Action: "save", Input: raw}); err != nil {
			return "failed"
		}
	}
	return "saved"
}

// A mutation that crosses the deadline performs cleanup when it returns.
func (s *secureInputs) expireLogin(id string) {
	s.mu.Lock()
	req := s.entries[id]
	if req == nil || req.nativeBusy {
		s.mu.Unlock()
		return
	}
	delete(s.entries, id)
	if req.Status != "pending" || !req.started {
		s.mu.Unlock()
		return
	}
	view := *req
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, _ = s.nativeAction(ctx, &view, "cancel", "")
}

// Called under the ticket lock after a status read outside the lock. A stale
// read must never override a cancellation or complete a subsequent attempt.
func (req *secureInput) confirmDeviceLogin(view secureInput) {
	if !view.started || !req.started || req.nativeBusy || req.loginAttempt != view.loginAttempt || req.Status != "pending" || !time.Now().Before(req.ExpiresAt) {
		return
	}
	req.Status, req.started, req.key = "saved", false, nil
	req.ConfirmedAt = time.Now().UTC()
}
