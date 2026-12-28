package backend

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

func BrowserSubscription(runtime string) bool {
	return runtime == RuntimeQwenChatGPT || runtime == RuntimeDSHChatGPT
}

// WorkerSubscription identifies account adapters without a Manager entry point.
func WorkerSubscription(runtime string) bool {
	return v1beta1.WorkerOnlyProfile(runtime)
}

func IsSubscription(runtime string) bool {
	_, service := v1beta1.RuntimeFields(runtime)
	return service != ""
}

func (d *DockerBackend) subscriptionImage(runtime string) (image, setting string) {
	switch runtime {
	case RuntimeQwenChatGPT:
		return d.config.QwenChatGPTImage, "AGENTTEAMS_QWENPAW_CHATGPT_IMAGE"
	case RuntimeQoderSubscription:
		return d.config.QoderSubscriptionImage, "AGENTTEAMS_QODER_SUBSCRIPTION_IMAGE"
	case RuntimeDSHChatGPT:
		return d.config.DSHChatGPTImage, "AGENTTEAMS_DEEPSEEK_CHATGPT_IMAGE"
	case RuntimeChatGPT:
		return d.config.CodexWorkerImage, "AGENTTEAMS_CODEX_WORKER_IMAGE"
	case RuntimeAntigravity:
		return d.config.AntigravityImage, "AGENTTEAMS_ANTIGRAVITY_IMAGE"
	}
	return "", ""
}

// ValidateWorkerSubscriptionImage includes the opt-in Kubernetes Worker path.
// Manager admission still uses ValidateSubscriptionImage (Docker only).
func (r *Registry) ValidateWorkerSubscriptionImage(ctx context.Context, runtime, requested string) error {
	if r != nil && runtime == RuntimeChatGPT {
		if _, err := r.GetWorkerBackend(ctx, "docker"); err != nil {
			if b, _ := r.GetWorkerBackend(ctx, "k8s"); b != nil {
				if k, ok := b.(*K8sBackend); ok {
					return k.validateCodexImage(requested)
				}
			}
		}
	}
	return r.ValidateSubscriptionImage(ctx, runtime, requested)
}

// ValidateSubscriptionImage checks the operator's configuration before saving a
// member. A temporary daemon outage does not change the configured image.
func (r *Registry) ValidateSubscriptionImage(ctx context.Context, runtime, requested string) error {
	if !IsSubscription(runtime) {
		return nil
	}
	if r != nil {
		wb, _ := r.GetWorkerBackend(ctx, "docker")
		if d, ok := wb.(*DockerBackend); ok {
			_, err := d.resolveSubscriptionImage(ctx, runtime, requested)
			return err
		}
	}
	return fmt.Errorf("native subscription requires Docker account isolation")
}

func (d *DockerBackend) resolveSubscriptionImage(ctx context.Context, runtime, requested string) (string, error) {
	image, setting := d.subscriptionImage(runtime)
	if strings.TrimSpace(image) == "" {
		return "", fmt.Errorf("configure %s on the Docker Controller before using %s", setting, runtime)
	}
	if requested == "" || requested == image {
		return image, nil
	}
	if d.trustedSubscriptionDigest(ctx, runtime, requested) {
		return requested, nil
	}
	return "", fmt.Errorf("native account requires the operator-configured harness image")
}

// A migrated subscription may use the pinned ID of its configured image.
// Check the same binding at creation and before forwarding account actions.
func (d *DockerBackend) trustedSubscriptionDigest(ctx context.Context, runtime, image string) bool {
	return (WorkerSubscription(runtime) || runtime == RuntimeAntigravity) &&
		strings.HasPrefix(image, "sha256:") && d.matchesConfiguredHarnessImage(ctx, runtime, image, image)
}

// A native account belongs to the resource instance, never its reusable name.
// Container replacement preserves the volume. A newly created member gets a
// different volume, even if a previous account has not been cleaned up yet.
func (d *DockerBackend) prepareNativeAccount(ctx context.Context, req *CreateRequest) error {
	if req.Owner == nil || req.Owner.GetUID() == "" {
		return fmt.Errorf("native account requires a persistent member UID")
	}
	image, err := d.resolveSubscriptionImage(ctx, req.Runtime, req.Image)
	if err != nil {
		return err
	}
	req.Image = image
	if err := prepareAccountEnvironment(req); err != nil {
		return err
	}
	root := "/var/lib/" + req.Runtime
	name := nativeVolume(req.Runtime, string(req.Owner.GetUID()))

	if err := d.ensureWorkerVolume(ctx, name); err != nil {
		return fmt.Errorf("native account storage unavailable: %w", err)
	}
	req.Volumes = append(req.Volumes, VolumeMount{HostPath: name, ContainerPath: root})
	return nil
}

func prepareAccountEnvironment(req *CreateRequest) error {
	// Never pass generic launch overrides into a process that holds login state.
	if req.Env["AGENTTEAMS_AGENT_ROLE"] == "manager" {
		req.Env["AGENTTEAMS_MANAGER_MATRIX_TOKEN"] = req.Env["AGENTTEAMS_WORKER_MATRIX_TOKEN"]
	}
	// This is the member's MCP consumer token. It is never a model binding.
	if req.Env["AGENTTEAMS_AI_GATEWAY_URL"] != "" {
		req.Env["AGENTTEAMS_MCP_CONSUMER"] = req.Env["AGENTTEAMS_WORKER_GATEWAY_KEY"]
	} else {
		delete(req.Env, "AGENTTEAMS_MCP_CONSUMER")
	}
	for key := range req.Env {
		switch key {
		case "AGENTTEAMS_MANAGER_MATRIX_TOKEN", "AGENTTEAMS_DEFAULT_WORKER_RUNTIME", "AGENTTEAMS_MCP_CONSUMER", "AGENTTEAMS_AI_GATEWAY_URL",
			"AGENTTEAMS_WORKER_NAME", "AGENTTEAMS_WORKER_CR_NAME", "AGENTTEAMS_WORKER_MATRIX_TOKEN",
			"AGENTTEAMS_WORKER_ROOM_ID", "AGENTTEAMS_FS_ACCESS_KEY", "AGENTTEAMS_FS_SECRET_KEY",
			"AGENTTEAMS_FS_ENDPOINT", "AGENTTEAMS_FS_BUCKET", "AGENTTEAMS_STORAGE_PREFIX",
			"AGENTTEAMS_STORAGE_PROVIDER", "AGENTTEAMS_ADMIN_USER", "AGENTTEAMS_MATRIX_DOMAIN",
			"AGENTTEAMS_MATRIX_URL", "AGENTTEAMS_PROCESS_ID", "AGENTTEAMS_INSTANCE_ID",
			"AGENTTEAMS_AGENT_ROLE", "AGENTTEAMS_WORKER_ROLE", "AGENTTEAMS_MANAGER_NAME",
			"AGENTTEAMS_CONTROLLER_URL", "AGENTTEAMS_RUNTIME", "AGENTTEAMS_TEAM_NAME",
			"AGENTTEAMS_OTEL_ENABLED", "AGENTTEAMS_OTEL_CONFIG_REVISION", "AGENTTEAMS_OTEL_CAPTURE_CONTENT",
			"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_PROTOCOL",
			"OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_TRACES_HEADERS":
		default:
			delete(req.Env, key)
		}
	}
	// Only opt in runtimes whose login launcher consumes the private namespace.
	if req.Runtime == RuntimeAntigravity {
		if err := projectLoginProxy(req, "AGENTTEAMS_ANTIGRAVITY_"); err != nil {
			return err
		}
	}
	if WorkerSubscription(req.Runtime) {
		if req.Env == nil {
			req.Env = make(map[string]string)
		}
		if req.Env["AGENTTEAMS_AGENT_ROLE"] == "manager" {
			return fmt.Errorf("subscription requires Worker")
		}
		if req.Runtime == RuntimeQoderSubscription {
			req.Env["AGENTTEAMS_QODER_SUBSCRIPTION"] = "1"
		} else {
			req.Env["AGENTTEAMS_BROWSER_SUBSCRIPTION"] = req.Runtime
		}
	}
	if req.Runtime == RuntimeChatGPT {
		if req.Env == nil {
			req.Env = make(map[string]string)
		}
		req.Env["AGENTTEAMS_CODEX_SUBSCRIPTION"] = "1"
	}
	root := "/var/lib/" + req.Runtime
	for _, mount := range req.Volumes {
		target := path.Clean(mount.ContainerPath)
		if (req.Runtime == RuntimeChatGPT || WorkerSubscription(req.Runtime)) && target != "/root/manager-workspace" && target != "/host-share" {
			return fmt.Errorf("unexpected mount on subscription member")
		}
		if target == "/" || target == "/var" || target == "/var/lib" || target == root ||
			strings.HasPrefix(target, root+"/") {
			return fmt.Errorf("native account volume cannot be overridden")
		}
	}
	return nil
}

func nativeVolume(runtime, uid string) string {
	id := sha256.Sum256([]byte(runtime + "/" + uid))
	return fmt.Sprintf("agentteams-native-%x", id[:16])
}

type NativeModelOption struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Efforts []string `json:"efforts"`
}
type LoginResult struct {
	DeviceCode    string              `json:"deviceCode,omitempty"`
	Models        []NativeModelOption `json:"models,omitempty"`
	Reason        string              `json:"reason,omitempty"`
	URL           string              `json:"url,omitempty"`
	Authenticated bool                `json:"authenticated"`
}

var ticketID = regexp.MustCompile("^[0-9a-f]{32}$")

// NativeLogin pins inspection, private stdin delivery and exec to the same
// Docker ID. A replacement cannot receive a code meant for another member.
func (d *DockerBackend) NativeLogin(ctx context.Context, name, uid, action, ticket, code string) (LoginResult, error) {
	return d.subscriptionLogin(ctx, RuntimeAntigravity, name, uid, action, ticket, code)
}

func (d *DockerBackend) ChatGPTLogin(ctx context.Context, name, uid, action, ticket, code string) (LoginResult, error) {
	if action == "submit" || code != "" {
		return LoginResult{}, fmt.Errorf("enter device codes only at OpenAI")
	}
	return d.subscriptionLogin(ctx, RuntimeChatGPT, name, uid, action, ticket, "")
}

func (d *DockerBackend) BrowserLogin(ctx context.Context, runtime, name, uid, action, ticket, code string) (LoginResult, error) {
	if !BrowserSubscription(runtime) {
		return LoginResult{}, fmt.Errorf("invalid runtime")
	}
	return d.subscriptionLogin(ctx, runtime, name, uid, action, ticket, code)
}

func (d *DockerBackend) QoderLogin(ctx context.Context, name, uid, action, ticket, code string) (LoginResult, error) {
	if code != "" || action == "submit" {
		return LoginResult{}, fmt.Errorf("complete login only at Qoder")
	}
	return d.subscriptionLogin(ctx, RuntimeQoderSubscription, name, uid, action, ticket, "")
}

// Only forward the CLI's device flow. Never accept a redirect URI from a caller.
func validQoderURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 4096 || u.Scheme != "https" || u.Host != "qoder.com" || u.User != nil || u.EscapedPath() != "/device/selectAccounts" || u.Fragment != "" {
		return false
	}
	params, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(params) != 5 || params.Get("challenge_method") != "S256" {
		return false
	}
	for _, key := range []string{"challenge", "challenge_method", "nonce", "machine_id", "client_id"} {
		if len(params[key]) != 1 || params.Get(key) == "" {
			return false
		}
	}
	return true
}

var deviceCodePattern = regexp.MustCompile("^[A-Z0-9]{4}-[A-Z0-9]{4,5}$")

func (d *DockerBackend) subscriptionLogin(ctx context.Context, runtime, name, uid, action, ticket, code string) (LoginResult, error) {
	image, _ := d.subscriptionImage(runtime)
	var result LoginResult
	unavailable := fmt.Errorf("native authorization unavailable")
	if !ticketID.MatchString(ticket) || uid == "" || image == "" {
		return result, unavailable
	}
	switch action {
	case "start", "submit", "cancel", "status", "logout", "models":
	default:
		return result, unavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/containers/"+url.PathEscape(name)+"/json", nil)
	if err != nil {
		return result, unavailable
	}
	res, err := d.client.Do(req)
	if err != nil {
		return result, unavailable
	}
	defer res.Body.Close()
	var info struct {
		ID     string
		Config struct{ Image string }
		Mounts []struct{ Name, Destination string }
	}
	if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&info) != nil || info.ID == "" {
		return result, unavailable
	}
	if info.Config.Image != image && !d.trustedSubscriptionDigest(ctx, runtime, info.Config.Image) {
		return result, unavailable
	}
	trusted := false
	for _, m := range info.Mounts {
		if m.Destination == "/var/lib/"+runtime && m.Name == nativeVolume(runtime, uid) {
			trusted = true
		}
	}
	if !trusted {
		return result, unavailable
	}
	if action == "submit" || (BrowserSubscription(runtime) && action == "start") {
		if code == "" || len(code) > 4096 || strings.ContainsAny(code, "\r\n") {
			return result, unavailable
		}
	} else {
		code = ""
	}
	cmd := []string{"/opt/venv/bin/python", "-I", "/opt/at/account.py", action, ticket}
	if BrowserSubscription(runtime) {
		cmd[0] = "/opt/at/venv/bin/python"
	}
	out, _, status, err := d.execByID(ctx, info.ID, cmd, 55*time.Second, code)
	if err != nil || status != 0 || json.Unmarshal([]byte(out), &result) != nil {
		return LoginResult{}, unavailable
	}
	if BrowserSubscription(runtime) {
		switch action {
		case "start":
			u, e := url.Parse(result.URL)
			if e != nil || u.Scheme != "https" || u.Host != "auth.openai.com" || u.User != nil || u.Path != "/api/accounts/authorize" {
				return LoginResult{}, unavailable
			}
			return LoginResult{URL: result.URL}, nil
		case "models":
			return LoginResult{Models: result.Models}, nil
		case "status":
			if result.Reason == "pending" {
				return LoginResult{Reason: "pending"}, nil
			}
		}
		return LoginResult{Authenticated: result.Authenticated}, nil
	}
	if runtime == RuntimeQoderSubscription {
		switch action {
		case "start":
			if !validQoderURL(result.URL) {
				return LoginResult{}, unavailable
			}
			return LoginResult{URL: result.URL}, nil
		case "models":
			return LoginResult{Models: result.Models}, nil
		case "status":
			if result.Reason == "pending" {
				return LoginResult{Reason: "pending"}, nil
			}
		}
		return LoginResult{Authenticated: result.Authenticated}, nil
	}
	if runtime == RuntimeChatGPT {
		return codexLoginResult(action, result)
	}
	result.DeviceCode = ""
	if action == "submit" && result.Reason == "verification_required" && !result.Authenticated {
		if !validGoogleLoginURL(result.URL, "/v3/signin/") {
			result.URL = ""
		}
		return result, nil
	}
	if action != "start" {
		result.URL = ""
	}
	if result.Reason != "region_unavailable" {
		result.Reason = ""
	}
	if action == "start" && !validGoogleLoginURL(result.URL, "/o/oauth2/") {
		return LoginResult{}, unavailable
	}
	return result, nil
}

// Check the same path the browser will navigate to, before exposing the link.
func validGoogleLoginURL(raw, prefix string) bool {
	if len(raw) > 8192 || strings.ContainsAny(raw, "\\\r\n\t") {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.User == nil && u.Host == "accounts.google.com" &&
		u.EscapedPath() == u.Path && strings.HasPrefix(u.Path, prefix) && path.Clean(u.Path) == strings.TrimSuffix(u.Path, "/")
}

// projectLoginProxy reads operator settings after removing all caller overrides.
// Never set ambient proxy variables on the member or its tools.
func projectLoginProxy(req *CreateRequest, prefix string) error {
	enabled := false
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
		value := strings.TrimSpace(os.Getenv(prefix + key))
		if value == "" {
			continue
		}
		u, err := url.Parse(value)
		if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
			(u.Path != "" && u.Path != "/") || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5") {
			return fmt.Errorf("invalid %s%s: expected a proxy URL without credentials", prefix, key)
		}
		if req.Env == nil {
			req.Env = make(map[string]string)
		}
		req.Env["AT_LOGIN_"+key] = value
		enabled = true
	}
	if !enabled {
		return nil
	}
	bypass := []string{"localhost", "127.0.0.1", "::1"}
	for _, key := range []string{"AGENTTEAMS_MATRIX_URL", "AGENTTEAMS_CONTROLLER_URL", "AGENTTEAMS_FS_ENDPOINT", "AGENTTEAMS_AI_GATEWAY_URL"} {
		if u, err := url.Parse(req.Env[key]); err == nil && u.Hostname() != "" {
			bypass = append(bypass, u.Hostname())
		}
	}
	if extra := strings.TrimSpace(os.Getenv(prefix + "NO_PROXY")); extra != "" {
		bypass = append(bypass, extra)
	}
	req.Env["AT_LOGIN_NO_PROXY"] = strings.Join(bypass, ",")
	return nil
}

// Project only fields belonging to the requested operation, never CLI auth data.
func codexLoginResult(action string, result LoginResult) (LoginResult, error) {
	switch action {
	case "models":
		return LoginResult{Models: result.Models}, nil
	case "start":
		if result.URL != "https://auth.openai.com/codex/device" || !deviceCodePattern.MatchString(result.DeviceCode) {
			return LoginResult{}, errAccountUnavailable
		}
		return LoginResult{URL: result.URL, DeviceCode: result.DeviceCode}, nil
	case "status":
		if result.Reason == "pending" {
			return LoginResult{Reason: "pending"}, nil
		}
	}
	return LoginResult{Authenticated: result.Authenticated}, nil
}
