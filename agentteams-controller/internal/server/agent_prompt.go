package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type agentPromptResponse struct {
	agentconfig.UserPrompt
	CanEdit bool `json:"canEdit"`
}

func (h *ResourceHandler) agentPrompt(manager bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ctx := r.Context()
		caller := authpkg.CallerFromContext(ctx)
		if caller == nil {
			httputil.WriteError(w, http.StatusUnauthorized, "caller identity required")
			return
		}
		if caller.ServiceAccountNamespace != "" && caller.ServiceAccountNamespace != h.namespace {
			httputil.WriteError(w, http.StatusForbidden, "caller belongs to another Controller namespace")
			return
		}
		name := r.PathValue("name")
		key := client.ObjectKey{Namespace: h.namespace, Name: name}
		reader := h.referenceReader()
		privileged := caller.Role == authpkg.RoleAdmin || caller.Role == authpkg.RoleManager
		if caller.Role == authpkg.RoleAdmin && caller.MatrixUserID != "" {
			var human v1beta1.Human
			err := reader.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: caller.Username}, &human)
			if err != nil || !human.DeletionTimestamp.IsZero() || h.referenceOutOfScope(human.Labels) ||
				human.Status.MatrixUserID != caller.MatrixUserID || (human.Spec.PermissionLevel != 1 && human.Labels[v1beta1.LabelSystemAdmin] != "true") {
				httputil.WriteError(w, http.StatusForbidden, "current prompt management authority could not be verified")
				return
			}
		}
		var target client.Object = &v1beta1.Worker{}
		if manager {
			// The current Manager runtime projection uses one installation-wide
			// storage identity. Only its owning CR may expose that object.
			if !privileged || name != "default" {
				httputil.WriteError(w, http.StatusNotFound, "agent not found")
				return
			}
			target = &v1beta1.Manager{}
		}
		if err := reader.Get(ctx, key, target); err != nil {
			writeK8sError(w, "get prompt Agent", err)
			return
		}
		if h.referenceOutOfScope(target.GetLabels()) || !target.GetDeletionTimestamp().IsZero() {
			httputil.WriteError(w, http.StatusNotFound, "agent not found")
			return
		}
		runtimeName := "manager"
		var runtime string
		var originClaims *promptOriginClaims
		var originHuman *v1beta1.Human
		var originTeam string
		response := agentPromptResponse{CanEdit: privileged}
		if worker, ok := target.(*v1beta1.Worker); ok {
			allowed, writable, err := h.workerPromptAccess(r, caller, worker, privileged)
			if err != nil {
				writeK8sError(w, "verify worker prompt scope", err)
				return
			}
			if caller.Role == authpkg.RoleTeamLeader && (r.Method == http.MethodPut || !allowed) {
				originClaims = h.promptOrigin.verify(r.Header.Get(agentconfig.PromptOriginHeader), r.Method, caller.Username, name)
			}
			if originClaims != nil {
				originHuman, originTeam, err = h.promptOriginHuman(ctx, caller, originClaims)
				if err != nil {
					writePromptOriginError(w, err)
					return
				}
				writable = true
			}
			if !allowed && originClaims == nil {
				httputil.WriteError(w, http.StatusNotFound, "agent not found")
				return
			}
			response.CanEdit = writable
			runtimeName = worker.Spec.EffectiveWorkerName(name)
			runtime = backend.ResolveRuntime(worker.Spec.DeploymentRuntime(), h.defaultWorkerRuntime)
		} else {
			runtime = backend.ResolveRuntime(target.(*v1beta1.Manager).Spec.DeploymentRuntime(), h.defaultManagerRuntime)
			if runtime == backend.RuntimeCopaw {
				runtime = backend.RuntimeQwenPaw
			}
		}
		if target.GetAnnotations()[v1beta1.AnnotationPromptSource] != v1beta1.PromptSourceWorkspace {
			httputil.WriteError(w, http.StatusNotFound, "workspace prompt is not enabled for this Agent")
			return
		}
		if !backend.SupportsWorkspacePrompt(runtime) {
			httputil.WriteError(w, http.StatusConflict, "this runtime does not support the workspace prompt yet")
			return
		}
		if r.Method == http.MethodPut && !response.CanEdit {
			httputil.WriteError(w, http.StatusForbidden, "prompt edit denied")
			return
		}
		if !manager {
			var workers v1beta1.WorkerList
			if err := reader.List(ctx, &workers, client.InNamespace(h.namespace)); err != nil {
				writeK8sError(w, "verify prompt storage identity", err)
				return
			}
			for _, other := range workers.Items {
				if runtimeName == "manager" || (other.Name != name && other.Spec.EffectiveWorkerName(other.Name) == runtimeName) {
					httputil.WriteError(w, http.StatusConflict, "prompt storage identity is ambiguous")
					return
				}
			}
		}
		if h.oss == nil {
			httputil.WriteError(w, http.StatusServiceUnavailable, "prompt storage unavailable")
			return
		}
		store := agentconfig.UserPromptStore{Storage: h.oss}
		if r.Method == http.MethodGet {
			prompt, err := store.Read(ctx, runtimeName)
			if err != nil {
				writePromptError(w, err)
				return
			}
			response.UserPrompt = prompt
			httputil.WriteJSON(w, http.StatusOK, response)
			return
		}
		var input struct {
			Content *string `json:"content"`
			ETag    string  `json:"etag"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 6*agentconfig.MaxUserPromptBytes+4096))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil || decoder.Decode(new(any)) != io.EOF || input.Content == nil {
			httputil.WriteError(w, http.StatusBadRequest, "expected a JSON object with content and etag")
			return
		}
		auditEvent := audit.Event{Who: caller.Username, Role: caller.Role, Target: name, Action: "agent_prompt_update", Before: []string{input.ETag}}
		if originClaims != nil {
			if !originClaims.matches(*input.Content, input.ETag) {
				writePromptOriginError(w, errPromptOriginDenied)
				return
			}
			if err := h.consumePromptOrigin(ctx, originClaims); err != nil {
				writePromptOriginError(w, err)
				return
			}
			auditEvent.Who, auditEvent.Role, auditEvent.TargetTeam = originHuman.Name, authpkg.RoleHuman, originTeam
			auditEvent.Detail = "Acting Leader " + caller.Username + ", Matrix event " + originClaims.SourceEventID
		}
		if err := store.Replace(ctx, runtimeName, *input.Content, input.ETag); err != nil {
			writePromptError(w, err)
			return
		}
		if h.audit != nil {
			h.audit.Record(ctx, auditEvent)
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (h *ResourceHandler) workerPromptAccess(r *http.Request, caller *authpkg.CallerIdentity, worker *v1beta1.Worker, privileged bool) (bool, bool, error) {
	if privileged {
		return true, true, nil
	}
	if caller.Role == authpkg.RoleWorker || caller.Role == authpkg.RoleTeamLeader {
		return caller.Username == worker.Name, false, nil
	}
	if caller.Role != authpkg.RoleHuman {
		return false, false, nil
	}
	ctx := r.Context()
	team, _, _, err := findTeamMember(ctx, h.referenceReader(), h.namespace, worker.Name)
	if err != nil {
		return false, false, err
	}
	if team == nil || h.referenceOutOfScope(team.Labels) || !team.DeletionTimestamp.IsZero() || !caller.TeamMatches(team.Name) {
		return false, false, nil
	}
	var human v1beta1.Human
	if err := h.referenceReader().Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: caller.Username}, &human); err != nil {
		return false, false, err
	}
	if !human.DeletionTimestamp.IsZero() || h.referenceOutOfScope(human.Labels) || human.Spec.PermissionLevel != 2 ||
		caller.MatrixUserID == "" || human.Status.MatrixUserID != caller.MatrixUserID {
		return false, false, nil
	}
	member := slices.Contains(human.Spec.AccessibleTeams, team.Name) || teamAdminHuman(team, &human) ||
		slices.ContainsFunc(team.Spec.HumanMembers, func(ref v1beta1.TeamMemberSpec) bool {
			if ref.MatrixUserID != "" {
				return ref.MatrixUserID == human.Status.MatrixUserID
			}
			return ref.Name == human.Name
		})
	return member, member && strings.EqualFold(human.Spec.WorkspaceFileAccess, "readwrite"), nil
}

func writePromptError(w http.ResponseWriter, err error) {
	switch {
	case os.IsNotExist(err):
		httputil.WriteError(w, http.StatusServiceUnavailable, "workspace prompt has not been initialized")
	case errors.Is(err, oss.ErrPreconditionFailed):
		httputil.WriteError(w, http.StatusPreconditionFailed, "workspace prompt changed; reload the saved revision before editing")
	case errors.Is(err, agentconfig.ErrInvalidUserPrompt):
		httputil.WriteError(w, http.StatusBadRequest, "invalid prompt content or ETag")
	default:
		httputil.WriteError(w, http.StatusServiceUnavailable, "prompt storage unavailable")
	}
}
