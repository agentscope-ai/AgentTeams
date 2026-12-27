package matrix

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// RenderAppServiceRegistration builds an AppServiceRegistration from the
// current Matrix config.
//
// Security model — user namespace:
//
//	By default the registration claims the exclusive "@.*:<domain>" user
//	namespace, which means the as_token can impersonate EVERY local user on
//	the homeserver. This is only safe when the homeserver is exclusively
//	AgentTeams-managed — i.e. AgentTeams provisions the homeserver and every local
//	user on it. Helm's existing Tuwunel mode uses registration-token and password
//	authentication and requires AppService mode to be disabled.
//
//	DO NOT enable AppService mode against a shared or pre-existing
//	homeserver that also hosts non-AgentTeams users. Doing so would let the
//	as_token impersonate those users. Instead set
//	AGENTTEAMS_MATRIX_APPSERVICE_USER_NAMESPACE_REGEX to a restrictive regex
//	(e.g. "@agentteams-.*:<domain>") that covers only AgentTeams-managed localparts,
//	and ensure AgentTeams-managed users are created under that prefix.
func RenderAppServiceRegistration(cfg Config) AppServiceRegistration {
	domain := cfg.Domain
	userRegex := cfg.AppServiceUserNamespaceRegex
	if userRegex == "" {
		userRegex = fmt.Sprintf("@.*:%s", domain)
	}
	var pushURL *string
	if cfg.AppServicePushURL != "" {
		pushURL = &cfg.AppServicePushURL
	}
	return AppServiceRegistration{
		ID:              cfg.AppServiceID,
		URL:             pushURL,
		ASToken:         cfg.AppServiceToken,
		HSToken:         cfg.AppServiceHSToken,
		SenderLocalpart: cfg.AppServiceSenderLocalpart,
		RateLimited:     false,
		Namespaces: AppServiceNamespaces{
			Users: []AppServiceNamespace{
				{Exclusive: true, Regex: userRegex},
			},
			Aliases: []AppServiceNamespace{
				{Exclusive: false, Regex: fmt.Sprintf("#agentteams-.*:%s", domain)},
			},
			Rooms: []AppServiceNamespace{},
		},
	}
}

// AppService registration state.
//
// Tuwunel stores the registration (including the push URL) in its own database;
// the controller cannot read it back through the Matrix client API. The push URL
// is derived from AGENTTEAMS_CONTROLLER_URL, which changes when the embedded
// container is recreated with a different address. A smoke test only proves the
// as_token works: an old registration with a stale URL still passes it, and
// message wakeup silently breaks (homeserver pushes to a dead host).
//
// To keep the registration in sync, the last successfully registered push URL
// is recorded in a small marker file. The marker lives on the container's
// ephemeral filesystem by default, so a recreated container (the usual way the
// URL changes) starts without it and re-registers with the current URL. A plain
// process restart inside the same container keeps the marker and stays on the
// fast path. The path can be overridden for tests or unusual layouts.
const (
	defaultAppServiceStatePath = "/var/run/agentteams/appservice-registration-url"
	appServiceStatePathEnv     = "AGENTTEAMS_MATRIX_APPSERVICE_STATE_FILE"
)

func appServiceStatePath() string {
	if p := strings.TrimSpace(os.Getenv(appServiceStatePathEnv)); p != "" {
		return p
	}
	return defaultAppServiceStatePath
}

func appServicePushURLOf(reg AppServiceRegistration) string {
	if reg.URL == nil {
		return ""
	}
	return strings.TrimSpace(*reg.URL)
}

// appServiceRegistrationCurrent reports whether the marker records the same
// push URL as reg. A missing or unreadable marker is reported as not current so
// the caller re-registers (safe: re-registering only replaces the registration
// with the current token and URL).
func (c *TuwunelClient) appServiceRegistrationCurrent(reg AppServiceRegistration) bool {
	data, err := os.ReadFile(appServiceStatePath())
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(data)) == appServicePushURLOf(reg)
}

// recordAppServiceRegistration persists the push URL that was just registered.
// Best effort: if the marker cannot be written the next start re-registers,
// which is harmless.
func (c *TuwunelClient) recordAppServiceRegistration(reg AppServiceRegistration) {
	path := appServiceStatePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(path, []byte(appServicePushURLOf(reg)+"\n"), 0o600)
}

// RegisterAppService sends the AppService registration YAML to the Tuwunel
// admin bot via the #admins room. It first attempts a smoke test and checks the
// push-URL marker; when the token works AND the marker matches the current push
// URL, registration is skipped (idempotent across restarts within a container).
// When the smoke test fails (e.g., token was rotated) or the marker is missing
// or records a different URL (e.g., the container was recreated and its
// reachable address changed), it unregisters the old registration first to
// ensure clean state regardless of Tuwunel's overwrite semantics for same-ID
// registrations.
func (c *TuwunelClient) RegisterAppService(ctx context.Context, reg AppServiceRegistration) error {
	// Fast path: current token works and the registered push URL is current.
	if err := c.AppServiceSmokeTest(ctx); err == nil && c.appServiceRegistrationCurrent(reg) {
		return nil
	}

	// Slow path: token changed, first registration, or stale push URL.
	// Unregister first to ensure clean state regardless of whether Tuwunel
	// overwrites or rejects same-ID registrations with different tokens.
	// Best-effort: ignore errors (registration may not exist yet).
	_ = c.UnregisterAppService(ctx, reg.ID)

	yamlBytes, err := yaml.Marshal(reg)
	if err != nil {
		return fmt.Errorf("marshal appservice registration: %w", err)
	}

	command := fmt.Sprintf("!admin appservices register\n```yaml\n%s```", string(yamlBytes))

	if err := c.AdminCommand(ctx, command); err != nil {
		return fmt.Errorf("send appservice registration command: %w", err)
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Second):
	}

	c.recordAppServiceRegistration(reg)
	return nil
}

// UnregisterAppService removes the AppService registration from the homeserver.
// Uses the admin bot command; works regardless of the current as_token validity
// because admin commands authenticate via admin user login, not as_token.
func (c *TuwunelClient) UnregisterAppService(ctx context.Context, id string) error {
	cmd := fmt.Sprintf("!admin appservices unregister %s", id)
	return c.AdminCommand(ctx, cmd)
}

// AppServiceSmokeTest verifies that the AppService registration is active by
// attempting an AS login as the sender_localpart user. Retries up to 5 times
// with 2-second intervals to account for async admin command processing.
func (c *TuwunelClient) AppServiceSmokeTest(ctx context.Context) error {
	sender := c.config.AppServiceSenderLocalpart
	if sender == "" {
		return fmt.Errorf("appservice smoke test: sender_localpart not configured")
	}

	const maxAttempts = 5
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		token, err := c.LoginAppServiceUser(ctx, sender)
		if err == nil && token != "" {
			return nil
		}
		lastErr = err

		if attempt < maxAttempts {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
			}
		}
	}
	return fmt.Errorf("appservice smoke test failed after %d attempts: %w", maxAttempts, lastErr)
}
