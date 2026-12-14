package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// serviceNotification is the notify.Message envelope posted by the service
// webhook channel (agentteams-service/internal/kernel/notify). Only fields
// this adapter needs are decoded; unknown fields stay forward compatible.
type serviceNotification struct {
	EventKind string          `json:"event_kind"`
	EventID   string          `json:"event_id"`
	SubjectID string          `json:"subject_id"`
	ProjectID string          `json:"project_uid"`
	TaskID    string          `json:"task_id"`
	Payload   json.RawMessage `json:"payload"`
}

// taskSubmittedNotification is the webhook target for task.submit events.
// The service row is authoritative; the handler resolves the execution
// task room and pings the room Leader so the submitted candidate is
// actually reviewed. Other event kinds are acknowledged without delivery.
func (a *internalAPI) taskSubmittedNotification(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("token")), []byte(a.token)) != 1 {
		http.Error(w, "invalid notification token", http.StatusUnauthorized)
		return
	}
	if a.matrix == nil || a.taskReader == nil {
		http.Error(w, "notification delivery unavailable", http.StatusServiceUnavailable)
		return
	}
	var msg serviceNotification
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&msg); err != nil {
		http.Error(w, "invalid notification", http.StatusBadRequest)
		return
	}
	if msg.EventKind == "task.accept" {
		a.projectServiceAccept(w, r, msg)
		return
	}
	if msg.EventKind != "task.submit" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// Duplicate deliveries are harmless to acknowledge but must not spawn a
	// second review turn: the service keeps retrying until a 2xx response.
	if msg.EventID != "" {
		if _, loaded := a.notified.LoadOrStore(msg.EventID, time.Now()); loaded {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	taskID := strings.TrimSpace(msg.TaskID)
	if taskID == "" {
		taskID = strings.TrimSpace(msg.SubjectID)
	}
	if taskID == "" {
		http.Error(w, "task id required", http.StatusBadRequest)
		return
	}
	roomID, title, leader, submissionID := a.taskRoomForNotification(r.Context(), taskID)
	if roomID == "" {
		slog.Warn("task submitted notification: task room unresolved", "task", taskID)
		http.Error(w, "task room unavailable", http.StatusServiceUnavailable)
		return
	}
	text := "子任务已提交，待验收：" + title + "（task " + taskID
	if submissionID != "" {
		text += "，submission " + submissionID
	}
	text += "）。请按顺序：先调用 teamharness__task action=review_task taskId=" + taskID + " verdict=pass note=...；再调用 teamharness__task action=accept taskId=" + taskID
	if submissionID != "" {
		text += " submissionId=" + submissionID
	}
	text += " note=...。"
	if leader != "" {
		text = leader + " " + text
	}
	// Wake the Leader with a structured Matrix mention: the controller ping
	// previously carried only the "@user" text prefix, so an idle Harness bridge
	// could receive the message without starting a turn (live squad7: the qa
	// task-submitted ping was delivered at 02:08:20 but never woke the Leader
	// until a human nudge carrying m.mentions arrived). m.mentions is the
	// canonical notification list; the plain-text body is unchanged.
	var sendErr error
	if strings.HasPrefix(leader, "@") {
		sendErr = a.matrix.SendNotification(r.Context(), roomID, text, []string{leader})
	} else {
		sendErr = a.matrix.SendMessageAsAdmin(r.Context(), roomID, text)
	}
	if sendErr != nil {
		slog.Warn("task submitted notification: matrix send failed", "task", taskID, "room", roomID, "err", sendErr)
		if msg.EventID != "" {
			a.notified.Delete(msg.EventID)
		}
		http.Error(w, "notification send failed", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true,"delivered":true}`))
}

// taskRoomForNotification reads the service task meta (system claims) and
// resolves the room plus the room registered Leader matrix user id.
func (a *internalAPI) taskRoomForNotification(ctx context.Context, taskID string) (roomID, title, leader, submissionID string) {
	claims := taskforge.Claims{ActorType: taskforge.ActorSystem, ActorID: "controller-notify", Audience: a.claimsAudience, IssuedAt: time.Now().Unix()}
	ctx = taskforge.WithClaims(ctx, claims)
	read := func(id string) map[string]any {
		raw, err := a.taskReader.GetTaskMeta(ctx, id)
		if err != nil {
			return nil
		}
		var meta map[string]any
		if json.Unmarshal(raw, &meta) != nil {
			return nil
		}
		return meta
	}
	meta := read(taskID)
	if meta == nil {
		return "", "", "", ""
	}
	roomID = notificationField(meta, "room_id")
	title = notificationField(meta, "title")
	submissionID = notificationField(meta, "submission_id")
	if roomID == "" {
		if mainID := notificationField(meta, "main_task_id"); mainID != "" {
			if main := read(mainID); main != nil {
				roomID = notificationField(main, "room_id")
				if title == "" {
					title = notificationField(main, "title")
				}
			}
		}
	}
	if roomID == "" {
		return "", title, "", submissionID
	}
	if title == "" {
		title = taskID
	}
	if state, err := a.matrix.GetRoomState(ctx, roomID, "room.meta", "", ""); err == nil && state != nil {
		if lw, ok := state["leaderWorker"].(map[string]any); ok {
			leader = notificationString(lw, "userId")
		}
	}
	return roomID, title, leader, submissionID
}

func notificationString(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}

// notificationField reads a task field from the service task view, which
// keeps protocol residuals (room_id/main_task_id) inside metadata_json.
func notificationField(meta map[string]any, key string) string {
	if v := notificationString(meta, key); v != "" {
		return v
	}
	if md, ok := meta["metadata_json"].(map[string]any); ok {
		return notificationString(md, key)
	}
	return ""
}

// projectServiceAccept projects one service-side acceptance into the main
// plan and reconciles dependents. It is idempotent on the accepted candidate.
func (a *internalAPI) projectServiceAccept(w http.ResponseWriter, r *http.Request, msg serviceNotification) {
	taskID := strings.TrimSpace(msg.TaskID)
	if taskID == "" {
		taskID = strings.TrimSpace(msg.SubjectID)
	}
	if taskID == "" {
		http.Error(w, "task id required", http.StatusBadRequest)
		return
	}
	if a.project == nil {
		http.Error(w, "task projection unavailable", http.StatusServiceUnavailable)
		return
	}
	if err := a.project.ProjectServiceAccept(r.Context(), taskID); err != nil {
		slog.Warn("task accepted notification: projection failed", "task", taskID, "err", err)
		http.Error(w, "task projection failed: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true,"projected":true}`))
}
