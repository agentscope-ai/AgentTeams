package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// ExternalAgentHandler implements the externally managed agent join-code
// surface (#1681 Phase 1). An ExternalAgent is a locally hosted agent
// identity (the operator runs the harness on their own machine) that joins
// a team through a one-time join code; the controller never creates a
// container for it.
type ExternalAgentHandler struct {
	client         client.Client
	namespace      string
	matrix         matrix.Client
	homeserverURL  string
	appServiceMode bool
	now            func() time.Time

	rlMu     sync.Mutex
	rlWindow time.Duration
	rlLimit  int
	rlHits   map[string][]time.Time
}

// NewExternalAgentHandler creates the handler. matrixURL is the Matrix
// homeserver base URL (for user-initiated room joins at exchange time).
func NewExternalAgentHandler(c client.Client, namespace string, m matrix.Client, matrixURL string, appServiceMode bool) *ExternalAgentHandler {
	return &ExternalAgentHandler{
		client:         c,
		namespace:      namespace,
		matrix:         m,
		homeserverURL:  strings.TrimRight(matrixURL, "/"),
		appServiceMode: appServiceMode,
		now:            time.Now,
		rlWindow:       time.Minute,
		rlLimit:        10,
		rlHits:         make(map[string][]time.Time),
	}
}

func writeExternalAgentError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// CreateExternalAgent handles POST /api/v1/agents (type=external only).
func (h *ExternalAgentHandler) CreateExternalAgent(w http.ResponseWriter, r *http.Request) {
	logger := log.FromContext(r.Context())
	var req struct {
		Name         string `json:"name"`
		Runtime      string `json:"runtime,omitempty"`
		Team         string `json:"team,omitempty"`
		Role         string `json:"role,omitempty"`
		MatrixHandle string `json:"matrixHandle,omitempty"`
		DisplayName  string `json:"displayName,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeExternalAgentError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	req.Name = strings.ToLower(strings.TrimSpace(req.Name))
	if req.Name == "" || len(req.Name) > 32 || !isValidExternalAgentName(req.Name) {
		writeExternalAgentError(w, http.StatusBadRequest, "name must be 1-32 chars of [a-z0-9-]")
		return
	}
	if req.Role == "" {
		req.Role = v1beta1.ExternalAgentRoleWorker
	}
	if req.Role != v1beta1.ExternalAgentRoleWorker && req.Role != v1beta1.ExternalAgentRoleAssistant {
		writeExternalAgentError(w, http.StatusBadRequest, "role must be worker or assistant")
		return
	}
	if req.MatrixHandle == "" {
		req.MatrixHandle = req.Name
	}

	obj := &v1beta1.ExternalAgent{
		ObjectMeta: metav1.ObjectMeta{Name: req.Name, Namespace: h.namespace},
		Spec: v1beta1.ExternalAgentSpec{
			Name:         req.Name,
			Type:         v1beta1.ExternalAgentTypeExternal,
			Runtime:      req.Runtime,
			Team:         req.Team,
			Role:         req.Role,
			MatrixHandle: req.MatrixHandle,
			DisplayName:  req.DisplayName,
		},
		Status: v1beta1.ExternalAgentStatus{Status: v1beta1.ExternalAgentStatusUnbound},
	}

	if err := h.client.Create(r.Context(), obj); err != nil {
		if apierrors.IsAlreadyExists(err) {
			writeExternalAgentError(w, http.StatusConflict, "external agent "+req.Name+" already exists")
			return
		}
		logger.Error(err, "create external agent", "name", req.Name)
		writeExternalAgentError(w, http.StatusInternalServerError, "create failed: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(externalAgentResponse(obj))
}

// GetExternalAgent handles GET /api/v1/agents/{id}.
func (h *ExternalAgentHandler) GetExternalAgent(w http.ResponseWriter, r *http.Request) {
	obj := h.getAgent(r.Context(), r.PathValue("id"))
	if obj == nil {
		writeExternalAgentError(w, http.StatusNotFound, "external agent not found")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(externalAgentResponse(obj))
}

// CreateJoinCode handles POST /api/v1/agents/{id}/join-codes.
func (h *ExternalAgentHandler) CreateJoinCode(w http.ResponseWriter, r *http.Request) {
	logger := log.FromContext(r.Context())
	name := r.PathValue("id")
	var req struct {
		TTLHours int `json:"ttlHours"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	ttlHours := req.TTLHours
	if ttlHours <= 0 {
		ttlHours = 24
	}
	if ttlHours > 168 {
		ttlHours = 168
	}

	var issuedCode, issuedCodeID string
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj := h.getAgent(r.Context(), name)
		if obj == nil {
			return apierrors.NewNotFound(v1beta1.Resource("externalagents"), name)
		}
		valid := 0
		now := h.now()
		for _, jc := range obj.Spec.JoinCodes {
			if jc.State == v1beta1.JoinCodeStateIssued && now.Before(parseExternalAgentTime(jc.ExpiresAt)) {
				valid++
			}
		}
		if valid >= v1beta1.ExternalAgentMaxJoinCodes {
			return fmt.Errorf("max join codes reached")
		}

		codeID, codeHash, code, mintErr := newJoinCode()
		if mintErr != nil {
			return mintErr
		}
		issuedCode = code
		issuedCodeID = codeID
		obj.Spec.JoinCodes = append(obj.Spec.JoinCodes, v1beta1.JoinCode{
			CodeID:    codeID,
			CodeHash:  codeHash,
			State:     v1beta1.JoinCodeStateIssued,
			TTLHours:  ttlHours,
			CreatedAt: now.UTC().Format(time.RFC3339),
			ExpiresAt: now.Add(time.Duration(ttlHours) * time.Hour).UTC().Format(time.RFC3339),
		})
		return h.client.Update(r.Context(), obj)
	})
	if err != nil {
		if strings.Contains(err.Error(), "max join codes") {
			writeExternalAgentError(w, http.StatusConflict, "agent already has the maximum valid join codes")
			return
		}
		logger.Error(err, "create join code", "agent", name)
		writeExternalAgentError(w, http.StatusInternalServerError, "create join code failed: "+err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]string{
		"code":    issuedCode,
		"codeId":  issuedCodeID,
		"agentId": name,
		"state":   v1beta1.JoinCodeStateIssued,
	})
}

// ListJoinCodes handles GET /api/v1/agents/{id}/join-codes. Plaintext codes
// are never returned; only state and timing.
func (h *ExternalAgentHandler) ListJoinCodes(w http.ResponseWriter, r *http.Request) {
	obj := h.getAgent(r.Context(), r.PathValue("id"))
	if obj == nil {
		writeExternalAgentError(w, http.StatusNotFound, "external agent not found")
		return
	}
	items := make([]map[string]string, 0, len(obj.Spec.JoinCodes))
	for _, jc := range obj.Spec.JoinCodes {
		items = append(items, map[string]string{
			"codeId":     jc.CodeID,
			"state":      jc.State,
			"createdAt":  jc.CreatedAt,
			"expiresAt":  jc.ExpiresAt,
			"consumedAt": jc.ConsumedAt,
			"consumedBy": jc.ConsumedBy,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"items": items})
}

// UnbindAgent handles POST /api/v1/agents/{id}/unbind (admin side of
// revocation; the identity is kept and may mint new codes).
func (h *ExternalAgentHandler) UnbindAgent(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("id")
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj := h.getAgent(r.Context(), name)
		if obj == nil {
			return apierrors.NewNotFound(v1beta1.Resource("externalagents"), name)
		}
		obj.Status.Status = v1beta1.ExternalAgentStatusUnbound
		obj.Status.BindingTokenHash = ""
		obj.Status.MatrixUserID = ""
		obj.Status.RoomIDs = nil
		obj.Status.BindingExpiresAt = ""
		return h.client.Update(r.Context(), obj)
	})
	if err != nil {
		writeExternalAgentError(w, http.StatusInternalServerError, "unbind failed: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"state": "UNBOUND", "agentId": name})
}

// ExchangeJoin handles POST /api/v1/join. The join code itself is the
// credential (no pre-auth); a per-IP rate limit bounds enumeration.
func (h *ExternalAgentHandler) ExchangeJoin(w http.ResponseWriter, r *http.Request) {
	logger := log.FromContext(r.Context())

	ip := clientIP(r)
	h.rlMu.Lock()
	now := h.now()
	var recent []time.Time
	for _, ts := range h.rlHits[ip] {
		if now.Sub(ts) < h.rlWindow {
			recent = append(recent, ts)
		}
	}
	h.rlHits[ip] = append(recent, now)
	exceeded := len(h.rlHits[ip]) > h.rlLimit
	h.rlMu.Unlock()
	if exceeded {
		writeExternalAgentError(w, http.StatusTooManyRequests, "too many join attempts, retry later")
		return
	}

	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Code == "" {
		writeExternalAgentError(w, http.StatusBadRequest, "field code is required")
		return
	}
	codeHash := sha256Hex(req.Code)

	list := &v1beta1.ExternalAgentList{}
	if err := h.client.List(r.Context(), list, client.InNamespace(h.namespace)); err != nil {
		logger.Error(err, "list external agents for join")
		writeExternalAgentError(w, http.StatusInternalServerError, "lookup failed")
		return
	}
	var targetIdx int = -1
outer:
	for i := range list.Items {
		for j := range list.Items[i].Spec.JoinCodes {
			if list.Items[i].Spec.JoinCodes[j].CodeHash == codeHash && list.Items[i].Spec.JoinCodes[j].State == v1beta1.JoinCodeStateIssued {
				targetIdx = i
				break outer
			}
		}
	}
	if targetIdx < 0 {
		writeExternalAgentError(w, http.StatusNotFound, "join code not found or already used")
		return
	}
	agent := list.Items[targetIdx].DeepCopy()
	codeIdx := stateIndex(agent, codeHash)

	if h.now().After(parseExternalAgentTime(agent.Spec.JoinCodes[codeIdx].ExpiresAt)) {
		if err := h.setJoinCodeState(r.Context(), agent.Name, codeHash, v1beta1.JoinCodeStateExpired); err != nil {
			logger.Error(err, "mark join code expired", "agent", agent.Name)
		}
		writeExternalAgentError(w, http.StatusGone, "join code expired")
		return
	}

	var creds *matrix.UserCredentials
	var err error
	if h.appServiceMode {
		// In AppService mode the controller owns the whole user namespace
		// via as_token; the registration-token path is rejected with
		// M_EXCLUSIVE, so accounts must be created through the AS API.
		creds, err = h.matrix.EnsureAppServiceUser(r.Context(), agent.Spec.MatrixHandle)
	} else {
		creds, err = h.matrix.EnsureUser(r.Context(), matrix.EnsureUserRequest{
			Username: agent.Spec.MatrixHandle,
		})
	}
	if err != nil {
		logger.Error(err, "ensure matrix user", "agent", agent.Name)
		writeExternalAgentError(w, http.StatusInternalServerError, "matrix account provisioning failed: "+err.Error())
		return
	}

	flipped, err := h.consumeJoinCode(r.Context(), agent.Name, codeHash, creds.UserID)
	if err != nil {
		logger.Error(err, "consume join code", "agent", agent.Name)
		writeExternalAgentError(w, http.StatusInternalServerError, "join code update failed")
		return
	}
	if !flipped {
		writeExternalAgentError(w, http.StatusConflict, "join code already consumed")
		return
	}

	rooms := []string{}
	if agent.Spec.Team != "" {
		team := &v1beta1.Team{}
		if gerr := h.client.Get(r.Context(), types.NamespacedName{Namespace: h.namespace, Name: agent.Spec.Team}, team); gerr != nil {
			logger.Info("team not found for external agent; skipping room join", "agent", agent.Name, "team", agent.Spec.Team)
		} else if team.Status.TeamRoomID != "" {
			// Team rooms are invite-only: invite the agent first, then let
			// it join with its own access token.
			if ierr := h.matrix.InviteToRoom(r.Context(), team.Status.TeamRoomID, creds.UserID); ierr != nil {
				logger.Error(ierr, "invite external agent to team room", "agent", agent.Name, "room", team.Status.TeamRoomID)
			}
			if jerr := h.joinRoomAsUser(r.Context(), creds.AccessToken, team.Status.TeamRoomID); jerr != nil {
				logger.Error(jerr, "join team room as external agent", "agent", agent.Name, "room", team.Status.TeamRoomID)
			} else {
				rooms = append(rooms, team.Status.TeamRoomID)
			}
		}
	}

	token, err := newBindingToken()
	if err != nil {
		writeExternalAgentError(w, http.StatusInternalServerError, "binding token generation failed")
		return
	}
	bindingExpiry := h.now().Add(720 * time.Hour).UTC().Format(time.RFC3339)
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj := h.getAgent(r.Context(), agent.Name)
		if obj == nil {
			return apierrors.NewNotFound(v1beta1.Resource("externalagents"), agent.Name)
		}
		obj.Status.Status = v1beta1.ExternalAgentStatusBound
		obj.Status.MatrixUserID = creds.UserID
		obj.Status.BindingTokenHash = sha256Hex(token)
		obj.Status.BoundAt = h.now().UTC().Format(time.RFC3339)
		obj.Status.BindingExpiresAt = bindingExpiry
		obj.Status.RoomIDs = rooms
		return h.client.Update(r.Context(), obj)
	})
	if err != nil {
		logger.Error(err, "store binding state", "agent", agent.Name)
		writeExternalAgentError(w, http.StatusInternalServerError, "binding persistence failed")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"bindingToken": token,
		"agent":        externalAgentSummary(agent.Spec),
		"matrix": map[string]string{
			"userId":        creds.UserID,
			"accessToken":   creds.AccessToken,
			"password":      creds.Password,
			"homeserverUrl": h.homeserverURL,
		},
		"rooms":     rooms,
		"expiresAt": bindingExpiry,
	})
}

// JoinStatus handles GET /api/v1/join/status with the opaque binding token
// as bearer credential.
func (h *ExternalAgentHandler) JoinStatus(w http.ResponseWriter, r *http.Request) {
	token := bearerToken(r)
	if token == "" {
		writeExternalAgentError(w, http.StatusUnauthorized, "missing binding token")
		return
	}
	agent := h.findAgentByBindingToken(r.Context(), sha256Hex(token))
	if agent == nil {
		writeExternalAgentError(w, http.StatusUnauthorized, "binding token invalid")
		return
	}
	if agent.Status.BindingExpiresAt != "" && h.now().After(parseExternalAgentTime(agent.Status.BindingExpiresAt)) {
		writeExternalAgentError(w, http.StatusUnauthorized, "binding token expired")
		return
	}
	h.touchLastSeen(r.Context(), agent.Name)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"agent":      externalAgentSummary(agent.Spec),
		"team":       agent.Spec.Team,
		"role":       agent.Spec.Role,
		"boundAt":    agent.Status.BoundAt,
		"lastSeenAt": agent.Status.LastSeenAt,
		"expiresAt":  agent.Status.BindingExpiresAt,
	})
}

// RevokeJoin handles POST /api/v1/join/revoke with the binding token of the
// agent revoking itself.
func (h *ExternalAgentHandler) RevokeJoin(w http.ResponseWriter, r *http.Request) {
	token := bearerToken(r)
	if token == "" {
		writeExternalAgentError(w, http.StatusUnauthorized, "missing binding token")
		return
	}
	agent := h.findAgentByBindingToken(r.Context(), sha256Hex(token))
	if agent == nil {
		writeExternalAgentError(w, http.StatusUnauthorized, "binding token invalid")
		return
	}
	revokedAt := h.now().UTC().Format(time.RFC3339)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj := h.getAgent(r.Context(), agent.Name)
		if obj == nil {
			return apierrors.NewNotFound(v1beta1.Resource("externalagents"), agent.Name)
		}
		obj.Status.Status = v1beta1.ExternalAgentStatusRevoked
		obj.Status.BindingTokenHash = ""
		return h.client.Update(r.Context(), obj)
	})
	if err != nil {
		writeExternalAgentError(w, http.StatusInternalServerError, "revoke failed: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"state": "REVOKED", "revokedAt": revokedAt})
}

// --- helpers ---

func (h *ExternalAgentHandler) getAgent(ctx context.Context, name string) *v1beta1.ExternalAgent {
	obj := &v1beta1.ExternalAgent{}
	if err := h.client.Get(ctx, types.NamespacedName{Namespace: h.namespace, Name: name}, obj); err != nil {
		return nil
	}
	return obj
}

func (h *ExternalAgentHandler) findAgentByBindingToken(ctx context.Context, hash string) *v1beta1.ExternalAgent {
	list := &v1beta1.ExternalAgentList{}
	if err := h.client.List(ctx, list, client.InNamespace(h.namespace)); err != nil {
		return nil
	}
	for i := range list.Items {
		if list.Items[i].Status.BindingTokenHash == hash && list.Items[i].Status.Status == v1beta1.ExternalAgentStatusBound {
			return &list.Items[i]
		}
	}
	return nil
}

func (h *ExternalAgentHandler) consumeJoinCode(ctx context.Context, name, codeHash, consumedBy string) (bool, error) {
	var flipped bool
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj := h.getAgent(ctx, name)
		if obj == nil {
			return apierrors.NewNotFound(v1beta1.Resource("externalagents"), name)
		}
		idx := stateIndex(obj, codeHash)
		if idx < 0 || obj.Spec.JoinCodes[idx].State != v1beta1.JoinCodeStateIssued {
			return nil // already consumed or revoked: report via flipped=false
		}
		obj.Spec.JoinCodes[idx].State = v1beta1.JoinCodeStateConsumed
		obj.Spec.JoinCodes[idx].ConsumedAt = h.now().UTC().Format(time.RFC3339)
		obj.Spec.JoinCodes[idx].ConsumedBy = consumedBy
		flipped = true
		return h.client.Update(ctx, obj)
	})
	return flipped, err
}

func (h *ExternalAgentHandler) setJoinCodeState(ctx context.Context, name, codeHash, state string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj := h.getAgent(ctx, name)
		if obj == nil {
			return nil
		}
		idx := stateIndex(obj, codeHash)
		if idx < 0 {
			return nil
		}
		obj.Spec.JoinCodes[idx].State = state
		return h.client.Update(ctx, obj)
	})
}

func (h *ExternalAgentHandler) touchLastSeen(ctx context.Context, name string) {
	_ = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj := h.getAgent(ctx, name)
		if obj == nil {
			return nil
		}
		obj.Status.LastSeenAt = h.now().UTC().Format(time.RFC3339)
		return h.client.Update(ctx, obj)
	})
}

// joinRoomAsUser joins roomID using the Matrix access token of the external
// agent itself (client-side join; no admin privilege needed).
func (h *ExternalAgentHandler) joinRoomAsUser(ctx context.Context, accessToken, roomID string) error {
	u, err := url.JoinPath(h.homeserverURL, "/_matrix/client/v3/join", url.PathEscape(roomID))
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader([]byte("{}")))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Authorization", "Bearer "+accessToken)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("matrix join %s returned %d", roomID, resp.StatusCode)
	}
	return nil
}

func stateIndex(agent *v1beta1.ExternalAgent, codeHash string) int {
	for i := range agent.Spec.JoinCodes {
		if agent.Spec.JoinCodes[i].CodeHash == codeHash {
			return i
		}
	}
	return -1
}

func externalAgentResponse(obj *v1beta1.ExternalAgent) map[string]interface{} {
	return map[string]interface{}{
		"id":           obj.Name,
		"name":         obj.Spec.Name,
		"type":         obj.Spec.Type,
		"runtime":      obj.Spec.Runtime,
		"team":         obj.Spec.Team,
		"role":         obj.Spec.Role,
		"matrixHandle": obj.Spec.MatrixHandle,
		"displayName":  obj.Spec.DisplayName,
		"status":       obj.Status.Status,
		"matrixUserId": obj.Status.MatrixUserID,
		"createdAt":    obj.CreationTimestamp.UTC().Format(time.RFC3339),
	}
}

func externalAgentSummary(spec v1beta1.ExternalAgentSpec) map[string]string {
	return map[string]string{
		"id":   spec.Name,
		"name": spec.Name,
		"team": spec.Team,
		"role": spec.Role,
	}
}

// newJoinCode mints "JN-<44 base64url chars>" plus its SHA-256 hex and a
// short code id.
func newJoinCode() (codeID, codeHash, code string, err error) {
	randBytes := make([]byte, 32)
	if _, err := rand.Read(randBytes); err != nil {
		return "", "", "", err
	}
	code = "JN-" + base64.RawURLEncoding.EncodeToString(randBytes)
	sum := sha256.Sum256([]byte(code))
	codeHash = hex.EncodeToString(sum[:])
	idBytes := make([]byte, 8)
	if _, err := rand.Read(idBytes); err != nil {
		return "", "", "", err
	}
	return "jc-" + hex.EncodeToString(idBytes), codeHash, code, nil
}

// newBindingToken mints "bt-<64 hex chars>" (32 random bytes).
func newBindingToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "bt-" + hex.EncodeToString(b), nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func isValidExternalAgentName(name string) bool {
	for _, c := range name {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

func parseExternalAgentTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func bearerToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
