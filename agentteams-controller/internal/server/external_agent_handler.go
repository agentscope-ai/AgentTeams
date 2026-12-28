package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	audit "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// A claimed exchange is held for at most this long before another
	// exchange may supersede it. The window covers Matrix provisioning and
	// the team-room join; a controller crash leaves the claim stale rather
	// than blocking the agent forever.
	externalAgentExchangeStaleAfter = 5 * time.Minute
	externalAgentBindingTTL         = 720 * time.Hour
	externalAgentDefaultCodeTTL     = 24
	externalAgentMaxCodeTTL         = 168
	externalAgentRateLimitWindow    = time.Minute
	externalAgentRateLimitMax       = 10
	externalAgentRequestBodyLimit   = 1 << 20
	externalAgentJoinTimeout        = 10 * time.Second
	externalAgentMaxMatrixHandleLen = 64
)

// ExternalAgentHandler implements the externally managed agent join-code
// surface (#1681 Phase 1). An ExternalAgent is a locally hosted agent
// identity (the operator runs the harness on their own machine) that joins
// a team through a one-time join code; the controller never creates a
// container for it.
type ExternalAgentHandler struct {
	client    client.Client
	namespace string
	// store is the EA persistence authority. The constructor wires the
	// CR-backed store; SetExternalAgentStore swaps in the service-backed
	// store (AGENTTEAMS_EXTERNAL_AGENT_BACKEND=service). nil/CR keeps the
	// legacy behavior and all existing handler tests unchanged.
	store          authpkg.ExternalAgentStore
	matrix         matrix.Client
	homeserverURL  string
	appServiceMode bool
	adminUser      string
	auditClient    *audit.Client
	now            func() time.Time
	httpClient     *http.Client
	// taskState is wired by the HTTP server so unbind/revoke can remove task
	// room access and flag in-flight assignments (nil in narrow unit tests).
	taskState TaskStateBackend

	// handleMu serializes the handle-uniqueness check with CR creation.
	// The controller is a single-replica process in both supported
	// deployment modes, and the Matrix provisioning path additionally
	// refuses to reset an existing account it does not already own.
	handleMu sync.Mutex

	rlMu     sync.Mutex
	rlWindow time.Duration
	rlLimit  int
	rlHits   map[string][]time.Time
}

// NewExternalAgentHandler creates the handler. matrixURL is the Matrix
// homeserver base URL (for user-initiated room joins at exchange time).
// adminUser is the homeserver administrator localpart (reserved against
// external-agent handle reuse).
func NewExternalAgentHandler(c client.Client, namespace string, m matrix.Client, matrixURL string, appServiceMode bool, adminUser string, ac *audit.Client) *ExternalAgentHandler {
	return &ExternalAgentHandler{
		client:         c,
		namespace:      namespace,
		store:          authpkg.NewCRExternalAgentStore(c, namespace),
		matrix:         m,
		homeserverURL:  strings.TrimRight(matrixURL, "/"),
		appServiceMode: appServiceMode,
		adminUser:      strings.ToLower(strings.TrimSpace(adminUser)),
		auditClient:    ac,
		now:            time.Now,
		httpClient:     &http.Client{Timeout: externalAgentJoinTimeout},
		rlWindow:       externalAgentRateLimitWindow,
		rlLimit:        externalAgentRateLimitMax,
		rlHits:         make(map[string][]time.Time),
	}
}

// SetExternalAgentStore swaps the EA persistence authority after
// construction. The HTTP server calls it with the shared service-backed store
// when AGENTTEAMS_EXTERNAL_AGENT_BACKEND=service; a nil store restores the
// CR-backed path.
func (h *ExternalAgentHandler) SetExternalAgentStore(store authpkg.ExternalAgentStore) {
	h.store = store
}

// externalAgentStore returns the configured EA store, falling back to the
// CR-backed store for handlers built directly in tests.
func (h *ExternalAgentHandler) externalAgentStore() authpkg.ExternalAgentStore {
	if h.store != nil {
		return h.store
	}
	return authpkg.NewCRExternalAgentStore(h.client, h.namespace)
}

// externalAgentHTTPError carries an API status and client-facing message
// across the optimistic-concurrency retry loops.
type externalAgentHTTPError struct {
	status  int
	message string
}

func (e *externalAgentHTTPError) Error() string { return e.message }

func newExternalAgentHTTPError(status int, message string) error {
	return &externalAgentHTTPError{status: status, message: message}
}

func externalAgentErrorStatus(err error) (int, string, bool) {
	var httpErr *externalAgentHTTPError
	if errors.As(err, &httpErr) {
		return httpErr.status, httpErr.message, true
	}
	return 0, "", false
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
		Name           string   `json:"name"`
		Runtime        string   `json:"runtime,omitempty"`
		Team           string   `json:"team,omitempty"`
		Role           string   `json:"role,omitempty"`
		OwnerHuman     string   `json:"ownerHuman"`
		DelegatedTeams []string `json:"delegatedTeams,omitempty"`
		MatrixHandle   string   `json:"matrixHandle,omitempty"`
		DisplayName    string   `json:"displayName,omitempty"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, externalAgentRequestBodyLimit)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeExternalAgentError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	req.Name = strings.ToLower(strings.TrimSpace(req.Name))
	req.Team = strings.TrimSpace(req.Team)
	if req.Name == "" || len(req.Name) > 32 || !isValidExternalAgentName(req.Name) {
		writeExternalAgentError(w, http.StatusBadRequest, "name must be 1-32 chars of [a-z0-9-]")
		return
	}
	req.Role = strings.ToLower(strings.TrimSpace(req.Role))
	// The CRD/public API slot for the secretary role is "assistant"; accept
	// the canonical role-model spelling "secretary" as an input alias and
	// normalize it to the CR slot. The service records the canonical
	// "secretary" value (the controller<->service store maps it back).
	if req.Role == "secretary" {
		req.Role = v1beta1.ExternalAgentRoleAssistant
	}
	if req.Role == "" {
		writeExternalAgentError(w, http.StatusBadRequest, "role is required (worker or assistant)")
		return
	}
	if req.Role != v1beta1.ExternalAgentRoleWorker && req.Role != v1beta1.ExternalAgentRoleAssistant {
		writeExternalAgentError(w, http.StatusBadRequest, "role must be worker or assistant (secretary)")
		return
	}
	req.MatrixHandle = strings.ToLower(strings.TrimSpace(req.MatrixHandle))
	if req.MatrixHandle == "" {
		req.MatrixHandle = req.Name
	}
	if !isValidMatrixHandle(req.MatrixHandle) {
		writeExternalAgentError(w, http.StatusBadRequest, "matrixHandle must be 1-64 chars of [a-z0-9._-] starting with [a-z0-9]")
		return
	}
	req.OwnerHuman = strings.TrimSpace(req.OwnerHuman)
	// validateOwner resolves and validates ownerHuman as an L1/L2 Human. It
	// is required for an assistant and optional (registrant/audit metadata)
	// for a worker.
	validateOwner := func(required bool) (*v1beta1.Human, bool) {
		if req.OwnerHuman == "" {
			if required {
				writeExternalAgentError(w, http.StatusBadRequest, "ownerHuman is required for role assistant")
				return nil, false
			}
			return nil, true
		}
		var owner v1beta1.Human
		if err := h.client.Get(r.Context(), types.NamespacedName{Name: req.OwnerHuman, Namespace: h.namespace}, &owner); err != nil {
			if apierrors.IsNotFound(err) {
				writeExternalAgentError(w, http.StatusBadRequest, "ownerHuman must reference an existing Human")
				return nil, false
			}
			logger.Error(err, "get external agent owner human", "owner", req.OwnerHuman)
			writeExternalAgentError(w, http.StatusInternalServerError, "owner validation failed")
			return nil, false
		}
		if !owner.DeletionTimestamp.IsZero() {
			writeExternalAgentError(w, http.StatusBadRequest, "ownerHuman is being deleted")
			return nil, false
		}
		if owner.Spec.PermissionLevel != 1 && owner.Spec.PermissionLevel != 2 {
			writeExternalAgentError(w, http.StatusBadRequest, "ownerHuman must be an L1 admin or L2 team human")
			return nil, false
		}
		return &owner, true
	}
	delegated := make([]string, 0, len(req.DelegatedTeams))
	if req.Role == v1beta1.ExternalAgentRoleAssistant {
		owner, ok := validateOwner(true)
		if !ok {
			return
		}
		if len(req.DelegatedTeams) > 64 {
			writeExternalAgentError(w, http.StatusBadRequest, "delegatedTeams must contain at most 64 teams")
			return
		}
		ownerTeams, err := authpkg.HumanAccessibleTeams(r.Context(), h.client, h.namespace, owner)
		if err != nil {
			logger.Error(err, "resolve external agent owner team scope", "owner", req.OwnerHuman)
			writeExternalAgentError(w, http.StatusInternalServerError, "owner scope validation failed")
			return
		}
		ownerTeamSet := make(map[string]struct{}, len(ownerTeams))
		for _, team := range ownerTeams {
			ownerTeamSet[team] = struct{}{}
		}
		seenDelegated := make(map[string]struct{}, len(req.DelegatedTeams))
		for _, team := range req.DelegatedTeams {
			team = strings.TrimSpace(team)
			if team == "" {
				writeExternalAgentError(w, http.StatusBadRequest, "delegatedTeams entries must not be empty")
				return
			}
			if _, ok := ownerTeamSet[team]; !ok {
				writeExternalAgentError(w, http.StatusBadRequest, "delegatedTeams must be a subset of the owner's accessible teams")
				return
			}
			if _, ok := seenDelegated[team]; ok {
				continue
			}
			seenDelegated[team] = struct{}{}
			delegated = append(delegated, team)
		}
	} else {
		// A worker belongs to a Team, not to ownerHuman. The Team must be a
		// "team with a person" (admin or humanMembers). The worker is added to
		// the Team's authoritative externalAgentMembers roster after the agent
		// record is created (joining the team is part of creating the worker).
		if req.Team == "" {
			writeExternalAgentError(w, http.StatusBadRequest, "team is required for role worker")
			return
		}
		var team v1beta1.Team
		if err := h.client.Get(r.Context(), types.NamespacedName{Name: req.Team, Namespace: h.namespace}, &team); err != nil {
			if apierrors.IsNotFound(err) {
				writeExternalAgentError(w, http.StatusBadRequest, "team must reference an existing Team")
				return
			}
			logger.Error(err, "get external worker team", "team", req.Team)
			writeExternalAgentError(w, http.StatusInternalServerError, "team validation failed")
			return
		}
		if !team.DeletionTimestamp.IsZero() {
			writeExternalAgentError(w, http.StatusBadRequest, "team is being deleted")
			return
		}
		if !authpkg.TeamHasHuman(&team) {
			writeExternalAgentError(w, http.StatusBadRequest, "team must have a human admin or humanMembers")
			return
		}
		// ownerHuman is optional registrant metadata for a worker; delegatedTeams
		// never narrows or expands a worker's team scope and is not stored.
		if _, ok := validateOwner(false); !ok {
			return
		}
	}

	obj := &v1beta1.ExternalAgent{
		ObjectMeta: metav1.ObjectMeta{Name: req.Name, Namespace: h.namespace},
		Spec: v1beta1.ExternalAgentSpec{
			Name:           req.Name,
			Type:           v1beta1.ExternalAgentTypeExternal,
			Runtime:        req.Runtime,
			Team:           req.Team,
			Role:           req.Role,
			OwnerHuman:     req.OwnerHuman,
			DelegatedTeams: delegated,
			MatrixHandle:   req.MatrixHandle,
			DisplayName:    req.DisplayName,
		},
		Status: v1beta1.ExternalAgentStatus{Status: v1beta1.ExternalAgentStatusUnbound},
	}

	h.handleMu.Lock()
	conflict, conflictErr := h.matrixHandleConflict(r.Context(), req.MatrixHandle, "")
	var createErr error
	if conflictErr == nil && conflict == "" {
		createErr = h.externalAgentStore().CreateExternalAgent(r.Context(), obj)
	}
	h.handleMu.Unlock()

	if conflictErr != nil {
		logger.Error(conflictErr, "check external agent matrix handle", "name", req.Name)
		writeExternalAgentError(w, http.StatusInternalServerError, "matrix handle validation failed")
		return
	}
	if conflict != "" {
		writeExternalAgentError(w, http.StatusConflict, "matrix handle is already in use")
		return
	}
	if createErr != nil {
		if apierrors.IsAlreadyExists(createErr) {
			writeExternalAgentError(w, http.StatusConflict, "external agent "+req.Name+" already exists")
			return
		}
		logger.Error(createErr, "create external agent", "name", req.Name)
		writeExternalAgentError(w, http.StatusInternalServerError, "create failed")
		return
	}
	if req.Role == v1beta1.ExternalAgentRoleWorker {
		if err := h.addWorkerToTeamRoster(r.Context(), req.Team, req.Name); err != nil {
			// Do not leave an unbound worker without its authoritative team
			// roster entry: roll the just-created record back and fail.
			_ = h.externalAgentStore().DeleteExternalAgent(r.Context(), obj)
			logger.Error(err, "add external worker to team roster", "team", req.Team, "name", req.Name)
			writeExternalAgentError(w, http.StatusInternalServerError, "add worker to team roster failed")
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(externalAgentResponse(obj))
}

// addWorkerToTeamRoster appends a newly created worker to the Team's
// authoritative externalAgentMembers roster. The Team was validated by the
// caller (exists, not deleting, has a human anchor); the update is retried on
// optimistic-concurrency conflicts.
func (h *ExternalAgentHandler) addWorkerToTeamRoster(ctx context.Context, teamName, agentName string) error {
	// CR mode appends to Team.spec.externalAgentMembers (retried on
	// conflicts); service mode appends to res.team_projections.team_json
	// behind the same interface.
	return h.externalAgentStore().AddExternalAgentToTeamRoster(ctx, teamName, agentName)
}

// Roster pruning lives in the ExternalAgentStore (R3-2 P2): the CR
// backend scans Team CRs, the service backend prunes the service-side
// team projections. The handler must not touch Team CRs directly, or
// AGENTTEAMS_EXTERNAL_AGENT_BACKEND=service would double-write rosters.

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

// DeleteExternalAgent handles DELETE /api/v1/agents/{id}. It cleans up the
// Matrix identity and flags assigned tasks before deleting the agent
// through the ExternalAgentStore (CR or service backend). Direct CR
// deletion still relies on this API until an ExternalAgent finalizer is
// added.
func (h *ExternalAgentHandler) DeleteExternalAgent(w http.ResponseWriter, r *http.Request) {
	logger := log.FromContext(r.Context())
	name := r.PathValue("id")
	obj := h.getAgent(r.Context(), name)
	if obj == nil {
		writeExternalAgentError(w, http.StatusNotFound, "external agent not found")
		return
	}
	beforeState := obj.Status.Status
	revokedRooms, warnings := h.revokeMatrixIdentity(r.Context(), obj, "external agent deleted")
	for _, warning := range warnings {
		logger.Info("matrix revocation warning", "agent", name, "warning", warning)
	}
	flaggedTasks := h.flagAssignedTasks(r.Context(), obj, "deleted")
	// Prune roster references before deleting the agent: a dangling
	// externalAgentMembers entry makes the TeamReconciler retry
	// `ExternalAgent "<name>" not found` forever.
	prunedTeams, err := h.externalAgentStore().PruneExternalAgentFromTeamRosters(r.Context(), obj)
	if err != nil {
		logger.Error(err, "prune team rosters for external agent", "agent", name)
		writeExternalAgentError(w, http.StatusInternalServerError, "prune team rosters failed")
		return
	}
	if err := h.externalAgentStore().DeleteExternalAgent(r.Context(), obj); err != nil {
		logger.Error(err, "delete external agent", "agent", name)
		writeExternalAgentError(w, http.StatusInternalServerError, "delete external agent failed")
		return
	}
	who, role := externalAgentAuditCaller(r.Context())
	h.recordAudit(r.Context(), audit.Event{
		Who:        who,
		Role:       role,
		Target:     name,
		TargetTeam: obj.Spec.Team,
		Action:     "external_agent_delete",
		Before:     []string{beforeState},
		After:      []string{"DELETED"},
		Detail: fmt.Sprintf("revokedRooms=%d matrixWarnings=%d flaggedTasks=%d prunedTeams=%d",
			revokedRooms, len(warnings), flaggedTasks, prunedTeams),
	})
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"deleted":      true,
		"agentId":      name,
		"revokedRooms": revokedRooms,
		"flaggedTasks": flaggedTasks,
		"prunedTeams":  prunedTeams,
		"warnings":     len(warnings),
	})
}

// ListExternalAgents handles GET /api/v1/agents. It reads through the
// ExternalAgentStore (R3-2 P2) so AGENTTEAMS_EXTERNAL_AGENT_BACKEND=service
// lists res.external_agents instead of the CRs.
func (h *ExternalAgentHandler) ListExternalAgents(w http.ResponseWriter, r *http.Request) {
	logger := log.FromContext(r.Context())
	itemsList, err := h.externalAgentStore().ListExternalAgents(r.Context())
	if err != nil {
		logger.Error(err, "list external agents")
		writeExternalAgentError(w, http.StatusInternalServerError, "list external agents failed")
		return
	}
	sort.Slice(itemsList, func(i, j int) bool { return itemsList[i].Name < itemsList[j].Name })
	items := make([]map[string]interface{}, 0, len(itemsList))
	for i := range itemsList {
		items = append(items, externalAgentResponse(&itemsList[i]))
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"items": items})
}

// CreateJoinCode handles POST /api/v1/agents/{id}/join-codes.
func (h *ExternalAgentHandler) CreateJoinCode(w http.ResponseWriter, r *http.Request) {
	logger := log.FromContext(r.Context())
	name := r.PathValue("id")
	var req struct {
		TTLHours int `json:"ttlHours"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, externalAgentRequestBodyLimit)
	_ = json.NewDecoder(r.Body).Decode(&req)
	ttlHours := req.TTLHours
	if ttlHours <= 0 {
		ttlHours = externalAgentDefaultCodeTTL
	}
	if ttlHours > externalAgentMaxCodeTTL {
		ttlHours = externalAgentMaxCodeTTL
	}

	var issuedCode, issuedCodeID, issuedExpiresAt string
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj := h.getAgent(r.Context(), name)
		if obj == nil {
			return newExternalAgentHTTPError(http.StatusNotFound, "external agent not found")
		}
		now := h.now()
		valid := 0
		for i := range obj.Spec.JoinCodes {
			jc := &obj.Spec.JoinCodes[i]
			if jc.State == v1beta1.JoinCodeStateIssued && !now.Before(parseExternalAgentTime(jc.ExpiresAt)) {
				jc.State = v1beta1.JoinCodeStateExpired
			}
			if jc.State == v1beta1.JoinCodeStateIssued && now.Before(parseExternalAgentTime(jc.ExpiresAt)) {
				valid++
			}
		}
		if valid >= v1beta1.ExternalAgentMaxJoinCodes {
			return newExternalAgentHTTPError(http.StatusConflict, "agent already has the maximum valid join codes")
		}

		codeID, codeHash, code, mintErr := newJoinCode()
		if mintErr != nil {
			return mintErr
		}
		expiresAt := now.Add(time.Duration(ttlHours) * time.Hour).UTC().Format(time.RFC3339)
		issuedCode = code
		issuedCodeID = codeID
		issuedExpiresAt = expiresAt
		obj.Spec.JoinCodes = append(obj.Spec.JoinCodes, v1beta1.JoinCode{
			CodeID:    codeID,
			CodeHash:  codeHash,
			State:     v1beta1.JoinCodeStateIssued,
			TTLHours:  ttlHours,
			CreatedAt: now.UTC().Format(time.RFC3339),
			ExpiresAt: expiresAt,
		})
		return h.externalAgentStore().UpdateExternalAgent(r.Context(), obj)
	})
	if err != nil {
		if status, msg, ok := externalAgentErrorStatus(err); ok {
			writeExternalAgentError(w, status, msg)
			return
		}
		logger.Error(err, "create join code", "agent", name)
		writeExternalAgentError(w, http.StatusInternalServerError, "create join code failed")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]string{
		"code":      issuedCode,
		"codeId":    issuedCodeID,
		"agentId":   name,
		"state":     v1beta1.JoinCodeStateIssued,
		"expiresAt": issuedExpiresAt,
	})
}

// ListJoinCodes handles GET /api/v1/agents/{id}/join-codes. Plaintext codes
// are never returned; only state and timing.
func (h *ExternalAgentHandler) ListJoinCodes(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("id")
	obj := h.getAgent(r.Context(), name)
	if obj == nil {
		writeExternalAgentError(w, http.StatusNotFound, "external agent not found")
		return
	}
	if err := h.expireJoinCodes(r.Context(), name); err != nil {
		if status, msg, ok := externalAgentErrorStatus(err); ok {
			writeExternalAgentError(w, status, msg)
			return
		}
		log.FromContext(r.Context()).Error(err, "mark expired join codes", "agent", name)
	} else if refreshed := h.getAgent(r.Context(), name); refreshed != nil {
		obj = refreshed
	}
	now := h.now()
	items := make([]map[string]string, 0, len(obj.Spec.JoinCodes))
	for _, jc := range obj.Spec.JoinCodes {
		state := jc.State
		if state == v1beta1.JoinCodeStateIssued && !now.Before(parseExternalAgentTime(jc.ExpiresAt)) {
			state = v1beta1.JoinCodeStateExpired
		}
		item := map[string]string{
			"codeId":     jc.CodeID,
			"state":      state,
			"createdAt":  jc.CreatedAt,
			"expiresAt":  jc.ExpiresAt,
			"consumedAt": jc.ConsumedAt,
			"consumedBy": jc.ConsumedBy,
		}
		if jc.RevokedAt != "" {
			item["revokedAt"] = jc.RevokedAt
		}
		items = append(items, item)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"items": items})
}

// RevokeJoinCode handles POST /api/v1/agents/{id}/join-codes/{codeId}/revoke.
// It invalidates one outstanding join code without touching consumed or
// expired codes; repeating the revoke of an already-revoked code is a no-op.
func (h *ExternalAgentHandler) RevokeJoinCode(w http.ResponseWriter, r *http.Request) {
	logger := log.FromContext(r.Context())
	name := r.PathValue("id")
	codeID := r.PathValue("codeId")
	if codeID == "" {
		writeExternalAgentError(w, http.StatusBadRequest, "codeId is required")
		return
	}
	var revokedAt string
	alreadyRevoked := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj := h.getAgent(r.Context(), name)
		if obj == nil {
			return newExternalAgentHTTPError(http.StatusNotFound, "external agent not found")
		}
		idx := joinCodeIndexByID(obj, codeID)
		if idx < 0 {
			return newExternalAgentHTTPError(http.StatusNotFound, "join code not found")
		}
		jc := &obj.Spec.JoinCodes[idx]
		switch jc.State {
		case v1beta1.JoinCodeStateRevoked:
			revokedAt = jc.RevokedAt
			alreadyRevoked = true
			return nil
		case v1beta1.JoinCodeStateIssued:
			if !h.now().Before(parseExternalAgentTime(jc.ExpiresAt)) {
				jc.State = v1beta1.JoinCodeStateExpired
				if err := h.externalAgentStore().UpdateExternalAgent(r.Context(), obj); err != nil {
					return err
				}
				return newExternalAgentHTTPError(http.StatusGone, "join code expired")
			}
			jc.State = v1beta1.JoinCodeStateRevoked
			jc.RevokedAt = h.now().UTC().Format(time.RFC3339)
			revokedAt = jc.RevokedAt
		default:
			return newExternalAgentHTTPError(http.StatusConflict, "join code is not active")
		}
		return h.externalAgentStore().UpdateExternalAgent(r.Context(), obj)
	})
	if err != nil {
		if status, msg, ok := externalAgentErrorStatus(err); ok {
			writeExternalAgentError(w, status, msg)
			return
		}
		logger.Error(err, "revoke join code", "agent", name, "codeId", codeID)
		writeExternalAgentError(w, http.StatusInternalServerError, "revoke join code failed")
		return
	}
	if !alreadyRevoked {
		who, role := externalAgentAuditCaller(r.Context())
		h.recordAudit(r.Context(), audit.Event{
			Who:    who,
			Role:   role,
			Target: name,
			Action: "external_agent_join_code_revoke",
			After:  []string{v1beta1.JoinCodeStateRevoked},
			Detail: "result=revoked",
		})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"state":     v1beta1.JoinCodeStateRevoked,
		"agentId":   name,
		"codeId":    codeID,
		"revokedAt": revokedAt,
	})
}

// UnbindAgent handles POST /api/v1/agents/{id}/unbind (admin side of
// revocation; the identity is kept and may mint new codes). It revokes the
// Matrix credentials and room memberships of the current binding and
// invalidates every outstanding join code.
func (h *ExternalAgentHandler) UnbindAgent(w http.ResponseWriter, r *http.Request) {
	logger := log.FromContext(r.Context())
	name := r.PathValue("id")
	obj := h.getAgent(r.Context(), name)
	if obj == nil {
		writeExternalAgentError(w, http.StatusNotFound, "external agent not found")
		return
	}
	beforeState := obj.Status.Status
	revokedRooms, warnings := h.revokeMatrixIdentity(r.Context(), obj, "external agent unbound")
	for _, warning := range warnings {
		logger.Info("matrix revocation warning", "agent", name, "warning", warning)
	}

	revokedCodes := 0
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur := h.getAgent(r.Context(), name)
		if cur == nil {
			return newExternalAgentHTTPError(http.StatusNotFound, "external agent not found")
		}
		now := h.now()
		revokedCodes = 0
		for i := range cur.Spec.JoinCodes {
			jc := &cur.Spec.JoinCodes[i]
			if jc.State != v1beta1.JoinCodeStateIssued {
				continue
			}
			if !now.Before(parseExternalAgentTime(jc.ExpiresAt)) {
				jc.State = v1beta1.JoinCodeStateExpired
				continue
			}
			jc.State = v1beta1.JoinCodeStateRevoked
			jc.RevokedAt = now.UTC().Format(time.RFC3339)
			revokedCodes++
		}
		clearExternalAgentExchangeClaim(cur)
		cur.Status.Status = v1beta1.ExternalAgentStatusUnbound
		cur.Status.BindingTokenHash = ""
		cur.Status.RoomIDs = nil
		cur.Status.BindingExpiresAt = ""
		cur.Status.BoundAt = ""
		return h.externalAgentStore().UpdateExternalAgent(r.Context(), cur)
	})
	if err != nil {
		if status, msg, ok := externalAgentErrorStatus(err); ok {
			writeExternalAgentError(w, status, msg)
			return
		}
		logger.Error(err, "unbind external agent", "agent", name)
		writeExternalAgentError(w, http.StatusInternalServerError, "unbind failed")
		return
	}
	flaggedTasks := h.flagAssignedTasks(r.Context(), obj, "unbound")
	who, role := externalAgentAuditCaller(r.Context())
	h.recordAudit(r.Context(), audit.Event{
		Who:        who,
		Role:       role,
		Target:     name,
		TargetTeam: obj.Spec.Team,
		Action:     "external_agent_unbind",
		Before:     []string{beforeState},
		After:      []string{v1beta1.ExternalAgentStatusUnbound},
		Detail: fmt.Sprintf("revokedJoinCodes=%d revokedRooms=%d matrixWarnings=%d flaggedTasks=%d",
			revokedCodes, revokedRooms, len(warnings), flaggedTasks),
	})
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"state":              "UNBOUND",
		"agentId":            name,
		"revokedJoinCodes":   revokedCodes,
		"matrixRevokedRooms": revokedRooms,
		"flaggedTasks":       flaggedTasks,
		"warnings":           len(warnings),
	})
}

// ExchangeJoin handles POST /api/v1/join. The join code itself is the
// credential (no pre-auth); a per-IP rate limit bounds enumeration.
func (h *ExternalAgentHandler) ExchangeJoin(w http.ResponseWriter, r *http.Request) {
	logger := log.FromContext(r.Context())
	ctx := r.Context()

	if !h.allowJoinAttempt(clientIP(r), h.now()) {
		h.auditExchangeDenied(ctx, "", "", "", "rate_limited")
		writeExternalAgentError(w, http.StatusTooManyRequests, "too many join attempts, retry later")
		return
	}

	var req struct {
		Code string `json:"code"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, externalAgentRequestBodyLimit)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Code) == "" {
		writeExternalAgentError(w, http.StatusBadRequest, "field code is required")
		return
	}
	code := strings.TrimSpace(req.Code)
	codeHash := sha256Hex(code)
	hashPrefix := shortHash(codeHash)

	items, err := h.externalAgentStore().ListExternalAgents(ctx)
	if err != nil {
		logger.Error(err, "list external agents for join")
		writeExternalAgentError(w, http.StatusInternalServerError, "lookup failed")
		return
	}
	var target *v1beta1.ExternalAgent
	for i := range items {
		if stateIndex(&items[i], codeHash) >= 0 {
			target = &items[i]
			break
		}
	}
	if target == nil {
		h.auditExchangeDenied(ctx, "", "", hashPrefix, "code_not_found")
		writeExternalAgentError(w, http.StatusNotFound, "join code not found or already used")
		return
	}

	// Re-check handle ownership before consuming the code. A handle that
	// now belongs to another identity must not be provisioned/recovered
	// through this agent (a collision in the Matrix namespace).
	h.handleMu.Lock()
	conflict, conflictErr := h.matrixHandleConflict(ctx, target.Spec.MatrixHandle, target.Name)
	h.handleMu.Unlock()
	if conflictErr != nil {
		logger.Error(conflictErr, "check external agent matrix handle at exchange", "agent", target.Name)
		h.auditExchangeDenied(ctx, target.Name, target.Spec.Team, hashPrefix, "handle_check_failed")
		writeExternalAgentError(w, http.StatusInternalServerError, "join failed")
		return
	}
	if conflict != "" {
		h.auditExchangeDenied(ctx, target.Name, target.Spec.Team, hashPrefix, "handle_conflict")
		writeExternalAgentError(w, http.StatusConflict, "matrix handle is already in use")
		return
	}

	claimed, err := h.claimExchange(ctx, target.Name, codeHash)
	if err != nil {
		status, msg, ok := externalAgentErrorStatus(err)
		if !ok {
			logger.Error(err, "claim join code", "agent", target.Name)
			status, msg = http.StatusInternalServerError, "join failed"
		}
		h.auditExchangeDenied(ctx, target.Name, target.Spec.Team, hashPrefix, exchangeFailureResult(status))
		writeExternalAgentError(w, status, msg)
		return
	}
	claimCodeID := claimed.Status.ExchangeCodeID

	creds, err := h.provisionMatrixUser(ctx, claimed)
	if err != nil {
		logger.Error(err, "ensure matrix user", "agent", claimed.Name)
		if rollbackErr := h.rollbackExchange(ctx, claimed.Name, claimCodeID, ""); rollbackErr != nil {
			logger.Error(rollbackErr, "rollback join claim", "agent", claimed.Name)
		}
		h.auditExchangeDenied(ctx, claimed.Name, claimed.Spec.Team, hashPrefix, "provisioning_failed")
		writeExternalAgentError(w, http.StatusInternalServerError, "matrix account provisioning failed")
		return
	}

	rooms := []string{}
	// The authoritative room set is role-derived: for an assistant, every
	// team the owner Human currently belongs to (narrowed by delegatedTeams);
	// for a worker, its authoritative Team (roster and human anchor
	// validated). Invite the agent, then join with its own access token
	// (team rooms are invite-only).
	teamNames, scopeErr := h.externalAgentStore().ExternalAgentTeamScope(ctx, claimed)
	if scopeErr != nil {
		logger.Info("external agent owner team scope unavailable; no team rooms joined", "agent", claimed.Name, "err", scopeErr)
		teamNames = nil
	}
	seenRooms := map[string]bool{}
	for _, teamName := range teamNames {
		team := &v1beta1.Team{}
		if gerr := h.client.Get(ctx, types.NamespacedName{Namespace: h.namespace, Name: teamName}, team); gerr != nil {
			logger.Info("team not found for external agent; skipping room join", "agent", claimed.Name, "team", teamName)
			continue
		}
		roomID := team.Status.TeamRoomID
		if roomID == "" || seenRooms[roomID] {
			continue
		}
		seenRooms[roomID] = true
		if ierr := h.matrix.InviteToRoom(ctx, roomID, creds.UserID); ierr != nil {
			logger.Error(ierr, "invite external agent to team room", "agent", claimed.Name, "room", roomID)
		}
		if jerr := h.joinRoomAsUser(ctx, creds.AccessToken, roomID); jerr != nil {
			logger.Error(jerr, "join team room as external agent", "agent", claimed.Name, "room", roomID)
		} else {
			rooms = append(rooms, roomID)
		}
	}
	sort.Strings(rooms)

	token, err := newBindingToken()
	if err != nil {
		if rollbackErr := h.rollbackExchange(ctx, claimed.Name, claimCodeID, creds.UserID); rollbackErr != nil {
			logger.Error(rollbackErr, "rollback join claim", "agent", claimed.Name)
		}
		h.auditExchangeDenied(ctx, claimed.Name, claimed.Spec.Team, hashPrefix, "binding_token_failed")
		writeExternalAgentError(w, http.StatusInternalServerError, "binding token generation failed")
		return
	}
	bindingExpiry := h.now().Add(externalAgentBindingTTL).UTC().Format(time.RFC3339)
	err = h.persistBinding(ctx, claimed.Name, claimCodeID, creds.UserID, token, bindingExpiry, rooms)
	if err != nil {
		if errors.Is(err, errExchangeSuperseded) {
			if _, warnings := h.revokeMatrixUser(ctx, creds.UserID, rooms, "exchange superseded"); len(warnings) > 0 {
				logger.Info("revocation warnings for superseded exchange", "agent", claimed.Name, "warnings", warnings)
			}
			h.auditExchangeDenied(ctx, claimed.Name, claimed.Spec.Team, hashPrefix, "superseded")
			writeExternalAgentError(w, http.StatusConflict, "exchange superseded; request a new join code")
			return
		}
		logger.Error(err, "store binding state", "agent", claimed.Name)
		if rollbackErr := h.rollbackExchange(ctx, claimed.Name, claimCodeID, creds.UserID); rollbackErr != nil {
			logger.Error(rollbackErr, "rollback join claim", "agent", claimed.Name)
		}
		h.auditExchangeDenied(ctx, claimed.Name, claimed.Spec.Team, hashPrefix, "persistence_failed")
		writeExternalAgentError(w, http.StatusInternalServerError, "binding persistence failed")
		return
	}

	h.recordAudit(ctx, audit.Event{
		Who:        "join-code",
		Role:       "anonymous",
		Target:     claimed.Name,
		TargetTeam: claimed.Spec.Team,
		Action:     "external_agent_exchange",
		Before:     []string{v1beta1.JoinCodeStateIssued},
		After:      []string{v1beta1.JoinCodeStateConsumed, v1beta1.ExternalAgentStatusBound},
		Detail:     fmt.Sprintf("codeHashPrefix=%s result=bound rooms=%d", hashPrefix, len(rooms)),
	})

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"bindingToken": token,
		"agent":        externalAgentSummary(claimed.Spec),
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
	teams, _ := h.externalAgentStore().ExternalAgentTeamScope(r.Context(), agent)
	if teams == nil {
		teams = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"agent":      externalAgentSummary(agent.Spec),
		"team":       agent.Spec.Team,
		"teams":      teams,
		"role":       agent.Spec.EffectiveRole(),
		"boundAt":    agent.Status.BoundAt,
		"lastSeenAt": agent.Status.LastSeenAt,
		"expiresAt":  agent.Status.BindingExpiresAt,
	})
}

// RevokeJoin handles POST /api/v1/join/revoke with the binding token of the
// agent revoking itself. The identity is preserved and may be re-bound with
// a new join code.
func (h *ExternalAgentHandler) RevokeJoin(w http.ResponseWriter, r *http.Request) {
	logger := log.FromContext(r.Context())
	token := bearerToken(r)
	if token == "" {
		writeExternalAgentError(w, http.StatusUnauthorized, "missing binding token")
		return
	}
	tokenHash := sha256Hex(token)
	agent := h.findAgentByBindingToken(r.Context(), tokenHash)
	if agent == nil {
		writeExternalAgentError(w, http.StatusUnauthorized, "binding token invalid")
		return
	}
	beforeState := agent.Status.Status
	revokedRooms, warnings := h.revokeMatrixIdentity(r.Context(), agent, "external agent revoked")
	for _, warning := range warnings {
		logger.Info("matrix revocation warning", "agent", agent.Name, "warning", warning)
	}
	revokedAt := h.now().UTC().Format(time.RFC3339)
	revokedCodes := 0
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur := h.getAgent(r.Context(), agent.Name)
		if cur == nil {
			return newExternalAgentHTTPError(http.StatusNotFound, "external agent not found")
		}
		if cur.Status.BindingTokenHash != tokenHash || cur.Status.Status != v1beta1.ExternalAgentStatusBound {
			return newExternalAgentHTTPError(http.StatusUnauthorized, "binding token invalid")
		}
		now := h.now()
		revokedCodes = 0
		for i := range cur.Spec.JoinCodes {
			jc := &cur.Spec.JoinCodes[i]
			if jc.State != v1beta1.JoinCodeStateIssued {
				continue
			}
			if !now.Before(parseExternalAgentTime(jc.ExpiresAt)) {
				jc.State = v1beta1.JoinCodeStateExpired
				continue
			}
			jc.State = v1beta1.JoinCodeStateRevoked
			jc.RevokedAt = now.UTC().Format(time.RFC3339)
			revokedCodes++
		}
		clearExternalAgentExchangeClaim(cur)
		cur.Status.Status = v1beta1.ExternalAgentStatusRevoked
		cur.Status.BindingTokenHash = ""
		cur.Status.RoomIDs = nil
		cur.Status.BindingExpiresAt = ""
		cur.Status.BoundAt = ""
		return h.externalAgentStore().UpdateExternalAgent(r.Context(), cur)
	})
	if err != nil {
		if status, msg, ok := externalAgentErrorStatus(err); ok {
			writeExternalAgentError(w, status, msg)
			return
		}
		logger.Error(err, "revoke binding", "agent", agent.Name)
		writeExternalAgentError(w, http.StatusInternalServerError, "revoke failed")
		return
	}
	flaggedTasks := h.flagAssignedTasks(r.Context(), agent, "revoked")
	h.recordAudit(r.Context(), audit.Event{
		Who:        agent.Name,
		Role:       "external",
		OnBehalfOf: agent.Spec.OwnerHuman,
		Target:     agent.Name,
		TargetTeam: agent.Spec.Team,
		Action:     "external_agent_revoke",
		Before:     []string{beforeState},
		After:      []string{v1beta1.ExternalAgentStatusRevoked},
		Detail: fmt.Sprintf("revokedJoinCodes=%d revokedRooms=%d matrixWarnings=%d flaggedTasks=%d",
			revokedCodes, revokedRooms, len(warnings), flaggedTasks),
	})
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"state": "REVOKED", "revokedAt": revokedAt, "flaggedTasks": flaggedTasks})
}

// --- helpers ---

var errExchangeSuperseded = errors.New("exchange superseded")

func (h *ExternalAgentHandler) recordAudit(ctx context.Context, ev audit.Event) {
	if h.auditClient == nil {
		return
	}
	h.auditClient.Record(ctx, ev)
}

func externalAgentAuditCaller(ctx context.Context) (string, string) {
	if caller := authpkg.CallerFromContext(ctx); caller != nil {
		return caller.Username, caller.Role
	}
	return "unknown", "unknown"
}

func (h *ExternalAgentHandler) auditExchangeDenied(ctx context.Context, agent, team, hashPrefix, result string) {
	h.recordAudit(ctx, audit.Event{
		Who:        "join-code",
		Role:       "anonymous",
		Target:     agent,
		TargetTeam: team,
		Action:     "external_agent_exchange_denied",
		Detail:     fmt.Sprintf("codeHashPrefix=%s result=%s", hashPrefix, result),
	})
}

func exchangeFailureResult(status int) string {
	switch status {
	case http.StatusNotFound:
		return "code_not_found_or_used"
	case http.StatusGone:
		return "code_expired"
	case http.StatusLocked:
		return "code_revoked"
	case http.StatusConflict:
		return "exchange_conflict"
	default:
		return "claim_failed"
	}
}

func (h *ExternalAgentHandler) getAgent(ctx context.Context, name string) *v1beta1.ExternalAgent {
	obj, err := h.externalAgentStore().GetExternalAgent(ctx, name)
	if err != nil {
		return nil
	}
	return obj
}

func (h *ExternalAgentHandler) findAgentByBindingToken(ctx context.Context, hash string) *v1beta1.ExternalAgent {
	agent, err := h.externalAgentStore().FindExternalAgentByBindingToken(ctx, hash)
	if err != nil || agent == nil || agent.Status.Status != v1beta1.ExternalAgentStatusBound {
		return nil
	}
	return agent
}

// matrixHandleConflict reports which controller-managed identity already
// owns a Matrix localpart, or "" when the handle is free. self is the
// ExternalAgent being created/checked (excluded from the scan).
func (h *ExternalAgentHandler) matrixHandleConflict(ctx context.Context, handle, self string) (string, error) {
	handle = strings.ToLower(strings.TrimSpace(handle))
	if handle == "manager" {
		return "manager", nil
	}
	if h.adminUser != "" && handle == h.adminUser {
		return h.adminUser, nil
	}
	agents, err := h.externalAgentStore().ListExternalAgents(ctx)
	if err != nil {
		return "", err
	}
	for i := range agents {
		a := &agents[i]
		if a.Name == self {
			continue
		}
		if strings.EqualFold(a.Spec.MatrixHandle, handle) || matrixLocalpartFromUserID(a.Status.MatrixUserID) == handle {
			return "external agent " + a.Name, nil
		}
	}
	humans := &v1beta1.HumanList{}
	if err := h.client.List(ctx, humans, client.InNamespace(h.namespace)); err != nil {
		return "", err
	}
	for i := range humans.Items {
		human := &humans.Items[i]
		if strings.EqualFold(human.Spec.EffectiveUsername(human.Name), handle) || matrixLocalpartFromUserID(human.Status.MatrixUserID) == handle {
			return "human " + human.Name, nil
		}
	}
	workers := &v1beta1.WorkerList{}
	if err := h.client.List(ctx, workers, client.InNamespace(h.namespace)); err != nil {
		return "", err
	}
	for i := range workers.Items {
		worker := &workers.Items[i]
		if strings.EqualFold(worker.Spec.EffectiveWorkerName(worker.Name), handle) || matrixLocalpartFromUserID(worker.Status.MatrixUserID) == handle {
			return "worker " + worker.Name, nil
		}
	}
	return "", nil
}

func (h *ExternalAgentHandler) expireJoinCodes(ctx context.Context, name string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj := h.getAgent(ctx, name)
		if obj == nil {
			return newExternalAgentHTTPError(http.StatusNotFound, "external agent not found")
		}
		now := h.now()
		changed := false
		for i := range obj.Spec.JoinCodes {
			jc := &obj.Spec.JoinCodes[i]
			if jc.State == v1beta1.JoinCodeStateIssued && !now.Before(parseExternalAgentTime(jc.ExpiresAt)) {
				jc.State = v1beta1.JoinCodeStateExpired
				changed = true
			}
		}
		if !changed {
			return nil
		}
		return h.externalAgentStore().UpdateExternalAgent(ctx, obj)
	})
}

// claimExchange atomically consumes the join code and records an in-flight
// exchange claim on the agent. It runs before Matrix provisioning so two
// concurrent exchanges can never both provision/bind the same identity: one
// code only wins once, and the pending marker blocks a second code for the
// same agent until the attempt finishes or goes stale.
func (h *ExternalAgentHandler) claimExchange(ctx context.Context, agentName, codeHash string) (*v1beta1.ExternalAgent, error) {
	var claimed *v1beta1.ExternalAgent
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj := h.getAgent(ctx, agentName)
		if obj == nil {
			return newExternalAgentHTTPError(http.StatusNotFound, "external agent not found")
		}
		idx := stateIndex(obj, codeHash)
		if idx < 0 {
			return newExternalAgentHTTPError(http.StatusNotFound, "join code not found or already used")
		}
		now := h.now()
		jc := &obj.Spec.JoinCodes[idx]
		switch jc.State {
		case v1beta1.JoinCodeStateIssued:
			if !now.Before(parseExternalAgentTime(jc.ExpiresAt)) {
				jc.State = v1beta1.JoinCodeStateExpired
				if err := h.externalAgentStore().UpdateExternalAgent(ctx, obj); err != nil {
					return err
				}
				return newExternalAgentHTTPError(http.StatusGone, "join code expired")
			}
		case v1beta1.JoinCodeStateExpired:
			return newExternalAgentHTTPError(http.StatusGone, "join code expired")
		case v1beta1.JoinCodeStateRevoked:
			return newExternalAgentHTTPError(http.StatusLocked, "join code revoked")
		case v1beta1.JoinCodeStateConsumed:
			return newExternalAgentHTTPError(http.StatusNotFound, "join code not found or already used")
		default:
			return newExternalAgentHTTPError(http.StatusNotFound, "join code not found or already used")
		}
		if obj.Status.ExchangeCodeID != "" {
			started := parseExternalAgentTime(obj.Status.ExchangeStartedAt)
			if started.IsZero() || now.Before(started.Add(externalAgentExchangeStaleAfter)) {
				return newExternalAgentHTTPError(http.StatusConflict, "an exchange is already in progress for this agent")
			}
		}
		if bindingActive(obj, now) {
			return newExternalAgentHTTPError(http.StatusConflict, "agent is already bound; unbind or revoke before re-binding")
		}

		jc.State = v1beta1.JoinCodeStateConsumed
		jc.ConsumedAt = now.UTC().Format(time.RFC3339)
		jc.ConsumedBy = h.expectedMatrixUserID(obj.Spec.MatrixHandle)
		obj.Status.ExchangeCodeID = jc.CodeID
		obj.Status.ExchangeStartedAt = now.UTC().Format(time.RFC3339)
		if err := h.externalAgentStore().UpdateExternalAgent(ctx, obj); err != nil {
			return err
		}
		claimed = obj.DeepCopy()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// persistBinding writes the final binding state, but only while this
// exchange still owns the pending claim. If an admin unbound/revoked the
// agent (or another exchange superseded it) mid-flight, the write is
// refused so a stale provisioning attempt can never re-bind the identity.
func (h *ExternalAgentHandler) persistBinding(ctx context.Context, agentName, codeID, userID, token, bindingExpiry string, rooms []string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj := h.getAgent(ctx, agentName)
		if obj == nil {
			return newExternalAgentHTTPError(http.StatusNotFound, "external agent not found")
		}
		if obj.Status.ExchangeCodeID != codeID {
			return errExchangeSuperseded
		}
		idx := joinCodeIndexByID(obj, codeID)
		if idx < 0 || obj.Spec.JoinCodes[idx].State != v1beta1.JoinCodeStateConsumed {
			return errExchangeSuperseded
		}
		obj.Status.Status = v1beta1.ExternalAgentStatusBound
		obj.Status.MatrixUserID = userID
		obj.Status.BindingTokenHash = sha256Hex(token)
		obj.Status.BoundAt = h.now().UTC().Format(time.RFC3339)
		obj.Status.BindingExpiresAt = bindingExpiry
		obj.Status.RoomIDs = rooms
		clearExternalAgentExchangeClaim(obj)
		return h.externalAgentStore().UpdateExternalAgent(ctx, obj)
	})
}

// rollbackExchange returns a claimed code to ISSUED after a failed attempt
// so the operator can retry the same code (unless the attempt actually
// started a Matrix account: then let the retry reuse that owned account).
// If another exchange superseded the claim, the rollback is a no-op.
func (h *ExternalAgentHandler) rollbackExchange(ctx context.Context, agentName, codeID, userID string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj := h.getAgent(ctx, agentName)
		if obj == nil || obj.Status.ExchangeCodeID != codeID {
			return nil
		}
		idx := joinCodeIndexByID(obj, codeID)
		if idx >= 0 && obj.Spec.JoinCodes[idx].State == v1beta1.JoinCodeStateConsumed {
			if h.now().Before(parseExternalAgentTime(obj.Spec.JoinCodes[idx].ExpiresAt)) {
				obj.Spec.JoinCodes[idx].State = v1beta1.JoinCodeStateIssued
				obj.Spec.JoinCodes[idx].ConsumedAt = ""
				obj.Spec.JoinCodes[idx].ConsumedBy = ""
			} else {
				obj.Spec.JoinCodes[idx].State = v1beta1.JoinCodeStateExpired
			}
		}
		clearExternalAgentExchangeClaim(obj)
		if userID != "" {
			obj.Status.MatrixUserID = userID
		}
		return h.externalAgentStore().UpdateExternalAgent(ctx, obj)
	})
}

func (h *ExternalAgentHandler) provisionMatrixUser(ctx context.Context, agent *v1beta1.ExternalAgent) (*matrix.UserCredentials, error) {
	if h.matrix == nil {
		return nil, fmt.Errorf("matrix client is not configured")
	}
	handle := strings.ToLower(strings.TrimSpace(agent.Spec.MatrixHandle))
	if handle == "" {
		handle = agent.Name
	}
	var creds *matrix.UserCredentials
	var err error
	if h.appServiceMode {
		creds, err = h.matrix.EnsureAppServiceUser(ctx, handle)
	} else {
		// An ExternalAgent that already owned a Matrix account (re-bind after
		// unbind/revoke, or retry after a failed exchange) may reset its own
		// account. A first-time bind must never reset an account it does not
		// prove ownership of: that closes the handle-collision takeover path.
		creds, err = h.matrix.EnsureUser(ctx, matrix.EnsureUserRequest{
			Username:             handle,
			PreventPasswordReset: agent.Status.MatrixUserID == "",
		})
	}
	if err != nil {
		return nil, err
	}
	if creds == nil {
		return nil, fmt.Errorf("matrix provisioning returned no credentials")
	}
	if creds.UserID == "" {
		creds.UserID = h.matrix.UserID(handle)
	}
	return creds, nil
}

// revokeMatrixIdentity revokes the Matrix credentials of the agent's
// current binding and removes it from the rooms recorded on the status.
// The identity/account is kept (re-bind reuses it); unbinding/revoking an
// agent that has never bound is a no-op.
func (h *ExternalAgentHandler) revokeMatrixIdentity(ctx context.Context, agent *v1beta1.ExternalAgent, reason string) (int, []string) {
	if agent == nil || agent.Status.MatrixUserID == "" {
		return 0, nil
	}
	rooms := append([]string(nil), agent.Status.RoomIDs...)
	if extra := h.assignedTaskRooms(ctx, agent); len(extra) > 0 {
		rooms = append(rooms, extra...)
	}
	return h.revokeMatrixUser(ctx, agent.Status.MatrixUserID, rooms, reason)
}

func (h *ExternalAgentHandler) revokeMatrixUser(ctx context.Context, userID string, roomIDs []string, reason string) (int, []string) {
	if h.matrix == nil || userID == "" {
		return 0, nil
	}
	logger := log.FromContext(ctx)
	revokedRooms := 0
	var warnings []string
	for _, roomID := range roomIDs {
		if roomID == "" {
			continue
		}
		if err := h.matrix.KickFromRoom(ctx, roomID, userID, reason); err != nil {
			// The admin account may not be in TeamAdmin-owned rooms; the
			// Tuwunel admin bot's force-leave is the fallback.
			cmd := fmt.Sprintf("!admin users force-leave-room %s %s", userID, roomID)
			if forceErr := h.matrix.AdminCommand(ctx, cmd); forceErr != nil {
				logger.Error(forceErr, "force-leave failed during external-agent revocation", "user", userID, "room", roomID)
				warnings = append(warnings, "room membership revocation failed")
				continue
			}
		}
		revokedRooms++
	}
	password, err := newRandomSecret(24)
	if err != nil {
		warnings = append(warnings, "credential rotation skipped")
	} else {
		// reset-password without --no-logout-devices rotates the password
		// and logs out all devices, so the previously issued access token
		// stops working as well (Tuwunel logs out by default).
		cmd := fmt.Sprintf("!admin users reset-password %s %s", userID, password)
		if err := h.matrix.AdminCommand(ctx, cmd); err != nil {
			logger.Error(err, "credential rotation failed during external-agent revocation", "user", userID)
			warnings = append(warnings, "credential rotation failed")
		}
	}
	h.matrix.InvalidateUserToken(userID)
	return revokedRooms, warnings
}

func (h *ExternalAgentHandler) expectedMatrixUserID(handle string) string {
	if h.matrix == nil {
		return ""
	}
	return h.matrix.UserID(handle)
}

func (h *ExternalAgentHandler) touchLastSeen(ctx context.Context, name string) {
	_ = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj := h.getAgent(ctx, name)
		if obj == nil {
			return nil
		}
		obj.Status.LastSeenAt = h.now().UTC().Format(time.RFC3339)
		return h.externalAgentStore().UpdateExternalAgent(ctx, obj)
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
	httpClient := h.httpClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: externalAgentJoinTimeout}
	}
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("matrix join %s returned %d", roomID, resp.StatusCode)
	}
	return nil
}

// allowJoinAttempt is the per-IP join rate limiter. Entries older than the
// window are dropped on every call, and stale buckets are pruned when the
// map grows, so the in-memory state stays bounded.
func (h *ExternalAgentHandler) allowJoinAttempt(ip string, now time.Time) bool {
	h.rlMu.Lock()
	defer h.rlMu.Unlock()
	cutoff := now.Add(-h.rlWindow)
	recent := make([]time.Time, 0, len(h.rlHits[ip])+1)
	for _, ts := range h.rlHits[ip] {
		if ts.After(cutoff) {
			recent = append(recent, ts)
		}
	}
	if len(recent) >= h.rlLimit {
		h.rlHits[ip] = recent
		return false
	}
	h.rlHits[ip] = append(recent, now)
	if len(h.rlHits) > 1024 {
		for key, hits := range h.rlHits {
			alive := false
			for _, ts := range hits {
				if ts.After(cutoff) {
					alive = true
					break
				}
			}
			if !alive {
				delete(h.rlHits, key)
			}
		}
	}
	return true
}

func bindingActive(agent *v1beta1.ExternalAgent, now time.Time) bool {
	if agent.Status.Status != v1beta1.ExternalAgentStatusBound {
		return false
	}
	if agent.Status.BindingExpiresAt == "" {
		return true
	}
	expires := parseExternalAgentTime(agent.Status.BindingExpiresAt)
	if expires.IsZero() {
		return true
	}
	return now.Before(expires)
}

func clearExternalAgentExchangeClaim(agent *v1beta1.ExternalAgent) {
	agent.Status.ExchangeCodeID = ""
	agent.Status.ExchangeStartedAt = ""
}

func joinCodeIndexByID(agent *v1beta1.ExternalAgent, codeID string) int {
	for i := range agent.Spec.JoinCodes {
		if agent.Spec.JoinCodes[i].CodeID == codeID {
			return i
		}
	}
	return -1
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
		"id":             obj.Name,
		"name":           obj.Spec.Name,
		"type":           obj.Spec.Type,
		"runtime":        obj.Spec.Runtime,
		"team":           obj.Spec.Team,
		"role":           obj.Spec.Role,
		"ownerHuman":     obj.Spec.OwnerHuman,
		"delegatedTeams": obj.Spec.DelegatedTeams,
		"matrixHandle":   obj.Spec.MatrixHandle,
		"displayName":    obj.Spec.DisplayName,
		"status":         obj.Status.Status,
		"matrixUserId":   obj.Status.MatrixUserID,
		"createdAt":      obj.CreationTimestamp.UTC().Format(time.RFC3339),
	}
}

func externalAgentSummary(spec v1beta1.ExternalAgentSpec) map[string]string {
	return map[string]string{
		"id":         spec.Name,
		"name":       spec.Name,
		"team":       spec.Team,
		"role":       spec.Role,
		"ownerHuman": spec.OwnerHuman,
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

func newRandomSecret(bytesLen int) (string, error) {
	b := make([]byte, bytesLen)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func shortHash(hash string) string {
	if len(hash) <= 8 {
		return hash
	}
	return hash[:8]
}

func isValidExternalAgentName(name string) bool {
	for _, c := range name {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

func isValidMatrixHandle(handle string) bool {
	if handle == "" || len(handle) > externalAgentMaxMatrixHandleLen {
		return false
	}
	for i, c := range handle {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			continue
		}
		if i > 0 && (c == '.' || c == '_' || c == '-') {
			continue
		}
		return false
	}
	return true
}

func matrixLocalpartFromUserID(userID string) string {
	if !strings.HasPrefix(userID, "@") {
		return ""
	}
	rest := userID[1:]
	if i := strings.IndexByte(rest, ':'); i > 0 {
		return strings.ToLower(rest[:i])
	}
	return ""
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
