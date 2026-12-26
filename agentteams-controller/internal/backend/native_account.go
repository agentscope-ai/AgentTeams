package backend

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
)

// A native account belongs to the resource instance, never its reusable name.
// Container replacement preserves the volume. A newly created member gets a
// different volume, even if a previous account has not been cleaned up yet.
func (d *DockerBackend) prepareNativeAccount(ctx context.Context, req *CreateRequest) error {
	if req.Owner == nil || req.Owner.GetUID() == "" {
		return fmt.Errorf("native account requires a persistent member UID")
	}
	if d.config.AntigravityImage == "" || (req.Image != "" && req.Image != d.config.AntigravityImage) {
		return fmt.Errorf("native account requires the operator-configured AGENTTEAMS_ANTIGRAVITY_IMAGE")
	}
	req.Image = d.config.AntigravityImage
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
	for _, mount := range req.Volumes {
		target := path.Clean(mount.ContainerPath)
		if target == "/" || target == "/var" || target == "/var/lib" || target == "/var/lib/antigravity" ||
			strings.HasPrefix(target, "/var/lib/antigravity/") {
			return fmt.Errorf("native account volume cannot be overridden")
		}
	}
	name := nativeVolume(req.Runtime, string(req.Owner.GetUID()))

	if err := d.ensureWorkerVolume(ctx, name); err != nil {
		return fmt.Errorf("native account storage unavailable: %w", err)
	}
	req.Volumes = append(req.Volumes, VolumeMount{HostPath: name, ContainerPath: "/var/lib/antigravity"})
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
	Models        []NativeModelOption `json:"models,omitempty"`
	Reason        string              `json:"reason,omitempty"`
	URL           string              `json:"url,omitempty"`
	Authenticated bool                `json:"authenticated"`
}

var ticketID = regexp.MustCompile("^[0-9a-f]{32}$")

// NativeLogin pins inspection, private stdin delivery and exec to the same
// Docker ID. A replacement cannot receive a code meant for another member.
func (d *DockerBackend) NativeLogin(ctx context.Context, name, uid, action, ticket, code string) (LoginResult, error) {
	var result LoginResult
	unavailable := fmt.Errorf("native authorization unavailable")
	if !ticketID.MatchString(ticket) || uid == "" || d.config.AntigravityImage == "" {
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
	if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&info) != nil || info.ID == "" || info.Config.Image != d.config.AntigravityImage {
		return result, unavailable
	}
	trusted := false
	for _, m := range info.Mounts {
		if m.Destination == "/var/lib/antigravity" && m.Name == nativeVolume(RuntimeAntigravity, uid) {
			trusted = true
		}
	}
	if !trusted {
		return result, unavailable
	}
	if action == "submit" {
		if code == "" || len(code) > 4096 || strings.ContainsAny(code, "\r\n") {
			return result, unavailable
		}
	} else {
		code = ""
	}
	cmd := []string{"/opt/venv/bin/python", "-I", "/opt/at/account.py", action, ticket}
	out, _, status, err := d.execByID(ctx, info.ID, cmd, 55*time.Second, code)
	if err != nil || status != 0 || json.Unmarshal([]byte(out), &result) != nil {
		return LoginResult{}, unavailable
	}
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
