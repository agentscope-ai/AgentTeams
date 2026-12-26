package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"golang.org/x/sync/singleflight"
	"k8s.io/utils/lru"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const roleTeamWorker = "worker"
const roleTeamLeader = "team_leader"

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
	hsToken   string        // expected hs_token from homeserver
	client    client.Client // K8s client
	namespace string
	now       func() time.Time
	indexed   bool
	archives  *TaskRoomArchiveHandler
	rooms     *lru.Cache
	woken     *lru.Cache // successful writes by Worker UID and observed resource version
	flight    singleflight.Group

	seen *lru.Cache // event identity -> expiry, constant-time eviction at capacity
}

// NewAppserviceHandler creates a handler for Matrix appservice transaction pushes.
func NewAppserviceHandler(hsToken string, c client.Client, namespace string) *AppserviceHandler {
	return &AppserviceHandler{
		hsToken:   hsToken,
		client:    c,
		namespace: namespace,
		now:       time.Now,
		rooms:     lru.New(4096),
		woken:     lru.New(1024),
		seen:      lru.New(appserviceDedupMaxEntries),
	}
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

	mentionCount := 0
	mentionFailed := false
	for _, event := range body.Events {
		if event.Type != "m.room.message" {
			continue
		}
		if event.Content.Mentions == nil || len(event.Content.Mentions.UserIDs) == 0 {
			if event.implicitInput() {
				if err := h.handleMention(r.Context(), event.RoomID, event.EventID, event.Sender, ""); err != nil {
					logger.Error(err, "resolve human room input", "roomID", event.RoomID)
					mentionFailed = true
				}
			}
			continue
		}
		mentionCount++
		for _, userID := range event.Content.Mentions.UserIDs {
			if userID == "" {
				continue
			}
			if err := h.handleMention(r.Context(), event.RoomID, event.EventID, event.Sender, userID); err != nil {
				logger.Error(err, "handle mention event",
					"txnID", txnID, "roomID", event.RoomID, "eventID", event.EventID,
					"sender", event.Sender, "mentionedUser", userID)
				mentionFailed = true
			}
		}
	}

	if mentionCount > 0 {
		logger.V(1).Info("appservice transaction processed",
			"txnID", txnID,
			"totalEvents", len(body.Events), "mentionEvents", mentionCount)
	}

	w.Header().Set("Content-Type", "application/json")
	if mentionFailed {
		// At least one wake in this batch failed (e.g. a transient K8s
		// List/Update error). That mention was left unmarked
		// (mark-after-confirm), so answer 503: the homeserver's appservice
		// sending queue treats a non-2xx as a failed transaction and
		// re-pushes it (the transaction id is derived from the event ids,
		// so the same events arrive again). Mentions that already succeeded
		// in this batch stay marked and are deduplicated on the redelivery;
		// the wake itself is idempotent (Running is set only from Sleeping).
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

func (h *AppserviceHandler) handleMention(ctx context.Context, roomID, eventID, sender, userID string) error {
	logger := log.FromContext(ctx).WithName("appservice")

	// Dedup by roomID/eventID/userID, with entries expiring after
	// appserviceDedupTTL or earlier on LRU eviction.
	//
	// Mark-after-confirm: we record the event as seen only AFTER a
	// successful wake. Marking before the wake (the historical behavior)
	// meant a transient failure (e.g. a K8s List/Update error) permanently
	// swallowed the mention — the homeserver's redelivery of the same
	// eventID hit the dedup and was dropped, so the worker was never woken.
	// Leaving a failed wake unmarked lets the redelivery be processed, and
	// HandleTransactions answers 503 when any wake in the batch failed so
	// the homeserver's appservice sending queue actually re-pushes the
	// transaction (its transaction id is derived from the event ids, so the
	// same events arrive again). Wake is idempotent (Running is set only
	// from Sleeping, under retry), so a concurrent duplicate push cannot
	// double-apply the state change — including a duplicate that arrives
	// after the dedup window and is processed again.
	key := ""
	if eventID != "" {
		key = fmt.Sprintf("%s/%s/%s", roomID, eventID, userID)
		now := h.now()
		if exp, ok := h.seen.Get(key); ok && !now.After(exp.(time.Time)) {
			logger.V(1).Info("mention skipped: duplicate event",
				"roomID", roomID, "eventID", eventID, "mentionedUser", userID)
			return nil
		}
	}

	logger.V(1).Info("mention dispatch",
		"roomID", roomID, "eventID", eventID,
		"sender", sender, "mentionedUser", userID)

	_, err, _ := h.flight.Do(fmt.Sprintf("route:%q:%q:%q", roomID, sender, userID), func() (any, error) {
		return nil, h.routeWake(ctx, roomID, sender, userID)
	})
	if err != nil {
		return err
	}

	if key != "" {
		h.seen.Add(key, h.now().Add(appserviceDedupTTL))
	}
	return nil
}

// --- Appservice-local helpers ---

// isTeamMemberRef reports whether name is a referenced member of the team
// with a wakeable role: "team_leader", "worker", or a legacy empty role.
func isTeamMemberRef(team *v1beta1.Team, name string) bool {
	for _, ref := range team.Spec.WorkerMembers {
		if ref.Name == name {
			return ref.Role == "" || ref.Role == roleTeamWorker || ref.Role == roleTeamLeader
		}
	}
	return false
}

func isLastActiveNewer(next, current string) bool {
	if next == "" {
		return false
	}
	if current == "" {
		return true
	}
	nextTime, err := time.Parse(time.RFC3339, next)
	if err != nil {
		return false
	}
	currentTime, err := time.Parse(time.RFC3339, current)
	if err != nil {
		return true
	}
	return nextTime.After(currentTime)
}
