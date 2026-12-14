package matrix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/credentials"
	agentteamsmetrics "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/metrics"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// ErrAppServiceNotReady signals that the homeserver rejected an AppService
// call because it does not yet recognize the controller's as_token
// (M_UNKNOWN_TOKEN). This is a transient startup race: the controller's
// AppService registration has not been registered/verified with the
// homeserver yet. Callers should treat it as retryable and requeue quietly
// instead of logging it as a hard error.
var ErrAppServiceNotReady = errors.New("matrix appservice token not active yet")

// APIError is a non-2xx Matrix response whose body carried a decoded
// errcode (e.g. M_FORBIDDEN for an authorization rejection). Callers that
// need to react to a specific rejection (retry with a different actor,
// fall back to a self-operation, ...) should test with errors.As /
// IsForbidden instead of pattern-matching on error text.
type APIError struct {
	StatusCode int
	ErrCode    string
	Message    string
}

func (e *APIError) Error() string {
	if e.ErrCode != "" {
		return fmt.Sprintf("HTTP %d %s: %s", e.StatusCode, e.ErrCode, e.Message)
	}
	return fmt.Sprintf("HTTP %d", e.StatusCode)
}

// IsForbidden reports whether err is (or wraps) a Matrix M_FORBIDDEN
// response — the homeserver's authorization rejection (insufficient power
// level, sender not a member of the room, equal-power kick/demotion, ...).
func IsForbidden(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.StatusCode == http.StatusForbidden && ae.ErrCode == "M_FORBIDDEN"
}

// apiErrorFromBody builds an *APIError from a non-2xx status line and the
// response body ({"errcode": "...", "error": "..."} when decodable).
func apiErrorFromBody(statusCode int, respBody []byte) *APIError {
	ae := &APIError{StatusCode: statusCode}
	var decoded struct {
		ErrCode string `json:"errcode"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(respBody, &decoded); err == nil {
		ae.ErrCode = decoded.ErrCode
		ae.Message = decoded.Error
	}
	return ae
}

// Client abstracts Matrix homeserver operations.
// Implementations: TuwunelClient (current), future SynapseClient.
type Client interface {
	// EnsureUser registers a user or logs in if the account already exists.
	// Returns credentials regardless of whether the user was newly created.
	EnsureUser(ctx context.Context, req EnsureUserRequest) (*UserCredentials, error)

	// CreateRoom creates a new Matrix room with the given configuration.
	// When req.RoomAliasName is non-empty the call is idempotent: if a room
	// with that alias already exists on the homeserver, the existing RoomID
	// is resolved and returned with Created=false. Callers SHOULD always
	// populate RoomAliasName for controller-managed rooms to avoid duplicate
	// creation caused by K8s informer cache lag or concurrent reconciles.
	CreateRoom(ctx context.Context, req CreateRoomRequest) (*RoomInfo, error)

	// ResolveRoomAlias looks up the RoomID a Matrix alias currently points
	// to. Returns (roomID, true, nil) on hit, ("", false, nil) when the
	// alias does not exist (M_NOT_FOUND), and ("", false, err) on any
	// other error. The alias argument MUST be the full form
	// "#localpart:server".
	ResolveRoomAlias(ctx context.Context, alias string) (string, bool, error)

	// DeleteRoomAlias removes a Matrix alias so a future CreateRoom with the
	// same localpart starts fresh. Idempotent: a missing alias returns nil.
	// The alias argument MUST be the full form "#localpart:server".
	DeleteRoomAlias(ctx context.Context, alias string) error

	// SetRoomName updates the human-readable Matrix room name. When userToken
	// is empty, it falls back to the homeserver-admin identity.
	SetRoomName(ctx context.Context, roomID, name, userToken string) error

	// SetRoomState writes a Matrix room state event. When userToken is empty,
	// it falls back to the homeserver-admin identity.
	SetRoomState(ctx context.Context, roomID, eventType, stateKey string, content map[string]interface{}, userToken string) error

	// GetRoomState reads the content of a single state event from a room
	// (the event's `content` object, not the full event envelope). The
	// read uses userToken when non-empty, otherwise the homeserver-admin
	// identity — state reads are membership-scoped, so rooms the admin is
	// not in (e.g. TeamAdmin-owned rooms) must be read with a token of a
	// member. A room that has never had the event set (e.g. legacy rooms
	// with no m.room.power_levels) yields (nil, nil) rather than an error;
	// any other failure (including M_FORBIDDEN) is returned.
	GetRoomState(ctx context.Context, roomID, eventType, stateKey, userToken string) (map[string]interface{}, error)

	// GetAccountData reads one of the user's account-data events (e.g.
	// m.direct). Returns (nil, nil) when the event has never been set
	// (M_NOT_FOUND); any other failure is returned as an error. The
	// read uses userToken when non-empty, otherwise the
	// homeserver-admin identity.
	GetAccountData(ctx context.Context, userID, eventType, userToken string) (map[string]interface{}, error)

	// SetAccountData writes one of the user's account-data events,
	// fully replacing its content object. Uses userToken when
	// non-empty, otherwise the homeserver-admin identity.
	SetAccountData(ctx context.Context, userID, eventType string, content map[string]interface{}, userToken string) error

	// JoinRoom makes the user identified by token join the given room.
	JoinRoom(ctx context.Context, roomID, userToken string) error

	// LeaveRoom makes the user identified by token leave the given room.
	LeaveRoom(ctx context.Context, roomID, userToken string) error

	// SendMessage sends a plain-text message to a room.
	SendMessage(ctx context.Context, roomID, token, body string) error

	// SendMessageAsAdmin sends a plain-text message to a room using the
	// homeserver-admin user identity. Used by the controller to inject
	// system-level prompts (e.g. the first-boot Manager onboarding
	// welcome) into rooms where it does not own the recipient's token.
	// Mirrors the AdminCommand pattern: ensures the admin token is
	// cached, then delegates to SendMessage.
	SendMessageAsAdmin(ctx context.Context, roomID, body string) error

	// Login obtains an access token for an existing user.
	Login(ctx context.Context, username, password string) (string, error)

	// SetDisplayName updates a user's profile displayname.
	SetDisplayName(ctx context.Context, userID, accessToken, displayName string) error

	// AdminCommand sends a `!admin ...` text message to the tuwunel admin
	// bot room (#admins:<domain>). Fire-and-forget: delivery of the
	// message is confirmed but execution of the admin action is not.
	AdminCommand(ctx context.Context, command string) error

	// ListJoinedRooms returns the list of room IDs the user identified
	// by userToken is currently joined to.
	ListJoinedRooms(ctx context.Context, userToken string) ([]string, error)

	// ListRoomMembers returns users currently in the room whose membership
	// is "join" or "invite". leave/ban/knock entries are filtered out.
	// Uses an admin access token internally.
	ListRoomMembers(ctx context.Context, roomID string) ([]RoomMember, error)

	// ListRoomMembersWithToken is the same operation using the supplied
	// access token. The token's user must be allowed to read room state.
	ListRoomMembersWithToken(ctx context.Context, roomID, userToken string) ([]RoomMember, error)

	// InviteToRoom invites userID to roomID using an admin access token.
	// Idempotent: returns nil if the user is already joined/invited.
	InviteToRoom(ctx context.Context, roomID, userID string) error

	// InviteToRoomWithToken invites userID to roomID using the supplied token.
	// The token's user must already be joined in the room.
	InviteToRoomWithToken(ctx context.Context, roomID, userID, inviterToken string) error

	// KickFromRoom removes userID from roomID using an admin access token.
	// Idempotent: returns nil if the user is not currently in the room.
	KickFromRoom(ctx context.Context, roomID, userID, reason string) error

	// KickFromRoomWithToken removes userID from roomID using the supplied token.
	// The token's user must be joined and have enough power in the room.
	KickFromRoomWithToken(ctx context.Context, roomID, userID, reason, kickerToken string) error

	// SyncMessages returns Matrix room message events visible to the admin user.
	SyncMessages(ctx context.Context, since string, timeout time.Duration) (*SyncMessagesResult, error)

	// UserID builds a full Matrix user ID from a localpart.
	UserID(localpart string) string
	// SendNotification sends a message to roomID under the admin identity
	// with explicit Matrix mentions (m.mentions.user_ids). Used for
	// runtime-config change alerts (loop edits → @leader + changer).
	SendNotification(ctx context.Context, roomID, body string, mentionUserIDs []string) error

	// EnsureAppServiceUser registers a user via the Application Service API.
	// Uses as_token authentication instead of registration_token.
	// Returns credentials with empty Password. If the user already exists,
	// falls back to LoginAppServiceUser.
	EnsureAppServiceUser(ctx context.Context, username string) (*UserCredentials, error)

	// LoginAppServiceUser obtains an access token for a user via the
	// Application Service login flow (m.login.application_service).
	// The as_token is used as Bearer authentication; no password needed.
	LoginAppServiceUser(ctx context.Context, username string) (string, error)

	// SetPasswordAsAdmin sets a user's password via the Tuwunel admin bot.
	// Used to set initial passwords for Human users in AppService mode so
	// they can still log in via Element.
	SetPasswordAsAdmin(ctx context.Context, userID, password string) error

	// InvalidateUserToken discards any cached login token for the user so
	// the next Login issues a fresh one. Implementations that cache /login
	// tokens must call it (or be called after) operations that can
	// invalidate access tokens: password reset, account deactivation.
	InvalidateUserToken(userID string)

	// RegisterAppService registers an Application Service with the homeserver
	// via the admin bot command. Includes smoke-test-first idempotency and
	// unregister-before-register fallback for safe token rotation.
	RegisterAppService(ctx context.Context, reg AppServiceRegistration) error

	// UnregisterAppService removes an Application Service registration by ID.
	// Uses admin bot command; does not require a valid as_token.
	UnregisterAppService(ctx context.Context, id string) error

	// AppServiceSmokeTest verifies that a previously registered AppService
	// is active by attempting an AS login as the sender_localpart user.
	AppServiceSmokeTest(ctx context.Context) error

	// VerifyAccessToken checks whether a user access token is still valid
	// by calling GET /_matrix/client/v3/account/whoami. Returns nil if valid.
	VerifyAccessToken(ctx context.Context, accessToken string) error

	// Whoami validates a user access token via GET /_matrix/client/v3/account/whoami
	// and returns the owning user id (e.g. "@alice:matrix.local"). This is
	// used by Matrix-token authentication (L2 human identities) to map a token
	// back to the Matrix account.
	Whoami(ctx context.Context, accessToken string) (string, error)
}

type MessageEvent struct {
	RoomID   string
	EventID  string
	Sender   string
	Mentions []string
}

type RoomEvent struct {
	RoomID  string `json:"room_id"`
	EventID string `json:"event_id"`
	Sender  string `json:"sender"`
	Type    string `json:"type"`
	Content struct {
		MessageType string          `json:"msgtype"`
		Relation    json.RawMessage `json:"m.relates_to"`
	} `json:"content"`
}

type SyncMessagesResult struct {
	NextBatch string
	Events    []MessageEvent
}

// loginTokenEntry is one cached /login access token.
type loginTokenEntry struct {
	token     string
	expiresAt time.Time
}

// TuwunelClient implements Client for Tuwunel (conduwuit) homeservers.
type TuwunelClient struct {
	config      Config
	http        *http.Client
	adminToken  atomic.Value // cached admin access token (string)
	adminRoomID atomic.Value // cached admin room ID (string), resolved from #admins:<domain>

	// userLoginCache caches /login access tokens per full Matrix user ID,
	// so repeated actor resolutions (the TeamAdmin token on every human
	// room grant and every team reconcile, the human's own token on
	// every join) do not issue a Matrix Login on every cycle. The admin
	// token is cached separately (adminToken).
	userLoginCache map[string]loginTokenEntry
	userLoginMu    sync.Mutex
	// loginTokenTTL bounds how long a cached login token is trusted.
	// In-band invalidators (password reset, deactivation) call
	// InvalidateUserToken; out-of-band invalidation (server-side revoke,
	// logout-everywhere) self-heals on TTL expiry. Exposed as a field
	// (not a const) so tests can collapse it.
	loginTokenTTL time.Duration

	// orphanRetryBaseDelay is the base backoff between Login retries
	// after issuing an admin reset-password command. Exposed as a field
	// (not a const) so tests can collapse the delay.
	orphanRetryBaseDelay time.Duration
}

// DefaultHTTPTimeout bounds each Matrix homeserver request when
// NewTuwunelClient is built with a nil *http.Client. Without an explicit
// deadline the fallback http.DefaultClient (Timeout=0) lets a homeserver
// that accepts connections but never answers pin the request forever;
// every homeserver call in this package flows through doJSON — the auth
// path (Whoami on every cache miss) and all room/message/invite/sync
// operations included — so an unbounded client is a standing DoS surface.
// 30 s matches the in-cluster upstream-client convention used by the
// credprovider sidecar client.
const DefaultHTTPTimeout = 30 * time.Second

// NewTuwunelClient creates a Matrix client for a Tuwunel homeserver.
// When httpClient is nil, a client with DefaultHTTPTimeout is used.
func NewTuwunelClient(cfg Config, httpClient *http.Client) *TuwunelClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: DefaultHTTPTimeout}
	}
	return &TuwunelClient{
		config:               cfg,
		http:                 httpClient,
		loginTokenTTL:        30 * time.Minute,
		orphanRetryBaseDelay: 500 * time.Millisecond,
	}
}

// cachedLoginToken returns the cached /login token for userID if it has
// not expired.
func (c *TuwunelClient) cachedLoginToken(userID string) (string, bool) {
	c.userLoginMu.Lock()
	defer c.userLoginMu.Unlock()
	e, ok := c.userLoginCache[userID]
	if !ok || time.Now().After(e.expiresAt) {
		return "", false
	}
	return e.token, true
}

func (c *TuwunelClient) storeLoginToken(userID, token string) {
	c.userLoginMu.Lock()
	defer c.userLoginMu.Unlock()
	if c.userLoginCache == nil {
		c.userLoginCache = make(map[string]loginTokenEntry)
	}
	c.userLoginCache[userID] = loginTokenEntry{token: token, expiresAt: time.Now().Add(c.loginTokenTTL)}
}

// InvalidateUserToken discards any cached /login token for the user so the
// next Login issues a fresh one. Call it after any operation that can
// invalidate access tokens (password reset, account deactivation).
func (c *TuwunelClient) InvalidateUserToken(userID string) {
	c.userLoginMu.Lock()
	defer c.userLoginMu.Unlock()
	delete(c.userLoginCache, userID)
}

func (c *TuwunelClient) UserID(localpart string) string {
	return fmt.Sprintf("@%s:%s", localpart, c.config.Domain)
}

// ControllerAdminToken is used only after Controller lifecycle authorization.
func (c *TuwunelClient) ControllerAdminToken(ctx context.Context) (string, error) {
	return c.ensureAdminToken(ctx)
}

// ensureAdminToken obtains and caches an admin access token via Login.
func (c *TuwunelClient) ensureAdminToken(ctx context.Context) (string, error) {
	if t, ok := c.adminToken.Load().(string); ok && t != "" {
		return t, nil
	}
	password, err := c.config.CurrentAdminPassword(ctx)
	if err != nil {
		return "", err
	}
	token, err := c.Login(ctx, c.config.AdminUser, password)
	if err != nil {
		return "", fmt.Errorf("admin login: %w", err)
	}
	c.adminToken.Store(token)
	return token, nil
}

func (c *TuwunelClient) EnsureUser(ctx context.Context, req EnsureUserRequest) (*UserCredentials, error) {
	password := req.Password
	if password == "" {
		var err error
		password, err = GeneratePassword(16)
		if err != nil {
			return nil, fmt.Errorf("generate password: %w", err)
		}
	}

	// Try registration first
	regBody := map[string]interface{}{
		"username": req.Username,
		"password": password,
		"auth": map[string]string{
			"type":  "m.login.registration_token",
			"token": c.config.RegistrationToken,
		},
	}
	var regResp struct {
		UserID      string `json:"user_id"`
		AccessToken string `json:"access_token"`
		ErrCode     string `json:"errcode"`
		Error       string `json:"error"`
	}

	statusCode, _, err := c.doJSON(ctx, http.MethodPost,
		"/_matrix/client/v3/register", "", regBody, &regResp)
	if err != nil {
		return nil, fmt.Errorf("register user %s: %w", req.Username, err)
	}

	if statusCode == http.StatusOK || statusCode == http.StatusCreated {
		return &UserCredentials{
			UserID:      regResp.UserID,
			AccessToken: regResp.AccessToken,
			Password:    password,
			Created:     true,
		}, nil
	}

	// Only fall back to login if the user already exists
	if regResp.ErrCode != "" && regResp.ErrCode != "M_USER_IN_USE" {
		return nil, fmt.Errorf("register user %s: %s (%s)", req.Username, regResp.ErrCode, regResp.Error)
	}

	// Registration failed with M_USER_IN_USE — try login. loginFresh: this
	// login doubles as an account-liveness check; a cached (possibly dead)
	// token must not short-circuit the orphan recovery below.
	token, err := c.loginFresh(ctx, req.Username, password)
	if err == nil {
		return &UserCredentials{
			UserID:      c.UserID(req.Username),
			AccessToken: token,
			Password:    password,
			Created:     false,
		}, nil
	}

	if req.PreventPasswordReset {
		return nil, fmt.Errorf("verify existing Matrix account %s: %w", req.Username, err)
	}

	// Orphan recovery: Matrix still has a userid_password entry for
	// this username (either deactivated by a prior delete flow, or the
	// password was rotated out-of-band), so login with our current
	// password fails. Since Tuwunel cannot hard-delete users, we
	// reactivate via the admin bot's reset-password command and retry
	// login.
	userID := c.UserID(req.Username)
	cmd := fmt.Sprintf("!admin users reset-password %s %s", userID, password)
	if adminErr := c.AdminCommand(ctx, cmd); adminErr != nil {
		return nil, fmt.Errorf("user %s exists but login failed (%v) and orphan recovery failed: %w",
			req.Username, err, adminErr)
	}
	// The password just changed: any cached token is suspect — force the
	// retry loop below to go to the homeserver.
	c.InvalidateUserToken(userID)

	const maxAttempts = 5
	baseDelay := c.orphanRetryBaseDelay
	if baseDelay <= 0 {
		baseDelay = 500 * time.Millisecond
	}
	var lastErr = err
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(baseDelay * time.Duration(attempt)):
		}
		token, lastErr = c.loginFresh(ctx, req.Username, password)
		if lastErr == nil {
			return &UserCredentials{
				UserID:      userID,
				AccessToken: token,
				Password:    password,
				Created:     false,
			}, nil
		}
	}
	return nil, fmt.Errorf("user %s exists, orphan recovery issued but login still failing: %w",
		req.Username, lastErr)
}

func (c *TuwunelClient) Login(ctx context.Context, username, password string) (string, error) {
	// Cache hit: the token was obtained by a previous successful login for
	// this user and is still within the TTL. No HTTP call is issued.
	userID := c.UserID(username)
	if token, ok := c.cachedLoginToken(userID); ok {
		return token, nil
	}
	return c.loginFresh(ctx, username, password)
}

// loginFresh always goes to the homeserver and stores the result in the
// cache. Callers whose login doubles as an account-liveness check (the
// EnsureUser orphan-recovery path) must use it directly: a cached token
// may be dead (account deactivated out-of-band) and must not short-
// circuit the recovery flow.
func (c *TuwunelClient) loginFresh(ctx context.Context, username, password string) (string, error) {
	token, err := c.requestPasswordLogin(ctx, username, password)
	if err == nil {
		c.storeLoginToken(c.UserID(username), token)
	}
	return token, err
}

func (c *TuwunelClient) requestPasswordLogin(ctx context.Context, username, password string) (string, error) {
	body := map[string]interface{}{
		"type": "m.login.password",
		"identifier": map[string]string{
			"type": "m.id.user",
			"user": username,
		},
		"password": password,
	}
	var resp struct {
		AccessToken string `json:"access_token"`
	}

	statusCode, respBody, err := c.doJSON(ctx, http.MethodPost,
		"/_matrix/client/v3/login", "", body, &resp)
	if err != nil {
		return "", fmt.Errorf("login %s: %w", username, err)
	}
	if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
		return "", fmt.Errorf("login %s: HTTP %d: %s: %w", username, statusCode, truncate(respBody, 500), credentials.ErrInvalidAdminPassword)
	}
	if statusCode != http.StatusOK {
		return "", fmt.Errorf("login %s: HTTP %d: %s", username, statusCode, truncate(respBody, 500))
	}
	if resp.AccessToken == "" {
		return "", fmt.Errorf("login %s: empty access token", username)
	}
	return resp.AccessToken, nil
}

func (c *TuwunelClient) VerifyAdminPassword(ctx context.Context, password string) error {
	token, err := c.requestPasswordLogin(ctx, c.config.AdminUser, password)
	if err == nil {
		c.logoutPasswordProbe(ctx, token)
	}
	return err
}

func (c *TuwunelClient) ChangeAdminPassword(ctx context.Context, old, next string) error {
	// UIAA checks the current password without opening another login session.
	token, err := c.ensureAdminToken(ctx)
	if err != nil {
		return err
	}
	status, _, err := c.doJSON(ctx, http.MethodPost,
		"/_matrix/client/v3/account/password", token, map[string]any{
			"auth": map[string]any{
				"type":       "m.login.password",
				"identifier": map[string]string{"type": "m.id.user", "user": c.config.AdminUser},
				"password":   old,
			},
			"new_password":   next,
			"logout_devices": false,
		}, nil)
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		c.InvalidateUserToken(c.UserID(c.config.AdminUser))
	}
	if err != nil || status != http.StatusOK {
		return fmt.Errorf("Matrix administrator password change failed (HTTP %d)", status)
	}
	return nil
}

func (c *TuwunelClient) logoutPasswordProbe(ctx context.Context, token string) {
	logoutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_, _, _ = c.doJSON(logoutCtx, http.MethodPost, "/_matrix/client/v3/logout", token, map[string]any{}, nil)
}

// EnsureAppServiceUser registers a user via the Matrix Application Service API.
// It uses the as_token as Bearer authentication instead of a registration token.
// If the user already exists (M_USER_IN_USE), it falls back to LoginAppServiceUser.
func (c *TuwunelClient) EnsureAppServiceUser(ctx context.Context, username string) (*UserCredentials, error) {
	regBody := map[string]interface{}{
		"type":     "m.login.application_service",
		"username": username,
	}
	var regResp struct {
		UserID      string `json:"user_id"`
		AccessToken string `json:"access_token"`
		ErrCode     string `json:"errcode"`
		Error       string `json:"error"`
	}

	logger := log.FromContext(ctx).WithValues("matrixUserID", c.UserID(username), "localpart", username)

	statusCode, _, err := c.doJSONWithASToken(ctx, http.MethodPost,
		"/_matrix/client/v3/register", regBody, &regResp)
	if err != nil {
		logger.Error(err, "AppService register request failed (transport)")
		return nil, fmt.Errorf("AS register user %s: %w", username, err)
	}

	if statusCode == http.StatusOK || statusCode == http.StatusCreated {
		logger.Info("AppService registered new Matrix account",
			"httpStatus", statusCode, "registeredUserID", regResp.UserID, "hasAccessToken", regResp.AccessToken != "")
		return &UserCredentials{
			UserID:      regResp.UserID,
			AccessToken: regResp.AccessToken,
			Password:    "",
			Created:     true,
		}, nil
	}

	// User already exists → fall back to AS login. loginAppServiceFresh:
	// this login doubles as an account-liveness check; a cached (possibly
	// dead) token must not short-circuit deactivation handling.
	if regResp.ErrCode == "M_USER_IN_USE" {
		logger.Info("Matrix account already exists; falling back to AppService login", "httpStatus", statusCode)
		token, loginErr := c.loginAppServiceFresh(ctx, username)
		if loginErr != nil {
			if errors.Is(loginErr, ErrAppServiceNotReady) {
				logger.Info("Matrix AppService token not active yet during login fallback; will retry")
				return nil, loginErr
			}
			logger.Error(loginErr, "AppService login failed for existing Matrix account")
			return nil, fmt.Errorf("AS user %s exists but AS login failed: %w", username, loginErr)
		}
		return &UserCredentials{
			UserID:      c.UserID(username),
			AccessToken: token,
			Password:    "",
			Created:     false,
		}, nil
	}

	// Startup race: homeserver does not recognize the as_token yet. This is
	// transient and self-heals once cluster init registers/verifies the
	// AppService, so report it as retryable instead of a hard error.
	if statusCode == http.StatusUnauthorized && regResp.ErrCode == "M_UNKNOWN_TOKEN" {
		logger.Info("Matrix AppService token not active yet; will retry once it is registered/verified",
			"httpStatus", statusCode)
		return nil, fmt.Errorf("AS register user %s: %w", username, ErrAppServiceNotReady)
	}

	logger.Error(nil, "AppService register rejected by homeserver",
		"httpStatus", statusCode, "errcode", regResp.ErrCode, "error", regResp.Error)
	return nil, fmt.Errorf("AS register user %s: %s (%s)", username, regResp.ErrCode, regResp.Error)
}

// LoginAppServiceUser obtains an access token for a user via the Application
// Service login flow. The as_token authenticates the request; no user password
// is needed.
func (c *TuwunelClient) LoginAppServiceUser(ctx context.Context, username string) (string, error) {
	// Cache hit: same TTL semantics as the password Login — no HTTP call.
	userID := c.UserID(username)
	if token, ok := c.cachedLoginToken(userID); ok {
		return token, nil
	}
	return c.loginAppServiceFresh(ctx, username)
}

// loginAppServiceFresh is the AppService variant of loginFresh (see its
// doc for why liveness-checking callers must bypass the cache).
func (c *TuwunelClient) loginAppServiceFresh(ctx context.Context, username string) (string, error) {
	userID := c.UserID(username)
	body := map[string]interface{}{
		"type": "m.login.application_service",
		"identifier": map[string]string{
			"type": "m.id.user",
			"user": username,
		},
	}
	var resp struct {
		AccessToken string `json:"access_token"`
		ErrCode     string `json:"errcode"`
		Error       string `json:"error"`
	}

	statusCode, respBody, err := c.doJSONWithASToken(ctx, http.MethodPost,
		"/_matrix/client/v3/login", body, &resp)
	if err != nil {
		return "", fmt.Errorf("AS login %s: %w", username, err)
	}
	if statusCode != http.StatusOK {
		if statusCode == http.StatusUnauthorized && resp.ErrCode == "M_UNKNOWN_TOKEN" {
			return "", fmt.Errorf("AS login %s: %w", username, ErrAppServiceNotReady)
		}
		return "", fmt.Errorf("AS login %s: HTTP %d %s %s: %s",
			username, statusCode, resp.ErrCode, resp.Error, truncate(respBody, 500))
	}
	if resp.AccessToken == "" {
		return "", fmt.Errorf("AS login %s: empty access token", username)
	}
	c.storeLoginToken(userID, resp.AccessToken)
	return resp.AccessToken, nil
}

// SetPasswordAsAdmin sets a user's password via the Tuwunel admin bot command.
// This is used in AppService mode to set initial passwords for Human users
// so they can still log in via Element with username/password.
func (c *TuwunelClient) SetPasswordAsAdmin(ctx context.Context, userID, password string) error {
	// Initial password assignment must not revoke the newly issued AS token.
	cmd := fmt.Sprintf("!admin users reset-password --no-logout-devices %s %s", userID, password)
	if err := c.AdminCommand(ctx, cmd); err != nil {
		return err
	}
	// Switching to password authentication must obtain a fresh login token.
	c.InvalidateUserToken(userID)
	return nil
}

// ResetUserPassword changes an existing password through the admin HTTP API.
func (c *TuwunelClient) ResetUserPassword(ctx context.Context, userID, password string) error {
	token, err := c.ensureAdminToken(ctx)
	if err != nil {
		return err
	}
	status, _, err := c.doJSON(ctx, http.MethodPost,
		"/_synapse/admin/v1/reset_password/"+url.PathEscape(userID), token,
		map[string]any{"new_password": password, "logout_devices": true}, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("Matrix password reset returned HTTP %d", status)
	}
	c.InvalidateUserToken(userID)
	return nil
}

// doJSONWithASToken performs an HTTP request authenticated with the AppService
// as_token instead of a user access token. Reuses the same JSON plumbing as
// doJSON but substitutes the Bearer token.
func (c *TuwunelClient) doJSONWithASToken(ctx context.Context, method, path string, reqBody interface{}, respOut interface{}) (int, []byte, error) {
	return c.doJSON(ctx, method, path, c.config.AppServiceToken, reqBody, respOut)
}

// VerifyAccessToken checks whether a user access token is still valid
// by calling GET /_matrix/client/v3/account/whoami.
// VerifyAccessToken checks whether a user access token is still valid
// by calling GET /_matrix/client/v3/account/whoami. Returns nil if valid.
func (c *TuwunelClient) VerifyAccessToken(ctx context.Context, accessToken string) error {
	_, err := c.Whoami(ctx, accessToken)
	return err
}

// Whoami validates a user access token and returns the owning user id.
func (c *TuwunelClient) Whoami(ctx context.Context, accessToken string) (string, error) {
	statusCode, respBody, err := c.doJSON(ctx, http.MethodGet,
		"/_matrix/client/v3/account/whoami", accessToken, nil, nil)
	if err != nil {
		return "", fmt.Errorf("whoami: %w", err)
	}
	if statusCode != http.StatusOK {
		return "", fmt.Errorf("whoami: HTTP %d: %s", statusCode, truncate(respBody, 200))
	}
	var resp struct {
		UserID string `json:"user_id"`
	}
	if err := json.Unmarshal(respBody, &resp); err != nil {
		return "", fmt.Errorf("whoami: decode response: %w", err)
	}
	if resp.UserID == "" {
		return "", fmt.Errorf("whoami: empty user_id in response")
	}
	return resp.UserID, nil
}
func (c *TuwunelClient) SetDisplayName(ctx context.Context, userID, accessToken, displayName string) error {
	path := fmt.Sprintf("/_matrix/client/v3/profile/%s/displayname", url.PathEscape(userID))
	body := map[string]string{"displayname": displayName}
	statusCode, respBody, err := c.doJSON(ctx, http.MethodPut, path, accessToken, body, nil)
	if err != nil {
		return fmt.Errorf("set displayName for %s: %w", userID, err)
	}
	if statusCode != http.StatusOK {
		return fmt.Errorf("set displayName for %s: HTTP %d: %s", userID, statusCode, truncate(respBody, 500))
	}
	return nil
}

// Room version 12 grants creators implicit power and rejects explicit entries.
// Pin the advertised default so a configuration change cannot race the POST.
func (c *TuwunelClient) defaultRoomVersion(ctx context.Context, token string) (string, error) {
	var response struct {
		Capabilities struct {
			Versions struct {
				Default string `json:"default"`
			} `json:"m.room_versions"`
		} `json:"capabilities"`
	}
	status, _, err := c.doJSON(ctx, http.MethodGet, "/_matrix/client/v3/capabilities", token, nil, &response)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK || response.Capabilities.Versions.Default == "" {
		return "", fmt.Errorf("Matrix default room version unavailable (HTTP %d)", status)
	}
	return response.Capabilities.Versions.Default, nil
}

// HasImplicitPower checks the immutable create event, not today's server default.
// The content-only state endpoint omits the event sender in modern rooms.
func (c *TuwunelClient) HasImplicitPower(ctx context.Context, roomID, userID, token string) (bool, error) {
	if token == "" {
		var err error
		token, err = c.ensureAdminToken(ctx)
		if err != nil {
			return false, err
		}
	}
	var events []struct {
		Type     string          `json:"type"`
		Sender   string          `json:"sender"`
		StateKey string          `json:"state_key"`
		Content  json.RawMessage `json:"content"`
	}
	status, _, err := c.doJSON(ctx, http.MethodGet, "/_matrix/client/v3/rooms/"+encodeRoomID(roomID)+"/state", token, nil, &events)
	if err != nil {
		return false, err
	}
	if status != http.StatusOK {
		return false, fmt.Errorf("read room creator: HTTP %d", status)
	}
	for _, event := range events {
		if event.Type == "m.room.create" && event.StateKey == "" {
			var create struct {
				Version    string   `json:"room_version"`
				Additional []string `json:"additional_creators"`
			}
			if err := json.Unmarshal(event.Content, &create); err != nil {
				return false, err
			}
			return create.Version == "12" && (event.Sender == userID || slices.Contains(create.Additional, userID)), nil
		}
	}
	return false, errors.New("missing room creation event")
}

func (c *TuwunelClient) CreateRoom(ctx context.Context, req CreateRoomRequest) (*RoomInfo, error) {
	token := req.CreatorToken
	tokenSource := "explicit"
	if token == "" {
		tokenSource = "admin"
		var err error
		token, err = c.ensureAdminToken(ctx)
		if err != nil {
			return nil, fmt.Errorf("create room %q: %w", req.Name, err)
		}
	}

	initialInvites := append([]string{}, req.Invite...)
	body := map[string]interface{}{
		"name":      req.Name,
		"topic":     req.Topic,
		"invite":    initialInvites,
		"preset":    "trusted_private_chat",
		"is_direct": req.IsDirect,
	}

	if req.RoomAliasName != "" {
		body["room_alias_name"] = req.RoomAliasName
	}

	if !req.LockInvites && len(req.PowerLevels) > 0 {
		version, err := c.defaultRoomVersion(ctx, token)
		if err != nil {
			return nil, fmt.Errorf("create room %q: %w", req.Name, err)
		}
		body["room_version"] = version
		users := req.PowerLevels
		if version == "12" {
			// A trusted preset makes every invitee a v12 additional creator,
			// conflicting with explicit users and bypassing lower levels.
			body["preset"] = "private_chat"
			creator, err := c.Whoami(ctx, token)
			if err != nil {
				return nil, fmt.Errorf("identify room creator: %w", err)
			}
			users = maps.Clone(users)
			delete(users, creator)
			body["invite"] = slices.DeleteFunc(initialInvites, func(id string) bool { return id == creator })
		}
		body["power_level_content_override"] = map[string]any{"users": users}
	}

	var inviteSpectator bool
	if req.LockInvites {
		// Let the homeserver assign creator power. v12 rejects an explicit
		// creator entry, and trusted_private_chat would also elevate invitees.
		body["preset"] = "private_chat"
		levels := map[string]any{"invite": 100, "state_default": 100, "events": map[string]int{"room.meta": 100, "m.room.join_rules": 100, "m.room.history_visibility": 100, "m.room.power_levels": 100}}
		if req.ReadOnlyUser != "" {
			// A users override replaces the v10 creator's 100, while v12
			// forbids listing the creator. Defer only the spectator so other
			// initial invitations stay atomic with room.meta.
			inviteSpectator = slices.Contains(req.Invite, req.ReadOnlyUser)
			body["invite"] = slices.DeleteFunc(initialInvites, func(id string) bool {
				return id == req.ReadOnlyUser
			})
		}
		body["power_level_content_override"] = levels
	}
	initialState := append([]StateEvent(nil), req.InitialState...)
	if req.E2EE {
		initialState = append(initialState, StateEvent{
			Type:     "m.room.encryption",
			StateKey: "",
			Content: map[string]interface{}{
				"algorithm": "m.megolm.v1.aes-sha2",
			},
		})
	}
	if len(initialState) > 0 {
		body["initial_state"] = initialState
	}

	var resp struct {
		RoomID  string `json:"room_id"`
		ErrCode string `json:"errcode"`
		Error   string `json:"error"`
	}

	statusCode, respBody, err := c.doJSON(ctx, http.MethodPost,
		"/_matrix/client/v3/createRoom", token, body, &resp)
	if err != nil {
		return nil, fmt.Errorf("create room %q: %w", req.Name, err)
	}

	if statusCode == http.StatusOK || statusCode == http.StatusCreated {
		if resp.RoomID == "" {
			return nil, fmt.Errorf("create room %q: empty room_id in response", req.Name)
		}
		if req.LockInvites && req.ReadOnlyUser != "" {
			if err := EnsureRoomReadOnly(ctx, c, resp.RoomID, token, req.ReadOnlyUser); err != nil {
				return nil, fmt.Errorf("prepare read-only membership: %w", err)
			}
			if inviteSpectator {
				if err := c.InviteToRoomWithToken(ctx, resp.RoomID, req.ReadOnlyUser, token); err != nil {
					return nil, err
				}
			}
		}
		return &RoomInfo{RoomID: resp.RoomID, Created: true}, nil
	}

	// Alias already claimed by a prior reconcile: resolve it and treat as
	// idempotent success. This is the sole path that turns informer-cache
	// lag / concurrent reconciles into a no-op instead of a duplicate room.
	if req.RoomAliasName != "" && resp.ErrCode == "M_ROOM_IN_USE" {
		alias := roomAliasFullFor(c.config.Domain, req.RoomAliasName)
		existingID, found, resolveErr := c.ResolveRoomAlias(ctx, alias)
		if resolveErr != nil {
			return nil, fmt.Errorf("create room %q: alias %s in use, resolve failed: %w",
				req.Name, alias, resolveErr)
		}
		if !found {
			return nil, fmt.Errorf("create room %q: alias %s reported in use but resolve returned not found",
				req.Name, alias)
		}
		// Never mutate a room based on its alias alone. The task handler
		// verifies ownership before retrying power repair and invitations.
		return &RoomInfo{RoomID: existingID, Created: false}, nil
	}

	if statusCode == http.StatusForbidden || resp.ErrCode == "M_FORBIDDEN" {
		c.logCreateRoomFailureDiagnostics(ctx, req, token, tokenSource, statusCode, resp.ErrCode, resp.Error, respBody)
	}

	return nil, fmt.Errorf("create room %q: HTTP %d %s %s: %s",
		req.Name, statusCode, resp.ErrCode, resp.Error, truncate(respBody, 500))
}

// EnsureRoomReadOnly merges the spectator restriction into server-issued
// power levels before an invitation, including on verified room reuse.
func EnsureRoomReadOnly(ctx context.Context, mx Client, room, token, userID string) error {
	if userID == "" {
		return nil
	}
	const event = "m.room.power_levels"
	levels, err := mx.GetRoomState(ctx, room, event, "", token)
	if err != nil {
		return err
	}
	if levels == nil {
		return errors.New("task room power levels unavailable")
	}
	users, ok := levels["users"].(map[string]any)
	if !ok {
		if _, exists := levels["users"]; exists {
			return errors.New("invalid task room user power levels")
		}
		users = map[string]any{}
		levels["users"] = users
	}
	// Matrix JSON numbers decode as float64. Refuse an unexpected policy
	// that would allow ordinary messages even at power -1.
	events, ok := levels["events"].(map[string]any)
	if _, exists := levels["events"]; exists && !ok {
		return errors.New("invalid task room event power levels")
	}
	required, exists := events["m.room.message"]
	if !exists {
		required, exists = levels["events_default"]
	}
	if exists {
		if n, ok := required.(float64); !ok || n < 0 {
			return errors.New("unsafe task room message power level")
		}
	}
	if n, ok := users[userID].(float64); ok && n <= -1 {
		return nil
	}
	users[userID] = -1
	return mx.SetRoomState(ctx, room, event, "", levels, token)
}

func (c *TuwunelClient) logCreateRoomFailureDiagnostics(ctx context.Context, req CreateRoomRequest, token, tokenSource string, statusCode int, errCode, errText string, respBody []byte) {
	senderUserID := ""
	senderPowerLevel := 0
	senderPowerLevelFound := false
	whoamiErr := ""
	if token != "" {
		if userID, err := c.accessTokenUserID(ctx, token); err != nil {
			whoamiErr = err.Error()
		} else {
			senderUserID = userID
			senderPowerLevel, senderPowerLevelFound = req.PowerLevels[userID]
		}
	}

	expectedAdminUserID := c.UserID(c.config.AdminUser)
	expectedAdminPowerLevel, expectedAdminPowerLevelFound := req.PowerLevels[expectedAdminUserID]

	log.FromContext(ctx).Info("Matrix createRoom rejected",
		"roomName", req.Name,
		"roomAliasName", req.RoomAliasName,
		"httpStatus", statusCode,
		"errcode", errCode,
		"error", errText,
		"response", truncate(respBody, 500),
		"tokenSource", tokenSource,
		"senderUserID", senderUserID,
		"senderWhoamiError", whoamiErr,
		"senderPowerLevel", senderPowerLevel,
		"senderPowerLevelFound", senderPowerLevelFound,
		"expectedAdminUserID", expectedAdminUserID,
		"expectedAdminPowerLevel", expectedAdminPowerLevel,
		"expectedAdminPowerLevelFound", expectedAdminPowerLevelFound,
		"powerLevels", req.PowerLevels,
		"invite", req.Invite)
}

func (c *TuwunelClient) accessTokenUserID(ctx context.Context, accessToken string) (string, error) {
	var resp struct {
		UserID string `json:"user_id"`
	}
	statusCode, respBody, err := c.doJSON(ctx, http.MethodGet,
		"/_matrix/client/v3/account/whoami", accessToken, nil, &resp)
	if err != nil {
		return "", fmt.Errorf("whoami: %w", err)
	}
	if statusCode != http.StatusOK {
		return "", fmt.Errorf("whoami: HTTP %d: %s", statusCode, truncate(respBody, 200))
	}
	if resp.UserID == "" {
		return "", errors.New("whoami: empty user_id")
	}
	return resp.UserID, nil
}

// ResolveRoomAlias implements Client.ResolveRoomAlias.
func (c *TuwunelClient) ResolveRoomAlias(ctx context.Context, alias string) (string, bool, error) {
	token, err := c.ensureAdminToken(ctx)
	if err != nil {
		return "", false, fmt.Errorf("resolve alias %s: %w", alias, err)
	}

	var resp struct {
		RoomID  string `json:"room_id"`
		ErrCode string `json:"errcode"`
		Error   string `json:"error"`
	}

	statusCode, respBody, err := c.doJSON(ctx, http.MethodGet,
		"/_matrix/client/v3/directory/room/"+encodeAlias(alias),
		token, nil, &resp)
	if err != nil {
		return "", false, fmt.Errorf("resolve alias %s: %w", alias, err)
	}
	if statusCode == http.StatusOK {
		if resp.RoomID == "" {
			return "", false, fmt.Errorf("resolve alias %s: empty room_id in response", alias)
		}
		return resp.RoomID, true, nil
	}
	if statusCode == http.StatusNotFound || resp.ErrCode == "M_NOT_FOUND" {
		return "", false, nil
	}
	return "", false, fmt.Errorf("resolve alias %s: HTTP %d %s %s: %s",
		alias, statusCode, resp.ErrCode, resp.Error, truncate(respBody, 500))
}

// DeleteRoomAlias implements Client.DeleteRoomAlias.
func (c *TuwunelClient) DeleteRoomAlias(ctx context.Context, alias string) error {
	token, err := c.ensureAdminToken(ctx)
	if err != nil {
		return fmt.Errorf("delete alias %s: %w", alias, err)
	}

	var resp struct {
		ErrCode string `json:"errcode"`
		Error   string `json:"error"`
	}

	statusCode, respBody, err := c.doJSON(ctx, http.MethodDelete,
		"/_matrix/client/v3/directory/room/"+encodeAlias(alias),
		token, nil, &resp)
	if err != nil {
		return fmt.Errorf("delete alias %s: %w", alias, err)
	}
	if statusCode == http.StatusOK {
		return nil
	}
	if statusCode == http.StatusNotFound || resp.ErrCode == "M_NOT_FOUND" {
		return nil
	}
	return fmt.Errorf("delete alias %s: HTTP %d %s %s: %s",
		alias, statusCode, resp.ErrCode, resp.Error, truncate(respBody, 500))
}

func (c *TuwunelClient) SetRoomName(ctx context.Context, roomID, name, userToken string) error {
	token := userToken
	if token == "" {
		var err error
		token, err = c.ensureAdminToken(ctx)
		if err != nil {
			return fmt.Errorf("set room name %s: %w", roomID, err)
		}
	}
	encodedRoom := encodeRoomID(roomID)
	body := map[string]string{"name": name}
	statusCode, respBody, err := c.doJSON(ctx, http.MethodPut,
		fmt.Sprintf("/_matrix/client/v3/rooms/%s/state/m.room.name/", encodedRoom),
		token, body, nil)
	if err != nil {
		return fmt.Errorf("set room name %s: %w", roomID, err)
	}
	if statusCode != http.StatusOK && statusCode != http.StatusCreated {
		return fmt.Errorf("set room name %s: HTTP %d: %s", roomID, statusCode, truncate(respBody, 500))
	}
	return nil
}

func (c *TuwunelClient) SetRoomState(ctx context.Context, roomID, eventType, stateKey string, content map[string]interface{}, userToken string) error {
	token := userToken
	if token == "" {
		var err error
		token, err = c.ensureAdminToken(ctx)
		if err != nil {
			return fmt.Errorf("set room state %s %s: %w", roomID, eventType, err)
		}
	}
	if content == nil {
		content = map[string]interface{}{}
	}
	encodedRoom := encodeRoomID(roomID)
	path := fmt.Sprintf("/_matrix/client/v3/rooms/%s/state/%s/%s",
		encodedRoom, url.PathEscape(eventType), url.PathEscape(stateKey))
	statusCode, respBody, err := c.doJSON(ctx, http.MethodPut, path, token, content, nil)
	if err != nil {
		return fmt.Errorf("set room state %s %s: %w", roomID, eventType, err)
	}
	if statusCode != http.StatusOK && statusCode != http.StatusCreated {
		return fmt.Errorf("set room state %s %s: %w",
			roomID, eventType, apiErrorFromBody(statusCode, respBody))
	}
	return nil
}

func (c *TuwunelClient) GetRoomState(ctx context.Context, roomID, eventType, stateKey, userToken string) (map[string]interface{}, error) {
	token := userToken
	if token == "" {
		var err error
		token, err = c.ensureAdminToken(ctx)
		if err != nil {
			return nil, fmt.Errorf("get room state %s %s: %w", roomID, eventType, err)
		}
	}
	encodedRoom := encodeRoomID(roomID)
	// Always include the state-key segment (trailing slash when the key is
	// empty) to match SetRoomState — some strict homeservers reject the
	// segment-less form for empty-key events.
	path := fmt.Sprintf("/_matrix/client/v3/rooms/%s/state/%s/%s",
		encodedRoom, url.PathEscape(eventType), url.PathEscape(stateKey))
	statusCode, respBody, err := c.doJSON(ctx, http.MethodGet, path, token, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("get room state %s %s: %w", roomID, eventType, err)
	}
	if statusCode == http.StatusNotFound && (eventType != "m.room.encryption" || apiErrorFromBody(statusCode, respBody).ErrCode == "M_NOT_FOUND") {
		return nil, nil // state event never set on this room
	}
	if statusCode != http.StatusOK {
		return nil, fmt.Errorf("get room state %s %s: %w",
			roomID, eventType, apiErrorFromBody(statusCode, respBody))
	}
	// The state endpoint returns the state CONTENT object directly
	// (e.g. {"users":{...},"ban":50}), not an event envelope — decode
	// the wire response as-is.
	var content map[string]interface{}
	if err := json.Unmarshal(respBody, &content); err != nil {
		return nil, fmt.Errorf("get room state %s %s: decode: %w", roomID, eventType, err)
	}
	if eventType == "m.room.encryption" && content == nil {
		return nil, fmt.Errorf("get room encryption state %s: missing content", roomID)
	}
	return content, nil
}

func (c *TuwunelClient) GetRoomEvent(ctx context.Context, roomID, eventID, token string) (RoomEvent, error) {
	var event RoomEvent
	path := "/_matrix/client/v3/rooms/" + encodeRoomID(roomID) + "/event/" + url.PathEscape(eventID)
	status, body, err := c.doJSON(ctx, http.MethodGet, path, token, nil, &event)
	if err != nil {
		return event, err
	}
	if status != http.StatusOK {
		return event, apiErrorFromBody(status, body)
	}
	return event, nil
}

func (c *TuwunelClient) GetAccountData(ctx context.Context, userID, eventType, userToken string) (map[string]interface{}, error) {
	token := userToken
	if token == "" {
		var err error
		token, err = c.ensureAdminToken(ctx)
		if err != nil {
			return nil, fmt.Errorf("get account data %s %s: %w", userID, eventType, err)
		}
	}
	path := fmt.Sprintf("/_matrix/client/v3/user/%s/account_data/%s",
		encodeUserID(userID), url.PathEscape(eventType))
	statusCode, respBody, err := c.doJSON(ctx, http.MethodGet, path, token, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("get account data %s %s: %w", userID, eventType, err)
	}
	if statusCode == http.StatusNotFound {
		return nil, nil // account-data event never set
	}
	if statusCode != http.StatusOK {
		return nil, fmt.Errorf("get account data %s %s: %w",
			userID, eventType, apiErrorFromBody(statusCode, respBody))
	}
	var content map[string]interface{}
	if err := json.Unmarshal(respBody, &content); err != nil {
		return nil, fmt.Errorf("get account data %s %s: decode: %w", userID, eventType, err)
	}
	return content, nil
}

func (c *TuwunelClient) SetAccountData(ctx context.Context, userID, eventType string, content map[string]interface{}, userToken string) error {
	token := userToken
	if token == "" {
		var err error
		token, err = c.ensureAdminToken(ctx)
		if err != nil {
			return fmt.Errorf("set account data %s %s: %w", userID, eventType, err)
		}
	}
	if content == nil {
		content = map[string]interface{}{}
	}
	path := fmt.Sprintf("/_matrix/client/v3/user/%s/account_data/%s",
		encodeUserID(userID), url.PathEscape(eventType))
	statusCode, respBody, err := c.doJSON(ctx, http.MethodPut, path, token, content, nil)
	if err != nil {
		return fmt.Errorf("set account data %s %s: %w", userID, eventType, err)
	}
	if statusCode != http.StatusOK && statusCode != http.StatusCreated {
		return fmt.Errorf("set account data %s %s: %w",
			userID, eventType, apiErrorFromBody(statusCode, respBody))
	}
	return nil
}

func (c *TuwunelClient) JoinRoom(ctx context.Context, roomID, userToken string) error {
	encodedRoom := encodeRoomID(roomID)
	statusCode, respBody, err := c.doJSON(ctx, http.MethodPost,
		fmt.Sprintf("/_matrix/client/v3/rooms/%s/join", encodedRoom),
		userToken, map[string]interface{}{}, nil)
	if err != nil {
		return fmt.Errorf("join room %s: %w", roomID, err)
	}
	if statusCode != http.StatusOK && statusCode != http.StatusCreated {
		return fmt.Errorf("join room %s: %w", roomID, apiErrorFromBody(statusCode, respBody))
	}
	return nil
}

func (c *TuwunelClient) LeaveRoom(ctx context.Context, roomID, userToken string) error {
	token := userToken
	if token == "" {
		var err error
		token, err = c.ensureAdminToken(ctx)
		if err != nil {
			return fmt.Errorf("leave room %s: %w", roomID, err)
		}
	}
	encodedRoom := encodeRoomID(roomID)
	statusCode, respBody, err := c.doJSON(ctx, http.MethodPost,
		fmt.Sprintf("/_matrix/client/v3/rooms/%s/leave", encodedRoom),
		token, map[string]interface{}{}, nil)
	if err != nil {
		return fmt.Errorf("leave room %s: %w", roomID, err)
	}
	if statusCode != http.StatusOK && statusCode != http.StatusCreated {
		// Idempotent: the user is not (or no longer) in the room.
		if statusCode == http.StatusNotFound {
			return nil
		}
		return fmt.Errorf("leave room %s: %w", roomID, apiErrorFromBody(statusCode, respBody))
	}
	return nil
}

// SendNotification sends a message to roomID under the admin identity with
// explicit Matrix mentions (m.mentions.user_ids) so the mentioned users are
// notified even in a quiet room. Used for runtime-config change alerts
// (loop edits → @leader + changer, per #1206 notification infra). body is
// plain text; m.mentions is the authoritative notification list, so no
// formatted_body is required for the notification to fire.
func (c *TuwunelClient) SendNotification(ctx context.Context, roomID, body string, mentionUserIDs []string) error {
	if roomID == "" {
		return fmt.Errorf("send notification: empty roomID")
	}
	token, err := c.ensureAdminToken(ctx)
	if err != nil {
		return fmt.Errorf("notification token: %w", err)
	}
	encodedRoom := encodeRoomID(roomID)
	txnID := fmt.Sprintf("hc-%d", txnCounter.Add(1))
	msg := map[string]interface{}{
		"msgtype": "m.text",
		"body":    body,
	}
	if len(mentionUserIDs) > 0 {
		msg["m.mentions"] = map[string]interface{}{"user_ids": mentionUserIDs}
	}
	statusCode, respBody, err := c.doJSON(ctx, http.MethodPut,
		fmt.Sprintf("/_matrix/client/v3/rooms/%s/send/m.room.message/%s", encodedRoom, txnID),
		token, msg, nil)
	if err != nil {
		return fmt.Errorf("send notification to %s: %w", roomID, err)
	}
	if statusCode != http.StatusOK && statusCode != http.StatusCreated {
		return fmt.Errorf("send notification to %s: HTTP %d: %s", roomID, statusCode, truncate(respBody, 500))
	}
	return nil
}

func (c *TuwunelClient) SendMessage(ctx context.Context, roomID, token, body string) error {
	encodedRoom := encodeRoomID(roomID)
	txnID := fmt.Sprintf("hc-%d", txnCounter.Add(1))
	msg := map[string]string{
		"msgtype": "m.text",
		"body":    body,
	}

	statusCode, respBody, err := c.doJSON(ctx, http.MethodPut,
		fmt.Sprintf("/_matrix/client/v3/rooms/%s/send/m.room.message/%s", encodedRoom, txnID),
		token, msg, nil)
	if err != nil {
		return fmt.Errorf("send message to %s: %w", roomID, err)
	}
	if statusCode != http.StatusOK && statusCode != http.StatusCreated {
		return fmt.Errorf("send message to %s: HTTP %d: %s", roomID, statusCode, truncate(respBody, 500))
	}
	return nil
}

// ensureAdminRoomID resolves the Tuwunel admin room via the well-known
// alias "#admins:<domain>" and caches the result for the lifetime of the
// client. Controller restart re-resolves.
func (c *TuwunelClient) ensureAdminRoomID(ctx context.Context) (string, error) {
	if r, ok := c.adminRoomID.Load().(string); ok && r != "" {
		return r, nil
	}
	alias := fmt.Sprintf("#admins:%s", c.config.Domain)
	path := "/_matrix/client/v3/directory/room/" + url.PathEscape(alias)

	var resp struct {
		RoomID string `json:"room_id"`
	}
	statusCode, respBody, err := c.doJSON(ctx, http.MethodGet, path, "", nil, &resp)
	if err != nil {
		return "", fmt.Errorf("resolve admin room alias %s: %w", alias, err)
	}
	if statusCode != http.StatusOK {
		return "", fmt.Errorf("resolve admin room alias %s: HTTP %d: %s", alias, statusCode, truncate(respBody, 500))
	}
	if resp.RoomID == "" {
		return "", fmt.Errorf("resolve admin room alias %s: empty room_id", alias)
	}
	c.adminRoomID.Store(resp.RoomID)
	return resp.RoomID, nil
}

// SendMessageAsAdmin sends body to roomID using the cached admin token.
// Errors from token acquisition and message send are wrapped to identify
// the failing stage. Used by the controller for system-level prompts that
// must originate from the admin identity (e.g. Manager onboarding welcome).
func (c *TuwunelClient) SendMessageAsAdmin(ctx context.Context, roomID, body string) error {
	token, err := c.ensureAdminToken(ctx)
	if err != nil {
		return fmt.Errorf("send admin message: %w", err)
	}
	if err := c.SendMessage(ctx, roomID, token, body); err != nil {
		return fmt.Errorf("send admin message: %w", err)
	}
	return nil
}

// AdminCommand sends a command message to the Tuwunel admin bot room as
// the admin user. The bot parses messages starting with "!admin" in the
// admin room. Processing is asynchronous; this call is fire-and-forget.
func (c *TuwunelClient) AdminCommand(ctx context.Context, command string) error {
	token, err := c.ensureAdminToken(ctx)
	if err != nil {
		return fmt.Errorf("admin command: %w", err)
	}
	roomID, err := c.ensureAdminRoomID(ctx)
	if err != nil {
		return fmt.Errorf("admin command: %w", err)
	}
	if err := c.SendMessage(ctx, roomID, token, command); err != nil {
		return fmt.Errorf("admin command: %w", err)
	}
	return nil
}

func (c *TuwunelClient) ListRoomMembers(ctx context.Context, roomID string) ([]RoomMember, error) {
	token, err := c.ensureAdminToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("list members %s: %w", roomID, err)
	}
	return c.ListRoomMembersWithToken(ctx, roomID, token)
}

func (c *TuwunelClient) ListRoomMembersWithToken(ctx context.Context, roomID, userToken string) ([]RoomMember, error) {
	if userToken == "" {
		return nil, fmt.Errorf("list members %s: empty user token", roomID)
	}
	encodedRoom := encodeRoomID(roomID)

	var resp struct {
		Chunk []struct {
			StateKey string `json:"state_key"`
			Content  struct {
				Membership string `json:"membership"`
			} `json:"content"`
		} `json:"chunk"`
		ErrCode string `json:"errcode"`
		Error   string `json:"error"`
	}

	statusCode, respBody, err := c.doJSON(ctx, http.MethodGet,
		fmt.Sprintf("/_matrix/client/v3/rooms/%s/members", encodedRoom),
		userToken, nil, &resp)
	if err != nil {
		return nil, fmt.Errorf("list members %s: %w", roomID, err)
	}
	if statusCode != http.StatusOK {
		return nil, fmt.Errorf("list members %s: HTTP %d %s %s: %s",
			roomID, statusCode, resp.ErrCode, resp.Error, truncate(respBody, 500))
	}

	members := make([]RoomMember, 0, len(resp.Chunk))
	for _, ev := range resp.Chunk {
		if ev.StateKey == "" {
			continue
		}
		if ev.Content.Membership != "join" && ev.Content.Membership != "invite" {
			continue
		}
		members = append(members, RoomMember{
			UserID:     ev.StateKey,
			Membership: ev.Content.Membership,
		})
	}
	return members, nil
}

func (c *TuwunelClient) InviteToRoom(ctx context.Context, roomID, userID string) error {
	token, err := c.ensureAdminToken(ctx)
	if err != nil {
		return fmt.Errorf("invite %s to %s: %w", userID, roomID, err)
	}
	return c.InviteToRoomWithToken(ctx, roomID, userID, token)
}

func (c *TuwunelClient) InviteToRoomWithToken(ctx context.Context, roomID, userID, inviterToken string) error {
	if inviterToken == "" {
		return fmt.Errorf("invite %s to %s: empty inviter token", userID, roomID)
	}
	encodedRoom := encodeRoomID(roomID)

	var resp struct {
		ErrCode string `json:"errcode"`
		Error   string `json:"error"`
	}

	statusCode, respBody, err := c.doJSON(ctx, http.MethodPost,
		fmt.Sprintf("/_matrix/client/v3/rooms/%s/invite", encodedRoom),
		inviterToken, map[string]string{"user_id": userID}, &resp)
	if err != nil {
		return fmt.Errorf("invite %s to %s: %w", userID, roomID, err)
	}
	if statusCode == http.StatusOK || statusCode == http.StatusCreated {
		return nil
	}
	// Idempotent: user already in the room.
	if statusCode == http.StatusForbidden && resp.ErrCode == "M_FORBIDDEN" {
		lower := strings.ToLower(resp.Error)
		if strings.Contains(lower, "already in") || strings.Contains(lower, "already a member") {
			return nil
		}
		// Tuwunel reports the same error for an already-joined user and a
		// banned user. Verify the current membership before treating it as an
		// idempotent success so a real ban is not silently ignored.
		if strings.Contains(lower, "cannot invite user that is joined or banned") {
			members, listErr := c.ListRoomMembersWithToken(ctx, roomID, inviterToken)
			if listErr == nil {
				for _, member := range members {
					if member.UserID == userID {
						return nil
					}
				}
			}
		}
	}
	return fmt.Errorf("invite %s to %s: HTTP %d %s %s: %s",
		userID, roomID, statusCode, resp.ErrCode, resp.Error, truncate(respBody, 500))
}

func (c *TuwunelClient) KickFromRoom(ctx context.Context, roomID, userID, reason string) error {
	token, err := c.ensureAdminToken(ctx)
	if err != nil {
		return fmt.Errorf("kick %s from %s: %w", userID, roomID, err)
	}
	return c.KickFromRoomWithToken(ctx, roomID, userID, reason, token)
}

func (c *TuwunelClient) KickFromRoomWithToken(ctx context.Context, roomID, userID, reason, kickerToken string) error {
	if kickerToken == "" {
		return fmt.Errorf("kick %s from %s: empty kicker token", userID, roomID)
	}
	encodedRoom := encodeRoomID(roomID)

	body := map[string]string{"user_id": userID}
	if reason != "" {
		body["reason"] = reason
	}

	var resp struct {
		ErrCode string `json:"errcode"`
		Error   string `json:"error"`
	}

	statusCode, respBody, err := c.doJSON(ctx, http.MethodPost,
		fmt.Sprintf("/_matrix/client/v3/rooms/%s/kick", encodedRoom),
		kickerToken, body, &resp)
	if err != nil {
		return fmt.Errorf("kick %s from %s: %w", userID, roomID, err)
	}
	if statusCode == http.StatusOK || statusCode == http.StatusCreated {
		return nil
	}
	// Idempotent: target not in the room (or already left). Some servers
	// answer this with a 403 message instead of a 404.
	if statusCode == http.StatusNotFound {
		return nil
	}
	if statusCode == http.StatusForbidden && resp.ErrCode == "M_FORBIDDEN" {
		lower := strings.ToLower(resp.Error)
		// Tuwunel answers "Cannot kick a user who is not apart of the room"
		// (sic) when the target is not a member; treat the "not apart"/"not
		// a part" spellings as the same idempotent no-op as "not in"/"not a
		// member", otherwise every reconcile logs a spurious kick failure.
		if strings.Contains(lower, "not in") || strings.Contains(lower, "not a member") ||
			strings.Contains(lower, "not apart") || strings.Contains(lower, "not a part") {
			return nil
		}
	}
	// Any other 403 is an authorization failure and is NEVER an idempotent
	// success: the kicker is not a member of the room, or the homeserver
	// rejected the kick because the target's power level is not strictly
	// below the kicker's (spec room-auth rule: a kick requires the target's
	// level to be less than the sender's). Silently returning nil here is
	// what used to make equal-power kicks ("cannot kick ...") look
	// successful — the caller then dropped the room from status while the
	// user stayed in it. Callers must fall back (self-leave with the
	// target's own token, or the admin-bot force-leave).
	return fmt.Errorf("kick %s from %s: %w",
		userID, roomID, apiErrorFromBody(statusCode, respBody))
}

// ListJoinedRooms returns the room IDs joined by the user identified by
// the given access token.
func (c *TuwunelClient) ListJoinedRooms(ctx context.Context, userToken string) ([]string, error) {
	var resp struct {
		JoinedRooms []string `json:"joined_rooms"`
	}
	statusCode, respBody, err := c.doJSON(ctx, http.MethodGet,
		"/_matrix/client/v3/joined_rooms", userToken, nil, &resp)
	if err != nil {
		return nil, fmt.Errorf("list joined rooms: %w", err)
	}
	if statusCode != http.StatusOK {
		return nil, fmt.Errorf("list joined rooms: HTTP %d: %s", statusCode, truncate(respBody, 500))
	}
	return resp.JoinedRooms, nil
}

func (c *TuwunelClient) SyncMessages(ctx context.Context, since string, timeout time.Duration) (*SyncMessagesResult, error) {
	token, err := c.ensureAdminToken(ctx)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("timeout", fmt.Sprintf("%d", timeout.Milliseconds()))
	if since != "" {
		q.Set("since", since)
	}
	path := "/_matrix/client/v3/sync?" + q.Encode()

	var resp struct {
		NextBatch string `json:"next_batch"`
		Rooms     struct {
			Join map[string]struct {
				Timeline struct {
					Events []struct {
						Type    string `json:"type"`
						EventID string `json:"event_id"`
						Sender  string `json:"sender"`
						Content struct {
							Mentions struct {
								UserIDs []string `json:"user_ids"`
							} `json:"m.mentions"`
						} `json:"content"`
					} `json:"events"`
				} `json:"timeline"`
			} `json:"join"`
		} `json:"rooms"`
	}
	statusCode, respBody, err := c.doJSON(ctx, http.MethodGet, path, token, nil, &resp)
	if err != nil {
		return nil, fmt.Errorf("sync messages: %w", err)
	}
	if statusCode != http.StatusOK {
		return nil, fmt.Errorf("sync messages: HTTP %d: %s", statusCode, truncate(respBody, 500))
	}
	out := &SyncMessagesResult{NextBatch: resp.NextBatch}
	for roomID, room := range resp.Rooms.Join {
		for _, event := range room.Timeline.Events {
			if event.Type != "m.room.message" || len(event.Content.Mentions.UserIDs) == 0 {
				continue
			}
			out.Events = append(out.Events, MessageEvent{
				RoomID:   roomID,
				EventID:  event.EventID,
				Sender:   event.Sender,
				Mentions: event.Content.Mentions.UserIDs,
			})
		}
	}
	return out, nil
}

// doJSON performs an HTTP request with JSON body/response.
// Returns the HTTP status code, the raw response body, and any transport/decode error.
// If respOut is nil, the response body is not decoded (but still read and returned).
// The raw body is always returned (possibly nil) so callers can include it in
// diagnostic error messages even when respOut is set.
func (c *TuwunelClient) doJSON(ctx context.Context, method, path, token string, reqBody interface{}, respOut interface{}) (int, []byte, error) {
	operation := matrixOperation(method, path)
	start := time.Now()
	statusCode := 0
	var observeErr error
	defer func() {
		agentteamsmetrics.ObserveUpstream("matrix", operation, start, statusCode, observeErr)
	}()

	var bodyReader io.Reader
	if reqBody != nil {
		data, err := json.Marshal(reqBody)
		if err != nil {
			observeErr = err
			return 0, nil, fmt.Errorf("marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	url := strings.TrimRight(c.config.ServerURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		observeErr = err
		return 0, nil, err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		observeErr = err
		return 0, nil, err
	}
	defer resp.Body.Close()
	statusCode = resp.StatusCode

	// Clear cached admin token on auth failure so next call re-authenticates
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		c.adminToken.Store("")
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		observeErr = err
		return resp.StatusCode, respBody, fmt.Errorf("read response body: %w", err)
	}

	if respOut != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, respOut); err != nil {
			observeErr = fmt.Errorf("%w: %w", agentteamsmetrics.ErrDecodeResponse, err)
			return resp.StatusCode, respBody, fmt.Errorf("decode response: %w (body: %s)", err, truncate(respBody, 200))
		}
	}

	return resp.StatusCode, respBody, nil
}

func matrixOperation(method, path string) string {
	pathOnly := path
	if idx := strings.IndexByte(pathOnly, '?'); idx >= 0 {
		pathOnly = pathOnly[:idx]
	}

	switch {
	case method == http.MethodPost && pathOnly == "/_matrix/client/v3/register":
		return "register_user"
	case method == http.MethodPost && pathOnly == "/_matrix/client/v3/login":
		return "login"
	case method == http.MethodPut && strings.Contains(pathOnly, "/profile/") && strings.HasSuffix(pathOnly, "/displayname"):
		return "set_display_name"
	case method == http.MethodPost && pathOnly == "/_matrix/client/v3/createRoom":
		return "create_room"
	case method == http.MethodGet && strings.HasPrefix(pathOnly, "/_matrix/client/v3/directory/room/"):
		return "resolve_room_alias"
	case method == http.MethodDelete && strings.HasPrefix(pathOnly, "/_matrix/client/v3/directory/room/"):
		return "delete_room_alias"
	case method == http.MethodPut && strings.Contains(pathOnly, "/state/m.room.name/"):
		return "set_room_name"
	case method == http.MethodPut && strings.Contains(pathOnly, "/state/"):
		return "set_room_state"
	case method == http.MethodPost && strings.HasSuffix(pathOnly, "/join"):
		return "join_room"
	case method == http.MethodPost && strings.HasSuffix(pathOnly, "/leave"):
		return "leave_room"
	case method == http.MethodPut && strings.Contains(pathOnly, "/send/m.room.message/"):
		return "send_message"
	case method == http.MethodGet && strings.HasSuffix(pathOnly, "/members"):
		return "list_room_members"
	case method == http.MethodPost && strings.HasSuffix(pathOnly, "/invite"):
		return "invite"
	case method == http.MethodPost && strings.HasSuffix(pathOnly, "/kick"):
		return "kick"
	case method == http.MethodGet && pathOnly == "/_matrix/client/v3/joined_rooms":
		return "list_joined_rooms"
	case method == http.MethodGet && pathOnly == "/_matrix/client/v3/sync":
		return "sync_messages"
	default:
		return "unknown"
	}
}

// encodeRoomID percent-encodes the "!" in room IDs for URL paths.
func encodeRoomID(roomID string) string {
	return strings.ReplaceAll(roomID, "!", "%21")
}

// encodeUserID percent-encodes the "@" and ":" characters in a Matrix
// user ID for safe inclusion in URL paths.
func encodeUserID(userID string) string {
	s := strings.ReplaceAll(userID, "@", "%40")
	return strings.ReplaceAll(s, ":", "%3A")
}

// roomAliasFullFor builds the full Matrix alias "#localpart:server" from a
// localpart. Exposed at package level so the service layer can synthesize
// the same alias format used by the client when calling ResolveRoomAlias /
// DeleteRoomAlias.
func roomAliasFullFor(domain, localpart string) string {
	return "#" + localpart + ":" + domain
}

// encodeAlias percent-encodes the "#" and ":" characters used by Matrix room
// aliases for safe inclusion in URL paths.
func encodeAlias(alias string) string {
	s := strings.ReplaceAll(alias, "#", "%23")
	s = strings.ReplaceAll(s, ":", "%3A")
	return s
}

func truncate(b []byte, max int) string {
	if len(b) <= max {
		return string(b)
	}
	return string(b[:max]) + "..."
}

// txnCounter provides unique transaction IDs for Matrix event sends.
var txnCounter atomic.Int64

// SendNotice uses a persistent caller-owned transaction ID to make retries safe.
func (c *TuwunelClient) SendNotice(ctx context.Context, room, token, txn, body string) error {
	status, data, err := c.doJSON(ctx, http.MethodPut, fmt.Sprintf("/_matrix/client/v3/rooms/%s/send/m.room.message/%s", encodeRoomID(room), url.PathEscape(txn)), token, map[string]string{"msgtype": "m.notice", "body": body}, nil)
	if err != nil {
		return fmt.Errorf("Matrix notice transport failed")
	}
	var result struct {
		EventID string `json:"event_id"`
	}
	if (status != http.StatusOK && status != http.StatusCreated) || json.Unmarshal(data, &result) != nil || result.EventID == "" {
		return fmt.Errorf("Matrix notice not acknowledged")
	}
	return nil
}
