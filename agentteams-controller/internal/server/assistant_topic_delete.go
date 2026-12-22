package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

// Only the verified owner's directory can select the target. Reserve it with
// CAS before destructive work. Interrupted deletes stay archived and retryable.
func (h *AssistantHandler) deleteTopic(w http.ResponseWriter, r *http.Request, a assistantRoute, key string, topics []assistantTopic, rev string, resolve func() (assistantRoute, error)) {
	ctx := r.Context()
	q := r.URL.Query()
	id := q.Get("id")
	if !topicRequestID.MatchString(id) || q.Get("mainRoomId") != a.room {
		httputil.WriteError(w, 400, "invalid conversation")
		return
	}
	success := func() { httputil.WriteJSON(w, 200, map[string]any{"id": id, "deleted": true}) }
	for i, t := range topics {
		if t.ID != id {
			continue
		}
		if t.Deleted {
			success()
			return
		}
		if t.ArchivedAt == 0 || t.RoomID == a.room || !strings.HasPrefix(t.RoomID, "!") || strings.ContainsAny(t.RoomID, "/?#") {
			httputil.WriteError(w, 409, "only archived independent conversations can be deleted")
			return
		}
		if h.deps.Provisioner == nil || h.deps.MatrixClient == nil {
			httputil.WriteError(w, 503, "assistant offline")
			return
		}
		token, err := h.deps.Provisioner.AgentMatrixToken(ctx, a.kind, a.name)
		if err != nil || token == "" {
			httputil.WriteError(w, 503, "assistant unavailable")
			return
		}
		archive := NewTaskRoomArchiveHandler(h.deps)
		admin, err := archive.adminToken(ctx)
		if err != nil || admin == "" {
			httputil.WriteError(w, 503, "Matrix unavailable")
			return
		}
		path := "/_synapse/admin/v1/rooms/" + url.PathEscape(t.RoomID)
		exists := func() (bool, error) {
			code, b, e := archive.request(ctx, admin, http.MethodGet, path)
			var state struct {
				Code string `json:"errcode"`
				ID   string `json:"room_id"`
			}
			if e == nil && json.Unmarshal(b, &state) == nil {
				if code == 404 && state.Code == "M_NOT_FOUND" {
					return false, nil
				}
				if code == 200 && state.ID == t.RoomID {
					return true, nil
				}
			}
			return false, errors.New("cannot verify Matrix room")
		}
		present, err := exists()
		if err != nil || !present && (!t.Deleting || !t.SessionPurged) {
			httputil.WriteError(w, 503, "cannot verify conversation room")
			return
		}
		if present {
			meta, e := h.deps.MatrixClient.GetRoomState(ctx, t.RoomID, "room.meta", "", token)
			if e != nil || meta["roomKind"] != "assistant_topic" || meta["assistantId"] != a.agent || meta["ownerId"] != a.user || meta["conversationId"] != id {
				httputil.WriteError(w, 409, "conversation identity mismatch")
				return
			}
		}
		fresh, e := resolve()
		if e != nil || fresh.owner != a.owner || fresh.agent != a.agent || fresh.room != a.room || fresh.runtime != a.runtime {
			httputil.WriteError(w, 409, "assistant changed")
			return
		}
		if !t.Deleting {
			topics[i].Deleting = true
			rev, err = h.save(ctx, key, topics, rev)
			if err != nil {
				httputil.WriteError(w, 409, "directory changed")
				return
			}
		}
		if present {
			if err = h.purgeTopicSession(ctx, a, t.RoomID, token); err != nil {
				httputil.WriteError(w, 503, "session busy or unavailable, retry deletion")
				return
			}
			// Persist the acknowledgement before removing the room. A retry
			// after Matrix deletion can no longer validate live membership.
			if !t.SessionPurged {
				topics[i].SessionPurged = true
				rev, err = h.save(ctx, key, topics, rev)
				if err != nil {
					httputil.WriteError(w, 409, "retry deletion to record session cleanup")
					return
				}
			}
			status, _, e := archive.request(ctx, admin, http.MethodDelete, path)
			if e != nil || status != 200 {
				httputil.WriteError(w, 502, "room deletion failed, retry")
				return
			}
			if remains, e := exists(); e != nil || remains {
				httputil.WriteError(w, 502, "room deletion not confirmed, retry")
				return
			}
		}
		if a.kind == "worker" {
			worker, e := NewCoordinationHandler(h.deps).worker(ctx, a.name)
			if e != nil || worker.Status.MatrixUserID != a.agent {
				httputil.WriteError(w, 409, "assistant changed")
				return
			}
			store := service.WorkerMatrixStore{Storage: h.deps.OSS}
			if e = store.PurgeTopic(ctx, worker.Spec.EffectiveWorkerName(worker.Name), t.RoomID); e != nil {
				httputil.WriteError(w, 503, "retry worker session cleanup")
				return
			}
		}
		// Remember only the idempotency key so a delayed POST cannot recreate the room.
		topics[i] = assistantTopic{ID: id, Deleted: true}
		if _, err = h.save(ctx, key, topics, rev); err != nil {
			httputil.WriteError(w, 409, "retry deletion to finalize")
			return
		}
		success()
		return
	}
	httputil.WriteError(w, 404, "unknown conversation")
}

func (h *AssistantHandler) purgeTopicSession(ctx context.Context, a assistantRoute, room, token string) error {
	handler := newChatContextHandler(h.deps)
	// The recipient route already verified the human's ownership. Resolve the
	// runtime by its registered Matrix ID, including Manager rooms of L1 users.
	target, err := handler.resolveAgent(ctx, a.agent, a.kind == "manager", nil)
	if err != nil || target.kind != a.kind || target.name != a.name {
		return errors.New("runtime unavailable")
	}
	data, _ := json.Marshal(map[string]string{"room_id": room})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+net.JoinHostPort(target.host, target.port)+"/api/v1/chat/context/purge", bytes.NewReader(data))
	if err != nil {
		return err
	}
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte("agentteams:topic-purge:v1:" + room))
	req.Header.Set("Authorization", "Bearer "+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("Content-Type", "application/json")
	handler.http.Transport = h.topicTransport
	handler.http.Timeout = 30 * time.Second
	res, err := handler.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var out struct {
		Purged bool `json:"purged"`
	}
	if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&out) != nil || !out.Purged {
		return errors.New("session not purged")
	}
	return nil
}
