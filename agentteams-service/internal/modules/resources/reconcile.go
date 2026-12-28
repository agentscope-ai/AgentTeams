package resources

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/outbox"
)

// Reconcile snapshot (R3-2 P4 / 0.5c S1): the controller's
// ServiceReconcileDriver polls GET /internal/v1/reconcile/snapshot instead
// of watching CRs, and dispatches intents for changed resources to
// POST /internal/v1/reconcile/intents, which enqueues ops.outbox
// "reconcile" events. The driver is the event source that replaces the
// CR watch when AGENTTEAMS_KINE=off.

// SnapshotEntry is one resource's reconcile-visible state.
type SnapshotEntry struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Generation int64  `json:"generation"`
}

// ReconcileSnapshot is the full resource state vector.
type ReconcileSnapshot struct {
	Workers  []SnapshotEntry `json:"workers"`
	Teams    []SnapshotEntry `json:"teams"`
	Humans   []SnapshotEntry `json:"humans"`
	Managers []SnapshotEntry `json:"managers"`
}

// ReconcileSnapshotHandler serves GET /internal/v1/reconcile/snapshot.
type ReconcileSnapshotHandler struct {
	Store *SQLStore
}

// SnapshotHTTP returns the current resource state vector. It reads the
// same res.* tables the public CRUD faces own; generation comes from the
// worker row or the stored CR document metadata.
func (h *ReconcileSnapshotHandler) SnapshotHTTP() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h == nil || h.Store == nil {
			http.Error(w, "reconcile snapshot unavailable", http.StatusServiceUnavailable)
			return
		}
		ctx := r.Context()
		snap := ReconcileSnapshot{}
		workers, err := h.Store.List(ctx, ListFilter{})
		if err != nil {
			http.Error(w, "list workers failed", http.StatusInternalServerError)
			return
		}
		for _, wk := range workers {
			snap.Workers = append(snap.Workers, SnapshotEntry{Kind: "Worker", Name: wk.Name, Generation: wk.Generation})
		}
		teams, err := h.Store.ListTeams(ctx)
		if err != nil {
			http.Error(w, "list teams failed", http.StatusInternalServerError)
			return
		}
		for _, tm := range teams {
			if name, gen := docMeta(tm.Document); name != "" {
				snap.Teams = append(snap.Teams, SnapshotEntry{Kind: "Team", Name: name, Generation: gen})
			}
		}
		humans, err := h.Store.ListHumans(ctx)
		if err != nil {
			http.Error(w, "list humans failed", http.StatusInternalServerError)
			return
		}
		for _, hu := range humans {
			if name, gen := docMeta(hu.Document); name != "" {
				snap.Humans = append(snap.Humans, SnapshotEntry{Kind: "Human", Name: name, Generation: gen})
			}
		}
		managers, err := h.Store.ListManagers(ctx)
		if err != nil {
			http.Error(w, "list managers failed", http.StatusInternalServerError)
			return
		}
		for _, mg := range managers {
			if name, gen := docMeta(mg.Document); name != "" {
				snap.Managers = append(snap.Managers, SnapshotEntry{Kind: "Manager", Name: name, Generation: gen})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(snap)
	}
}

// docMeta extracts metadata.name and metadata.generation from a stored CR
// document. Missing generation is reported as 0.
func docMeta(doc []byte) (string, int64) {
	var meta struct {
		Metadata struct {
			Name       string `json:"name"`
			Generation int64  `json:"generation"`
		} `json:"metadata"`
	}
	if len(doc) == 0 || json.Unmarshal(doc, &meta) != nil {
		return "", 0
	}
	return meta.Metadata.Name, meta.Metadata.Generation
}

// ReconcileIntent is one dispatched reconcile intent.
type ReconcileIntent struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Generation int64  `json:"generation"`
	Reason     string `json:"reason"`
}

// ReconcileIntentHandler serves POST /internal/v1/reconcile/intents: the
// driver dispatches changed resources here; each intent lands in
// ops.outbox as a "reconcile" event for the dispatcher to consume.
type ReconcileIntentHandler struct {
	DB *sql.DB
}

func (h *ReconcileIntentHandler) IntentHTTP() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h == nil || h.DB == nil {
			http.Error(w, "reconcile intents unavailable", http.StatusServiceUnavailable)
			return
		}
		var intent ReconcileIntent
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&intent); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		if intent.Kind == "" || intent.Name == "" {
			http.Error(w, "kind and name required", http.StatusBadRequest)
			return
		}
		ctx := r.Context()
		tx, err := h.DB.BeginTx(ctx, nil)
		if err != nil {
			http.Error(w, "begin tx failed", http.StatusInternalServerError)
			return
		}
		defer tx.Rollback()
		if err := outbox.Enqueue(ctx, tx, outbox.Event{
			WorkerName: intent.Name,
			Generation: intent.Generation,
			EventType:  "reconcile",
			Payload: map[string]any{
				"kind":       intent.Kind,
				"name":       intent.Name,
				"generation": intent.Generation,
				"reason":     intent.Reason,
			},
		}, time.Now()); err != nil {
			http.Error(w, "enqueue reconcile intent failed", http.StatusInternalServerError)
			return
		}
		if err := tx.Commit(); err != nil {
			http.Error(w, "commit failed", http.StatusInternalServerError)
			return
		}
	w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "enqueued"})
	}
}
