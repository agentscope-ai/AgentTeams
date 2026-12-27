package server

import (
	"encoding/json"
	"net/http"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// --- ModelAccessTable API (PR-A1a §7) ---
//
// Tables are the shared (provider, model) grant sets referenced from
// Human.spec.modelAccess.scopes[].table. Authorization is handled by the
// RequireAuthz middleware on the "model-access-table" resource kind:
// admin/manager have full access and humans are denied by the authorizer's
// default-deny branch (403) — no authorizer change is needed.
//
// R3-1: this CRD-backed CRUD is the ROLLBACK path only. The default
// (AGENTTEAMS_SERVICE_MODEL_ACCESS_TABLE_CUTOVER=true) forwards the public
// routes to the service's res.model_access_tables API, and the controller's
// indirect grant resolution reads the same service rows through
// auth.ModelAccessTableLookup. These handlers stay so an operator can set the
// flag to false and return to the CRD projection.

func (h *ResourceHandler) ListModelAccessTables(w http.ResponseWriter, r *http.Request) {
	// Service-first read (R3-2 P5) when a MAT service reader is wired
	// (ServiceURL + internal token); the CRD list stays the fallback.
	if h.matReader != nil {
		summaries, err := h.matReader.ListModelAccessTableSummaries(r.Context())
		if err != nil {
			writeK8sError(w, "list model access tables", err)
			return
		}
		tables := make([]ModelAccessTableResponse, 0, len(summaries))
		for _, s := range summaries {
			tables = append(tables, ModelAccessTableResponse{Name: s.Name, Main: s.Spec.Main, Spawn: s.Spec.Spawn, CodingCli: s.Spec.CodingCli})
		}
		httputil.WriteJSON(w, http.StatusOK, ModelAccessTableListResponse{Tables: tables, Total: len(tables)})
		return
	}
	var list v1beta1.ModelAccessTableList
	if err := h.client.List(r.Context(), &list, client.InNamespace(h.namespace)); err != nil {
		writeK8sError(w, "list model access tables", err)
		return
	}

	tables := make([]ModelAccessTableResponse, 0, len(list.Items))
	for i := range list.Items {
		tables = append(tables, modelAccessTableToResponse(&list.Items[i]))
	}

	httputil.WriteJSON(w, http.StatusOK, ModelAccessTableListResponse{Tables: tables, Total: len(tables)})
}

func (h *ResourceHandler) GetModelAccessTable(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "table name is required")
		return
	}

	if h.matReader != nil {
		spec, err := h.matReader.GetModelAccessTableSpec(r.Context(), name)
		if err != nil {
			writeK8sError(w, "get model access table", err)
			return
		}
		httputil.WriteJSON(w, http.StatusOK, ModelAccessTableResponse{Name: name, Main: spec.Main, Spawn: spec.Spawn, CodingCli: spec.CodingCli})
		return
	}
	var table v1beta1.ModelAccessTable
	if err := h.client.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &table); err != nil {
		writeK8sError(w, "get model access table", err)
		return
	}

	httputil.WriteJSON(w, http.StatusOK, modelAccessTableToResponse(&table))
}

func (h *ResourceHandler) CreateModelAccessTable(w http.ResponseWriter, r *http.Request) {
	var req ModelAccessTableRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.Name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "name is required")
		return
	}
	spec := v1beta1.ModelAccessTableSpec{
		Main:      req.Main,
		Spawn:     req.Spawn,
		CodingCli: req.CodingCli,
	}
	if err := validateModelAccessTableSpec(&spec); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	table := &v1beta1.ModelAccessTable{
		ObjectMeta: metav1.ObjectMeta{
			Name:      req.Name,
			Namespace: h.namespace,
		},
		Spec: spec,
	}
	h.stampControllerLabel(&table.ObjectMeta)

	if err := h.client.Create(r.Context(), table); err != nil {
		writeK8sError(w, "create model access table", err)
		return
	}

	httputil.WriteJSON(w, http.StatusCreated, modelAccessTableToResponse(table))
}

func (h *ResourceHandler) UpdateModelAccessTable(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "table name is required")
		return
	}

	var req ModelAccessTableRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	spec := v1beta1.ModelAccessTableSpec{
		Main:      req.Main,
		Spawn:     req.Spawn,
		CodingCli: req.CodingCli,
	}
	if err := validateModelAccessTableSpec(&spec); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	ctx := r.Context()
	for attempt := 0; attempt < k8sUpdateMaxRetries; attempt++ {
		var table v1beta1.ModelAccessTable
		if err := h.client.Get(ctx, client.ObjectKey{Name: name, Namespace: h.namespace}, &table); err != nil {
			writeK8sError(w, "get model access table for update", err)
			return
		}
		// PUT is a full replace of the spec: an empty body clears every
		// surface (same "present = replace" semantics as Human.modelAccess).
		table.Spec = spec
		if err := h.client.Update(ctx, &table); err != nil {
			if apierrors.IsConflict(err) && attempt+1 < k8sUpdateMaxRetries {
				time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
				continue
			}
			writeK8sError(w, "update model access table", err)
			return
		}
		httputil.WriteJSON(w, http.StatusOK, modelAccessTableToResponse(&table))
		return
	}
}

func (h *ResourceHandler) DeleteModelAccessTable(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "table name is required")
		return
	}

	table := &v1beta1.ModelAccessTable{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.namespace},
	}
	if err := h.client.Delete(r.Context(), table); err != nil {
		writeK8sError(w, "delete model access table", err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// modelAccessTableToResponse projects a table CR onto its read shape.
func modelAccessTableToResponse(t *v1beta1.ModelAccessTable) ModelAccessTableResponse {
	return ModelAccessTableResponse{
		Name:      t.Name,
		Main:      t.Spec.Main,
		Spawn:     t.Spec.Spawn,
		CodingCli: t.Spec.CodingCli,
	}
}
