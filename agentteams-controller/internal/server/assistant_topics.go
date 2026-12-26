package server

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

// Topics are indexed by the verified primary DM incarnation. Only the
// controller assigns room IDs. Keep role context and task records separate.
type assistantTopic struct {
	ID            string `json:"id"`
	RoomID        string `json:"roomId"`
	Title         string `json:"title"`
	CreatedAt     int64  `json:"createdAt"`
	SessionPurged bool   `json:"sessionPurged,omitempty"`
	Deleting      bool   `json:"deleting,omitempty"`
	Deleted       bool   `json:"deleted,omitempty"`
	RestoredAt    int64  `json:"restoredAt,omitempty"`
	ArchivedAt    int64  `json:"archivedAt,omitempty"`
}

var topicRequestID = regexp.MustCompile("^[a-zA-Z0-9_-]{16,80}$")

func assistantTopicKey(prefix, room, agent, uid string) string {
	return path.Join(prefix, "topics", fmt.Sprintf("%x.json", sha256.Sum256([]byte(room+"|"+agent+"|"+uid))))
}

func topicTitle(input string) string {
	text := strings.Join(strings.Fields(input), " ")
	if text == "" {
		return "新对话"
	}
	if i := strings.IndexAny(text, "。！？\n"); i > 0 {
		text = text[:i]
	}
	if r := []rune(text); len(r) > 18 {
		return string(r[:18]) + "…"
	}
	return text
}
func (h *AssistantHandler) Topics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	fail := func(status int, msg string) { httputil.WriteError(w, status, msg) }
	caller := auth.CallerFromContext(ctx)
	q := r.URL.Query()
	agent := caller != nil && (caller.Role == auth.RoleManager || caller.Role == auth.RoleTeamLeader)
	if agent {
		if r.Method != http.MethodPatch && !(r.Method == http.MethodGet && q.Get("view") == "archive") {
			fail(403, "only archive operations are available to assistants")
			return
		}
	} else if caller == nil || (caller.Role != auth.RoleHuman && caller.Role != auth.RoleAdmin) || caller.MatrixUserID == "" {
		fail(403, "human identity required")
		return
	}
	resolve := func() (assistantRoute, error) {
		if agent {
			return h.resolveRecipient(ctx, caller, q.Get("team"), q.Get("manager"), q.Get("user"), true)
		}
		return h.routeForRecipient(ctx, caller, q.Get("team"), q.Get("manager"), "")
	}
	a, err := resolve()
	if err != nil || (!agent && a.user != caller.MatrixUserID) || a.agent == "" || a.room == "" {
		fail(403, "assistant unavailable")
		return
	}
	if !slices.Contains(service.TopicRuntimes(), a.runtime) {
		fail(409, "assistant runtime does not support private conversations")
		return
	}
	key := assistantTopicKey(a.prefix, a.room, a.agent, strings.Split(a.owner, ":")[0])
	topics := []assistantTopic{}
	rev, err := h.load(ctx, key, &topics)
	if err != nil {
		fail(503, "topic directory unavailable")
		return
	}
	if r.Method == http.MethodDelete {
		h.deleteTopic(w, r, a, key, topics, rev, resolve)
		return
	}
	if r.Method == "GET" {
		visible := make([]assistantTopic, 0, len(topics))
		for _, t := range topics {
			if !t.Deleted {
				visible = append(visible, t)
			}
		}
		topics = visible
		if agent {
			// Expose only identifiers and archive state, never title/message text.
			items := make([]map[string]any, 0, len(topics))
			for _, t := range topics {
				items = append(items, map[string]any{"id": t.ID, "roomId": t.RoomID, "archived": t.ArchivedAt != 0})
			}
			httputil.WriteJSON(w, 200, map[string]any{"mainRoomId": a.room, "topics": items})
			return
		}
		httputil.WriteJSON(w, 200, map[string]any{"mainRoomId": a.room, "topics": topics})
		return
	}
	var input struct {
		ID, Title, Message, MainRoomID string
		Archived                       *bool
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || !topicRequestID.MatchString(input.ID) || input.MainRoomID != a.room {
		fail(400, "invalid topic request")
		return
	}
	if input.Archived != nil && (r.Method != http.MethodPatch || input.Title != "" || input.Message != "") {
		fail(400, "invalid archive request")
		return
	}
	if agent && (input.Archived == nil || !*input.Archived) {
		fail(403, "assistants can only archive independent conversations")
		return
	}
	respond := func(t assistantTopic) {
		if agent {
			httputil.WriteJSON(w, 200, map[string]any{"id": t.ID, "archivedAt": t.ArchivedAt})
			return
		}
		httputil.WriteJSON(w, 200, t)
	}
	var result assistantTopic
	for i, t := range topics {
		if t.ID != input.ID {
			continue
		}
		if t.Deleting || t.Deleted {
			fail(409, "conversation is being deleted or already deleted")
			return
		}
		if r.Method == "POST" {
			respond(t)
			return
		}
		if input.Archived != nil {
			if t.RoomID == "" || t.RoomID == a.room {
				fail(409, "invalid topic room")
				return
			}
			// Personal directory state only. Preserve the Matrix room and Harness session.
			if *input.Archived == (t.ArchivedAt != 0) {
				respond(t)
				return
			}
			if *input.Archived {
				topics[i].ArchivedAt = time.Now().UnixMilli()
			} else {
				topics[i].ArchivedAt = 0
				topics[i].RestoredAt = time.Now().UnixMilli()
			}
			result = topics[i]
			break
		}
		title := strings.TrimSpace(input.Title)
		if title == "" || len([]rune(title)) > 64 {
			fail(400, "invalid title")
			return
		}
		topics[i].Title = title
		result = topics[i]
		break
	}
	if result.ID == "" {
		if r.Method != "POST" {
			fail(404, "unknown topic")
			return
		}
		if h.deps.Provisioner == nil || h.deps.MatrixClient == nil {
			fail(503, "Matrix unavailable")
			return
		}
		token, err := h.deps.Provisioner.AgentMatrixToken(ctx, a.kind, a.name)
		if err != nil || token == "" {
			fail(503, "assistant credentials unavailable")
			return
		}
		alias := fmt.Sprintf("assistant-%x", sha256.Sum256([]byte(key+"/"+input.ID)))
		meta := map[string]any{"roomKind": "assistant_topic", "assistantId": a.agent, "ownerId": a.user, "conversationId": input.ID}
		room, err := h.deps.MatrixClient.CreateRoom(ctx, matrix.CreateRoomRequest{
			Name: "独立会话", CreatorToken: token, Invite: []string{a.user}, IsDirect: true, LockInvites: true,
			RoomAliasName: alias,
			InitialState:  []matrix.StateEvent{{Type: "room.meta", Content: meta}},
		})
		if err != nil || room == nil || room.RoomID == "" || room.RoomID == a.room {
			fail(502, "cannot create private room")
			return
		}
		if !room.Created {
			// A resolved alias alone never proves ownership.
			state, e := h.deps.MatrixClient.GetRoomState(ctx, room.RoomID, "room.meta", "", token)
			if e != nil || state["roomKind"] != "assistant_topic" || state["conversationId"] != input.ID || state["assistantId"] != a.agent || state["ownerId"] != a.user {
				fail(409, "room identity mismatch")
				return
			}
		}
		result = assistantTopic{ID: input.ID, RoomID: room.RoomID, Title: topicTitle(input.Message), CreatedAt: time.Now().UnixMilli()}
		topics = append([]assistantTopic{result}, topics...)
	}
	fresh, err := resolve()
	if err != nil || fresh.runtime != a.runtime || fresh.owner != a.owner || fresh.room != a.room || fresh.agent != a.agent {
		fail(409, "assistant changed")
		return
	}
	if _, err = h.save(ctx, key, topics, rev); err != nil {
		fail(409, "directory changed, retry with same id")
		return
	}
	respond(result)
}
