package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"k8s.io/utils/lru"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// Best-effort replay protection across successful AppService pushes.
	// Retries after eviction or a process restart recheck the current state.
	appserviceDedupTTL        = time.Hour
	appserviceDedupMaxEntries = 8192
)

// AppserviceHandler handles Matrix Application Service transaction pushes
// from the homeserver. Events arrive via HTTP push (PUT /transactions)
// instead of the controller polling /sync.
//
// Security: transactions are authenticated by verifying the hs_token
// supplied at registration time. No K8s auth middleware is involved.
type AppserviceHandler struct {
	onRunFailure func(matrixEvent)
	hsToken      string
	router       *service.MessageWakeRouter
	now          func() time.Time
	seen         *lru.Cache // event identity -> expiry, constant-time eviction at capacity
}

func NewAppserviceHandler(hsToken string, router *service.MessageWakeRouter) *AppserviceHandler {
	return &AppserviceHandler{hsToken: hsToken, router: router, now: time.Now, seen: lru.New(appserviceDedupMaxEntries)}
}

// --- Transaction push endpoint ---

// matrixEvent mirrors the subset of a Matrix event we care about.
type matrixEvent struct {
	Type    string `json:"type"`
	RoomID  string `json:"room_id"`
	EventID string `json:"event_id"`
	Sender  string `json:"sender"`
	Content struct {
		Body     string          `json:"body"`
		MsgType  string          `json:"msgtype"`
		Edit     json.RawMessage `json:"m.new_content,omitempty"`
		Run      json.RawMessage `json:"org.agentteams.run,omitempty"`
		Progress json.RawMessage `json:"org.agentteams.progress_only,omitempty"`
		Internal json.RawMessage `json:"org.agentteams.coordination,omitempty"`
		Control  json.RawMessage `json:"com.agentteams.control,omitempty"`
		Answer   json.RawMessage `json:"com.agentteams.answer,omitempty"`
		Trigger  json.RawMessage `json:"m.teamharness.trigger,omitempty"`
		Mentions *struct {
			UserIDs []string `json:"user_ids"`
			Room    bool     `json:"room,omitempty"`
		} `json:"m.mentions"`
	} `json:"content"`
}

type transactionBody struct {
	Events []matrixEvent `json:"events"`
}

// A single empty target routes eligible human input by room. A malformed
// explicit mention must never fall back to the room's default recipient.
func (e matrixEvent) wakeTargets() []string {
	if e.Type != "m.room.message" {
		return nil
	}
	if m := e.Content.Mentions; m != nil && len(m.UserIDs) > 0 {
		var targets []string
		for _, id := range m.UserIDs {
			if strings.HasPrefix(id, "@") {
				targets = append(targets, id)
			}
		}
		return targets
	}
	c := e.Content
	body := strings.TrimSpace(c.Body)
	if c.MsgType == "m.text" && body != "" && !strings.HasPrefix(body, "/") &&
		c.Edit == nil && c.Internal == nil && c.Progress == nil && c.Trigger == nil &&
		c.Control == nil && c.Answer == nil && (c.Mentions == nil || !c.Mentions.Room) {
		return []string{""}
	}
	return nil
}

// HandleTransactions handles PUT /_matrix/app/v1/transactions/{txnId}.
// The homeserver pushes batches of events here; we filter for m.room.message
// events addressed to Workers or eligible for Leader intake.
func (h *AppserviceHandler) HandleTransactions(w http.ResponseWriter, r *http.Request) {
	logger := log.FromContext(r.Context()).WithName("appservice")
	txnID := txnIDFromPath(r.URL.Path)

	// Authenticate: verify hs_token from Authorization header.
	if !h.verifyHSToken(r) {
		// Surface as Info (not Error): a 403 here usually means the HS
		// reached us with a stale or wrong hs_token after a re-register;
		// it's the canonical signal for "network ok but token mismatch".
		logger.Info("appservice transaction rejected: invalid hs_token",
			"txnID", txnID, "remoteAddr", r.RemoteAddr)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"errcode":"M_FORBIDDEN","error":"invalid hs_token"}`)
		return
	}

	var body transactionBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		logger.Error(err, "failed to decode transaction body", "txnID", txnID)
		// Return 200 anyway to avoid infinite retries from homeserver.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "{}")
		return
	}

	// V(1) entry log so operators enabling verbose logs can confirm
	// Tuwunel → controller push is reaching us at all (the most common
	// failure mode is the request never arriving, e.g. wrong appservice
	// URL or cross-cluster network not routable).
	logger.V(1).Info("appservice transaction received",
		"txnID", txnID, "totalEvents", len(body.Events))

	wakeFailed := false
	for _, event := range body.Events {
		if h.onRunFailure != nil && event.Type == "m.room.message" && string(event.Content.Progress) == "true" && len(event.Content.Run) > 0 {
			h.onRunFailure(event)
		}
		for _, target := range event.wakeTargets() {
			if err := h.dispatchWake(r.Context(), event, target); err != nil {
				logger.Error(err, "route message wake", "txnID", txnID, "roomID", event.RoomID,
					"eventID", event.EventID, "sender", event.Sender, "target", target)
				wakeFailed = true
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	if wakeFailed {
		// Ask the homeserver to redeliver the batch. Successful targets
		// remain in the bounded replay cache.
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"errcode":"M_UNKNOWN","error":"mention wake failed; please retry"}`)
		return
	}
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "{}")
}

// txnIDFromPath extracts the trailing path segment from
// /_matrix/app/v1/transactions/{txnId}. Best-effort: returns "" on miss.
func txnIDFromPath(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 && i < len(p)-1 {
		return p[i+1:]
	}
	return ""
}

// HandleUserQuery handles GET /_matrix/app/v1/users/{userId}.
// We don't manage virtual users; always return empty object.
func (h *AppserviceHandler) HandleUserQuery(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "{}")
}

// HandleRoomQuery handles GET /_matrix/app/v1/rooms/{roomAlias}.
// We don't manage room aliases; always return empty object.
func (h *AppserviceHandler) HandleRoomQuery(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "{}")
}

// --- Internal logic ---

func (h *AppserviceHandler) verifyHSToken(r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		// Also check query param (some homeserver implementations).
		return r.URL.Query().Get("access_token") == h.hsToken
	}
	return strings.TrimPrefix(auth, "Bearer ") == h.hsToken
}

type wakeEventKey struct {
	room, event, target string
}

func (h *AppserviceHandler) dispatchWake(ctx context.Context, e matrixEvent, target string) error {
	key := wakeEventKey{e.RoomID, e.EventID, target}
	now := h.now()
	if e.EventID != "" {
		if exp, ok := h.seen.Get(key); ok && !now.After(exp.(time.Time)) {
			return nil
		}
	}
	log.FromContext(ctx).V(1).Info("dispatch message wake", "roomID", e.RoomID,
		"eventID", e.EventID, "sender", e.Sender, "target", target)
	if err := h.router.Route(ctx, e.RoomID, e.Sender, target, now); err != nil {
		return err
	}
	// Never mark a failed target. It must be eligible on redelivery.
	if e.EventID != "" {
		h.seen.Add(key, h.now().Add(appserviceDedupTTL))
	}
	return nil
}
