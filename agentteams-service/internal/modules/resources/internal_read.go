package resources

import (
	"encoding/json"
	"net/http"
	"strings"
)

// Internal resource read face (R3-2 P5): the controller's hidden reads
// (handlers that currently call h.client.Get/List on CRs) read the same
// res.* rows through this internal-bearer surface instead.
//
//	GET /internal/v1/resources/{kind}        -> {"items":[...docs...]}
//	GET /internal/v1/resources/{kind}/{name} -> one document (404 when absent)
//
// Kinds: workers, teams, humans, managers. All four kinds return
// CR-shaped documents (workers are synthesized from res.workers by
// Worker.Document, limited to the stored subset); team/human/manager
// documents are the stored CR JSON. This is a read-only projection
// of service authority; writes stay on the public / internal
// write faces.

// InternalReadHandler serves GET /internal/v1/resources/{kind}[/{name}].
type InternalReadHandler struct {
	Store *SQLStore
}

func (h *InternalReadHandler) GetHTTP() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h == nil || h.Store == nil {
			http.Error(w, "internal read unavailable", http.StatusServiceUnavailable)
			return
		}
		kind := strings.ToLower(strings.TrimSpace(r.PathValue("kind")))
		name := strings.TrimSpace(r.PathValue("name"))
		switch kind {
		case "workers":
			h.serveWorkers(w, r, name)
		case "teams", "humans", "managers":
			h.serveDocumentKind(w, r, kind, name)
		default:
			http.Error(w, "unknown resource kind", http.StatusBadRequest)
		}
	}
}

func (h *InternalReadHandler) serveWorkers(w http.ResponseWriter, r *http.Request, name string) {
	ctx := r.Context()
	if name != "" {
		wk, err := h.Store.Get(ctx, name)
		if err != nil {
			http.Error(w, "worker not found", http.StatusNotFound)
			return
		}
		raw, err := wk.Document()
		if err != nil {
			http.Error(w, "encode worker failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
		return
	}
	workers, err := h.Store.List(ctx, ListFilter{})
	if err != nil {
		http.Error(w, "list workers failed", http.StatusInternalServerError)
		return
	}
	items := make([]json.RawMessage, 0, len(workers))
	for _, wk := range workers {
		raw, err := wk.Document()
		if err != nil {
			http.Error(w, "encode worker failed", http.StatusInternalServerError)
			return
		}
		items = append(items, raw)
	}
	writeItems(w, items)
}

func (h *InternalReadHandler) serveDocumentKind(w http.ResponseWriter, r *http.Request, kind, name string) {
	ctx := r.Context()
	var docs [][]byte
	var err error
	switch kind {
	case "teams":
		var teams []*TeamRecord
		teams, err = h.Store.ListTeams(ctx)
		for _, tm := range teams {
			docs = append(docs, tm.Document)
		}
	case "humans":
		var humans []*HumanRecord
		humans, err = h.Store.ListHumans(ctx)
		for _, hu := range humans {
			docs = append(docs, hu.Document)
		}
	case "managers":
		var managers []*ManagerRecord
		managers, err = h.Store.ListManagers(ctx)
		for _, mg := range managers {
			docs = append(docs, mg.Document)
		}
	}
	if err != nil {
		http.Error(w, "list "+kind+" failed", http.StatusInternalServerError)
		return
	}
	if name != "" {
		for _, doc := range docs {
			if docName, _ := docMeta(doc); docName == name {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(doc)
				return
			}
		}
		http.Error(w, kind+" not found", http.StatusNotFound)
		return
	}
	items := make([]json.RawMessage, 0, len(docs))
	for _, doc := range docs {
		items = append(items, json.RawMessage(doc))
	}
	writeItems(w, items)
}

func writeItems(w http.ResponseWriter, items []json.RawMessage) {
	if items == nil {
		items = []json.RawMessage{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
}
