package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const chatContextPath = "/api/v1/chat/context"

type chatContextHandler struct {
	usageSource func(context.Context) (langfuseQuery, error)
	deps        ServerDeps
	members     func(context.Context, string, string) ([]matrix.RoomMember, error)
	token       func(context.Context, string, string) (string, error)
	http        *http.Client
}

func newChatContextHandler(deps ServerDeps) *chatContextHandler {
	h := &chatContextHandler{deps: deps, http: &http.Client{Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	if deps.MatrixClient != nil {
		h.members = deps.MatrixClient.ListRoomMembersWithToken
	}
	if deps.Provisioner != nil {
		h.token = deps.Provisioner.AgentMatrixToken
	}
	return h
}

// Keep the public response independent of native session identifiers and content.
type contextUsage struct {
	Status   string `json:"status"`
	Used     *int64 `json:"used_tokens,omitempty"`
	Window   *int64 `json:"window_tokens,omitempty"`
	RunID    string `json:"run_id,omitempty"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

type contextAgent struct{ kind, name, host, port string }

var errContextWorkerSleeping = errors.New("context worker sleeping")

func (h *chatContextHandler) resolve(ctx context.Context, caller *auth.CallerIdentity, id string) (contextAgent, error) {
	return h.resolveAgent(ctx, id, caller.Role == auth.RoleAdmin, caller)
}
func (h *chatContextHandler) resolveAgent(ctx context.Context, id string, includeManager bool, caller *auth.CallerIdentity) (contextAgent, error) {
	var a contextAgent
	var sleeping bool
	reader := h.deps.APIReader
	if reader == nil {
		reader = h.deps.Client
	}
	ns := client.InNamespace(h.deps.Namespace)
	// The Matrix localpart can differ from the Worker CR name. Never use
	// client-supplied names to construct an internal host or credential key.
	if includeManager {
		var managers v1.ManagerList
		if err := reader.List(ctx, &managers, ns); err != nil {
			return a, err
		}
		for _, m := range managers.Items {
			if m.Status.MatrixUserID == id && m.DeletionTimestamp.IsZero() {
				if a.name != "" {
					return contextAgent{}, errors.New("ambiguous agent identity")
				}
				a = contextAgent{"manager", m.Name, auth.ResourcePrefix(h.deps.ResourcePrefix).ManagerPodName(m.Name), service.ManagerConsolePort(backend.ResolveRuntime(m.Spec.DeploymentRuntime(), h.deps.DefaultManagerRuntime))}
			}
		}
	}
	var workers v1.WorkerList
	if err := reader.List(ctx, &workers, ns); err != nil {
		return a, err
	}
	for _, w := range workers.Items {
		if w.Status.MatrixUserID != id || !w.DeletionTimestamp.IsZero() {
			continue
		}
		if a.name != "" {
			return contextAgent{}, errors.New("ambiguous agent identity")
		}
		if caller != nil && caller.Role == auth.RoleHuman {
			team, _, _, err := findTeamMember(ctx, reader, h.deps.Namespace, w.Name)
			if err != nil {
				return a, err
			}
			if !caller.WorkerReadable(teamNameOf(team), w.Name) {
				return contextAgent{}, nil
			}
		}
		a = contextAgent{"worker", w.Name, h.deps.ContainerPrefix + w.Spec.EffectiveWorkerName(w.Name), service.EffectiveWorkerConsolePort(w.Spec.Env)}
		sleeping = w.Status.Phase == "Sleeping"
	}
	// Only short-circuit chat requests after checking visibility and uniqueness.
	// Internal topic deletion resolves the runtime without a chat caller.
	if caller != nil && sleeping {
		return contextAgent{}, errContextWorkerSleeping
	}
	if a.host == "" {
		return a, nil
	}
	if len(validation.IsDNS1123Label(a.host)) != 0 {
		return a, errors.New("invalid runtime host")
	}
	if h.deps.KubeMode == "incluster" {
		var pod corev1.Pod
		if err := reader.Get(ctx, client.ObjectKey{Namespace: h.deps.Namespace, Name: a.host}, &pod); err != nil {
			return a, err
		}
		if net.ParseIP(pod.Status.PodIP) == nil || pod.Status.Phase != corev1.PodRunning || !pod.DeletionTimestamp.IsZero() {
			return a, errors.New("agent pod unavailable")
		}
		a.host = pod.Status.PodIP
	}
	return a, nil
}

func (h *chatContextHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	caller := auth.CallerFromContext(r.Context())
	bearer := requestBearerToken(r)
	if caller == nil || caller.MatrixUserID == "" || bearer == "" || (caller.Role != auth.RoleAdmin && caller.Role != auth.RoleHuman) {
		httputil.WriteError(w, 403, "Matrix user required")
		return
	}
	readOnly := caller.IsWorkerScoped() || caller.HumanPermissionLevel == 3
	var in struct {
		Room  string `json:"room_id"`
		Agent string `json:"agent_id"`
	}
	if r.Method == http.MethodGet {
		in.Room = r.URL.Query().Get("room_id")
		in.Agent = r.URL.Query().Get("agent_id")
	} else {
		if readOnly {
			httputil.WriteError(w, 403, "read-only access")
			return
		}
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		d.DisallowUnknownFields()
		if d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF {
			httputil.WriteError(w, 400, "invalid context request")
			return
		}
	}
	if !strings.HasPrefix(in.Room, "!") || !strings.HasPrefix(in.Agent, "@") || len(in.Room) > 255 || len(in.Agent) > 255 || strings.ContainsAny(in.Room+in.Agent, " \r\n\t/\\") {
		httputil.WriteError(w, 400, "room_id and agent_id required")
		return
	}
	if h.members == nil || h.token == nil {
		httputil.WriteError(w, 503, "context service unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 9*time.Second)
	defer cancel()
	members, err := h.members(ctx, in.Room, bearer)
	user, agent := false, false
	for _, m := range members {
		if m.Membership == "join" {
			user = user || m.UserID == caller.MatrixUserID
			agent = agent || m.UserID == in.Agent
		}
	}
	if err != nil || !user || !agent {
		httputil.WriteError(w, 403, "joined room required")
		return
	}
	a, err := h.resolve(ctx, caller, in.Agent)
	if r.Method == http.MethodGet && errors.Is(err, errContextWorkerSleeping) {
		httputil.WriteJSON(w, http.StatusOK, contextUsage{Status: "unavailable", ReadOnly: readOnly})
		return
	}
	if err != nil {
		httputil.WriteError(w, 503, "agent unavailable")
		return
	}
	if a.name == "" {
		httputil.WriteError(w, 404, "agent not found")
		return
	}
	token, err := h.token(ctx, a.kind, a.name)
	if err != nil || token == "" {
		httputil.WriteError(w, 503, "agent credentials unavailable")
		return
	}
	target := "http://" + net.JoinHostPort(a.host, a.port) + chatContextPath
	var body io.Reader
	if r.Method == http.MethodGet {
		target += "?room_id=" + url.QueryEscape(in.Room)
	} else {
		switch r.URL.Path {
		case chatContextPath + "/compact":
			target += "/compact"
		case chatContextPath + "/cancel":
			target += "/cancel"
		default:
			httputil.WriteError(w, 404, "unknown action")
			return
		}
		data, _ := json.Marshal(map[string]string{"room_id": in.Room})
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, target, body)
	if err != nil {
		httputil.WriteError(w, 503, "agent unavailable")
		return
	}
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte("agentteams:chat-context:v1"))
	req.Header.Set("Authorization", "Bearer "+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.http.Do(req)
	if err != nil {
		httputil.WriteError(w, 503, "agent unavailable")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 || resp.StatusCode == 405 || resp.StatusCode == 501 {
		httputil.WriteJSON(w, 200, contextUsage{Status: "unsupported"})
		return
	}
	var result contextUsage
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if resp.StatusCode != 200 || err != nil || len(raw) > 4096 || json.Unmarshal(raw, &result) != nil || !result.valid() {
		httputil.WriteError(w, 502, "invalid agent context response")
		return
	}
	result.ReadOnly = result.ReadOnly || readOnly
	httputil.WriteJSON(w, 200, result)
}

func (u contextUsage) valid() bool {
	if len(u.RunID) > 255 || (u.Used == nil) != (u.Window == nil) || u.Used != nil && (*u.Used < 0 || *u.Window <= 0) {
		return false
	}
	switch u.Status {
	case "ready":
		return u.Used != nil
	case "busy", "queued", "compacting", "unavailable", "unsupported", "failed":
		return true
	}
	return false
}
