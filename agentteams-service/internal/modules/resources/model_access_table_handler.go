package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

func (h *Handler) modelCaller(w http.ResponseWriter, r *http.Request, action string) (*identity.Identity, bool) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, r, nil, action, http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid or missing bearer token")
		return nil, false
	}
	if !CanListManagers(caller) {
		h.fail(w, r, caller, action, http.StatusForbidden, httputil.CodeForbidden, "authorization denied: only admin/manager can manage model access tables")
		return nil, false
	}
	return caller, true
}

func (h *Handler) listModelAccessTables(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.modelCaller(w, r, "model-access-table.list")
	if !ok {
		return
	}
	_ = caller
	records, err := h.ModelAccessTables.ListModelAccessTables(r.Context())
	if err != nil {
		h.fail(w, r, caller, "model-access-table.list", http.StatusInternalServerError, httputil.CodeInternal, "list model access tables: internal error")
		return
	}
	out := make([]ModelAccessTableResponse, 0, len(records))
	for _, rec := range records {
		out = append(out, rec.Response())
	}
	httputil.WriteJSON(w, http.StatusOK, ModelAccessTableListResponse{Tables: out, Total: len(out)})
}

func (h *Handler) getModelAccessTable(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.modelCaller(w, r, "model-access-table.get")
	if !ok {
		return
	}
	name := r.PathValue("name")
	if name == "" {
		h.fail(w, r, caller, "model-access-table.get", http.StatusBadRequest, httputil.CodeInvalidName, "table name is required")
		return
	}
	rec, err := h.ModelAccessTables.GetModelAccessTable(r.Context(), name)
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, caller, "model-access-table.get", http.StatusNotFound, httputil.CodeNotFound, "get model access table: not found")
		return
	}
	if err != nil {
		h.fail(w, r, caller, "model-access-table.get", http.StatusInternalServerError, httputil.CodeInternal, "get model access table: internal error")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, rec.Response())
}

func validateModelAccessTableSpec(spec *ModelAccessTableSpec) error {
	if spec == nil {
		return nil
	}
	checkEntries := func(entries []ModelAccessEntry, label string) error {
		if len(entries) > 200 {
			return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: label + ": at most 200 entries"}
		}
		seen := map[string]bool{}
		for _, e := range entries {
			p, m := strings.TrimSpace(e.Provider), strings.TrimSpace(e.Model)
			if p == "" || m == "" {
				return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: label + ": entry with empty provider or model"}
			}
			if seen[m] {
				return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: label + ": duplicate model " + m}
			}
			seen[m] = true
		}
		return nil
	}
	if spec.Main != nil {
		if err := checkEntries(spec.Main.Entries, "main"); err != nil {
			return err
		}
	}
	if spec.Spawn != nil {
		if err := checkEntries(spec.Spawn.Entries, "spawn"); err != nil {
			return err
		}
	}
	if len(spec.CodingCli) > 3 {
		return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: "codingCli: at most 3"}
	}
	cliSet := map[string]bool{"qwen-code": true, "opencode": true, "qoder": true}
	seenCLI := map[string]bool{}
	for _, c := range spec.CodingCli {
		if !cliSet[c.CLI] {
			return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: fmt.Sprintf("codingCli: unknown cli %q", c.CLI)}
		}
		if seenCLI[c.CLI] {
			return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: fmt.Sprintf("codingCli: duplicate cli %q", c.CLI)}
		}
		seenCLI[c.CLI] = true
		if err := checkEntries(c.Entries, "codingCli["+c.CLI+"]"); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) modelAccessTableRequest(body map[string]json.RawMessage) (string, ModelAccessTableSpec, json.RawMessage, error) {
	name := ""
	if raw, ok := body["name"]; ok && !jsonNull(raw) {
		_ = json.Unmarshal(raw, &name)
	}
	specJSON := map[string]json.RawMessage{}
	for _, key := range []string{"main", "spawn", "codingCli"} {
		if raw, ok := body[key]; ok && !jsonNull(raw) {
			specJSON[key] = raw
		}
	}
	rawSpec, err := json.Marshal(specJSON)
	if err != nil {
		return "", ModelAccessTableSpec{}, nil, err
	}
	var spec ModelAccessTableSpec
	if err := json.Unmarshal(rawSpec, &spec); err != nil {
		return "", ModelAccessTableSpec{}, nil, &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: "invalid model access table spec"}
	}
	if err := validateModelAccessTableSpec(&spec); err != nil {
		return "", ModelAccessTableSpec{}, nil, err
	}
	return name, spec, rawSpec, nil
}

func (h *Handler) createModelAccessTable(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.modelCaller(w, r, "model-access-table.create")
	if !ok {
		return
	}
	var body map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)).Decode(&body); err != nil {
		h.fail(w, r, caller, "model-access-table.create", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid JSON: "+err.Error())
		return
	}
	name, _, rawSpec, err := h.modelAccessTableRequest(body)
	if err != nil {
		h.writeValidationError(w, r, caller, "model-access-table.create", err)
		return
	}
	if name == "" {
		h.fail(w, r, caller, "model-access-table.create", http.StatusBadRequest, httputil.CodeInvalidRequest, "name is required")
		return
	}
	rec, err := h.ModelAccessTableWrite.CreateModelAccessTableNative(r.Context(), name, rawSpec)
	if errors.Is(err, ErrConflict) {
		h.fail(w, r, caller, "model-access-table.create", http.StatusConflict, httputil.CodeAlreadyExists, "model access table already exists")
		return
	}
	if err != nil {
		h.fail(w, r, caller, "model-access-table.create", http.StatusInternalServerError, httputil.CodeInternal, "create model access table: internal error")
		return
	}
	httputil.WriteJSON(w, http.StatusCreated, rec.Response())
}

func (h *Handler) updateModelAccessTable(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.modelCaller(w, r, "model-access-table.update")
	if !ok {
		return
	}
	name := r.PathValue("name")
	if name == "" {
		h.fail(w, r, caller, "model-access-table.update", http.StatusBadRequest, httputil.CodeInvalidName, "table name is required")
		return
	}
	var body map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)).Decode(&body); err != nil {
		h.fail(w, r, caller, "model-access-table.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid JSON: "+err.Error())
		return
	}
	_, _, rawSpec, err := h.modelAccessTableRequest(body)
	if err != nil {
		h.writeValidationError(w, r, caller, "model-access-table.update", err)
		return
	}
	rec, err := h.ModelAccessTableWrite.UpdateModelAccessTableNative(r.Context(), name, rawSpec)
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, caller, "model-access-table.update", http.StatusNotFound, httputil.CodeNotFound, "update model access table: not found")
		return
	}
	if err != nil {
		h.fail(w, r, caller, "model-access-table.update", http.StatusInternalServerError, httputil.CodeInternal, "update model access table: internal error")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, rec.Response())
}

func (h *Handler) deleteModelAccessTable(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.modelCaller(w, r, "model-access-table.delete")
	if !ok {
		return
	}
	name := r.PathValue("name")
	if name == "" {
		h.fail(w, r, caller, "model-access-table.delete", http.StatusBadRequest, httputil.CodeInvalidName, "table name is required")
		return
	}
	err := h.ModelAccessTableWrite.DeleteModelAccessTableNative(r.Context(), name)
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, caller, "model-access-table.delete", http.StatusNotFound, httputil.CodeNotFound, "delete model access table: not found")
		return
	}
	if err != nil {
		h.fail(w, r, caller, "model-access-table.delete", http.StatusInternalServerError, httputil.CodeInternal, "delete model access table: internal error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
