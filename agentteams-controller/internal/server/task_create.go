package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskpresentation"
)

const repeatedTaskRequestMessage = "A distinct input repeats the original request without amending it. Use its own inputId for independent work; do not pass it as relatedInputIds. No new Task was registered by this call."

const taskCreateReceiptPrefix = "control/task-create-receipts/"

var idempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

type taskCreateReceipt struct {
	Digest string          `json:"digest"`
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

// taskCreateDigest is the request fingerprint protected by Idempotency-Key.
// It covers every input that can change the registered Task or its handoff.
func taskCreateDigest(source, user, room, leader, title, spec, projectID string, related []string) string {
	payload, _ := json.Marshal(struct {
		Source    string   `json:"source"`
		User      string   `json:"user"`
		Room      string   `json:"room"`
		Leader    string   `json:"leader"`
		Title     string   `json:"title"`
		Spec      string   `json:"spec"`
		ProjectID string   `json:"project_id,omitempty"`
		Related   []string `json:"related,omitempty"`
	}{source, user, room, leader, title, spec, projectID, related})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// storeTaskCreateReceipt persists the response for an Idempotency-Key so a
// retried create can replay it instead of creating another Task. A storage
// failure must not fail a Task that is already registered; the caller simply
// loses the replay guarantee for that request.
func (h *TaskHandler) storeTaskCreateReceipt(ctx context.Context, key, digest string, status int, response any) {
	if h.oss == nil {
		return
	}
	body, err := json.Marshal(response)
	if err != nil {
		return
	}
	raw, err := json.Marshal(taskCreateReceipt{Digest: digest, Status: status, Body: body})
	if err != nil {
		return
	}
	_ = h.oss.PutObjectIfAbsent(ctx, key, raw)
}

// CreateTask preserves the incoming request before Leader planning. Source
// identity is supplied by native tool context, never an Agent-facing parameter.
func (h *TaskHandler) CreateTask(w http.ResponseWriter, r *http.Request) {
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil || (caller.Role != authpkg.RoleManager && caller.Role != authpkg.RoleTeamLeader) || (caller.ServiceAccountNamespace != "" && caller.ServiceAccountNamespace != h.namespace) {
		writeError(w, 403, "registered Manager or owning Leader required to create a main task")
		return
	}
	var input struct {
		Title          string   `json:"title"`
		Spec           string   `json:"spec"`
		Leader         string   `json:"leader"`
		ProjectID      string   `json:"projectId,omitempty"`
		RelatedSources []string `json:"relatedSources,omitempty"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil {
		writeError(w, 400, "invalid task creation request")
		return
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		writeError(w, 400, "invalid task creation request")
		return
	}
	input.Title = strings.TrimSpace(input.Title)
	input.ProjectID = strings.TrimSpace(input.ProjectID)
	if input.Title == "" || input.Leader == "" {
		writeError(w, 400, "title and registered Leader required")
		return
	}
	if input.ProjectID != "" && !coordinationSafeID.MatchString(input.ProjectID) {
		writeError(w, 400, "invalid project id")
		return
	}
	source, user, room := r.Header.Get("X-AgentTeams-Origin-Event-ID"), r.Header.Get("X-AgentTeams-Requester-User-ID"), r.Header.Get("X-AgentTeams-Requester-Room-ID")
	if source == "" || !strings.HasPrefix(user, "@") || !strings.HasPrefix(room, "!") {
		writeError(w, 400, "original conversation context unavailable; use the native task tool")
		return
	}
	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idempotencyKey != "" && !idempotencyKeyPattern.MatchString(idempotencyKey) {
		writeError(w, 400, "invalid Idempotency-Key")
		return
	}
	if h.coordination == nil {
		writeError(w, 503, "task handoff unavailable")
		return
	}
	resolved, handoffStatus, message := h.resolveTaskHandoff(r.Context(), caller, input.Leader, source, room, user, input.Spec)
	if handoffStatus != 0 {
		writeError(w, handoffStatus, message)
		return
	}
	event := resolved
	var captured taskSourceCapture
	original, sourceStatus := h.coordination.captureTaskSource(r.Context(), taskSourceKind(caller), resolved.ActorName, room, source, user, &captured)
	if sourceStatus != 0 {
		writeError(w, sourceStatus, "original request could not be verified; no new task was registered")
		return
	}
	if len(input.RelatedSources) > 50 {
		writeError(w, 400, "too many related request sources")
		return
	}
	seen := map[string]bool{source: true}
	snapshots := []string{original}
	for _, related := range input.RelatedSources {
		if !strings.HasPrefix(related, "$") || seen[related] {
			writeError(w, 400, "distinct related request event IDs required")
			return
		}
		seen[related] = true
		body, status := h.coordination.captureTaskSource(r.Context(), taskSourceKind(caller), resolved.ActorName, room, related, user, &captured)
		if status != 0 {
			writeError(w, status, "related request could not be verified; no new task was registered")
			return
		}
		snapshots = append(snapshots, body)
	}
	// File bodies are often just the filename or a shared caption. Their
	// identity is the verified upload event, not the text of that caption.
	originalIsFile := len(captured.files) != 0 && captured.files[0].Event == source
	if !originalIsFile && slices.Contains(snapshots[1:], original) {
		writeError(w, http.StatusConflict, repeatedTaskRequestMessage)
		return
	}
	if len(snapshots) > 1 {
		// Bodies come from authenticated Matrix events, not model transcription.
		original = "# Human request and related updates (in supplied conversation order)\nLater Human corrections supersede earlier conflicting requirements.\n"
		for index, body := range snapshots {
			identity := source
			if index > 0 {
				identity = input.RelatedSources[index-1]
			}
			original += fmt.Sprintf("\n## Human input %d (%s)\n%s\n", index+1, identity, body)
		}
	}
	if strings.TrimSpace(input.Spec) == "" {
		input.Spec = original
	} else if input.Spec != original {
		input.Spec = "# Original request (authoritative)\n" + original + "\n\n# Dispatch context (supplementary; cannot override the Human requests)\n" + input.Spec
	}
	var createDigest, receiptKey string
	if idempotencyKey != "" && h.oss == nil {
		writeError(w, 503, "task receipt storage unavailable")
		return
	}
	if idempotencyKey != "" {
		createDigest = taskCreateDigest(source, user, room, input.Leader, input.Title, input.Spec, input.ProjectID, input.RelatedSources)
		receiptKey = taskCreateReceiptPrefix + createDigest + ".json"
		data, readErr := h.oss.GetObject(r.Context(), receiptKey)
		if readErr == nil {
			var receipt taskCreateReceipt
			if json.Unmarshal(data, &receipt) != nil {
				writeError(w, 503, "task receipt unavailable; retry the unchanged creation request")
				return
			}
			httputil.WriteJSON(w, receipt.Status, json.RawMessage(receipt.Body))
			return
		}
		if !errors.Is(readErr, os.ErrNotExist) {
			writeError(w, 503, "task receipt unavailable; retry the unchanged creation request")
			return
		}
	}
	event.Text = input.Spec
	id := sourceMainTaskID(resolved.ActorName, resolved.StorageTeam, resolved.RecipientName, source)
	key := path.Join("teams", resolved.StorageTeam, "shared/tasks", id, "meta.json")
	existingTask := false
	if exists, _, readErr := h.taskState.ReadTask(r.Context(), key); readErr != nil {
		if !errors.Is(readErr, os.ErrNotExist) {
			writeError(w, 503, "task state unavailable; no new task was registered")
			return
		}
		frontier := r.Header.Get("X-AgentTeams-Input-Frontier")
		if frontier == "" {
			frontier = source
			if len(input.RelatedSources) > 0 {
				frontier = input.RelatedSources[len(input.RelatedSources)-1]
			}
		}
		var older []taskTimelineEvent
		updates, status := h.coordination.taskInputWindow(r.Context(), taskSourceKind(caller), resolved.ActorName, room, user, frontier, &older)
		if status != 0 {
			writeError(w, status, "current conversation could not be verified; no new task was registered")
			return
		}
		if len(updates) > 0 {
			httputil.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "outcome": "input_changed", "sourceEventId": source, "noTaskRegistered": true, "inputs": updates})
			return
		}
		if len(captured.files) == 0 && captured.text != "" {
			if frontier != captured.event {
				// A trusted input frontier can advance past the selected message.
				// Match only against uploads preceding that message.
				index := slices.IndexFunc(older, func(e taskTimelineEvent) bool { return e.ID == captured.event })
				if index < 0 {
					older = nil
				} else {
					older = older[index+1:]
				}
			}
			file, status := h.coordination.referencedSourceFile(r.Context(), taskSourceKind(caller), resolved.ActorName, room, user, captured, older)
			if status != 0 {
				writeError(w, status, "cannot uniquely verify the attachment; reply directly to one file uploaded by the requester or select the original file events")
				return
			}
			if file != nil {
				captured.files = append(captured.files, *file)
			}
		}
	} else if len(exists) == 0 {
		writeError(w, 503, "task state unavailable")
		return
	} else {
		existingTask = true
	}
	event.Tasks = []mainTaskRequest{{TaskID: id, Title: input.Title, Spec: input.Spec}}
	files := captured.files
	if !existingTask && len(files) > 0 {
		digest, status := h.prepareSourceFiles(r.Context(), taskSourceKind(caller), resolved.ActorName, id, files)
		if status != 0 {
			message := "source attachment unavailable or invalid; task handoff stopped"
			if status == http.StatusConflict {
				message = "source files conflict; choose one upload or use distinct filenames"
			}
			writeError(w, status, message)
			return
		}
		event.Tasks[0].sourceFiles = digest
		event.Tasks[0].sourceCount = len(files)
	}
	var admission coordinationAdmission
	var err error
	directLeader := caller.Role == authpkg.RoleTeamLeader
	if directLeader {
		event, err = h.coordination.resolve(r.Context(), event, caller)
		if err == nil {
			err = h.coordination.registerHandoffTasks(r.Context(), event)
		}
		admission = coordinationAdmission{Accepted: err == nil, Recipient: event.RecipientName}
	} else {
		admission, err = h.coordination.enqueue(r.Context(), event, caller)
	}
	if err != nil {
		var failure *coordinationAdmissionError
		if errors.As(err, &failure) {
			writeError(w, failure.Status, failure.Message)
		} else {
			writeError(w, 503, "task handoff unavailable")
		}
		return
	}
	notification := taskNotificationStatus{Status: "queued", Recipient: admission.Recipient, EventID: admission.EventID}
	if directLeader {
		notification = h.flushTaskNotification(r.Context(), key, "handoff")
	} else if saved := h.flushTaskNotification(r.Context(), key, "handoff"); saved.Status == "queued" {
		notification = saved
	}
	data, _, err := h.taskState.ReadTask(r.Context(), key)
	var task map[string]any
	if err != nil || json.Unmarshal(data, &task) != nil {
		writeError(w, 503, "task registered; retry the unchanged creation request to obtain its receipt")
		return
	}

	status := 201
	if admission.Reused || existingTask {
		status = 200
	}
	nextAction := "Task system has registered the original request and queued its handoff to the Team Leader. Do not send another handoff message."
	if directLeader {
		nextAction = "Task registered. Planning continues in its Task room; end this intake turn. Do not plan here or send another handoff."
	}
	resource := publicTaskResource(id, resolved.StorageTeam, task)
	response := struct {
		SourceEventID string                 `json:"sourceEventId"`
		Task          taskResource           `json:"task"`
		Notification  taskNotificationStatus `json:"notification"`
		NextAction    string                 `json:"nextAction"`
		DisplayText   string                 `json:"displayText,omitempty"`
	}{source, resource, notification, nextAction, taskpresentation.CreationNotice(resource.ID, resource.Title, resource.RoomID)}
	if receiptKey != "" {
		h.storeTaskCreateReceipt(r.Context(), receiptKey, createDigest, status, response)
	}
	httputil.WriteJSON(w, status, response)
}

func taskSourceKind(caller *authpkg.CallerIdentity) string {
	if caller.Role == authpkg.RoleTeamLeader {
		return "worker"
	}
	return "manager"
}

func sourceMainTaskID(actor, team, leader, source string) string {
	identity, _ := json.Marshal([]string{actor, team, leader, source})
	sum := sha256.Sum256(identity)
	return "task-" + hex.EncodeToString(sum[:16])
}

// Resolve the same registered handoff route for creation and its native guard.
func (h *TaskHandler) resolveTaskHandoff(ctx context.Context, caller *authpkg.CallerIdentity, leaderName, source, room, user, spec string) (coordinationEvent, int, string) {
	leader, err := h.coordination.worker(ctx, leaderName)
	if err != nil {
		return coordinationEvent{}, 403, "registered Team Leader required"
	}
	if _, err = h.coordination.memberTeam(ctx, leader.Name, "team_leader", ""); err != nil {
		return coordinationEvent{}, 403, "Leader must identify one owning Team"
	}
	// R2 gate: a Leader that has not proven its Matrix sync consumer is live
	// for the current runtime start cannot receive a durable handoff yet.
	if h.requireMatrixReady && !matrixSyncReadyForWorker(ctx, h.oss, leader) {
		return coordinationEvent{}, 409, "Team Leader Matrix sync not ready; retry unchanged creation request"
	}
	// Worker.Status.RoomID is the registered Manager/Worker conversation.
	// Team.LeaderDMRoomID is private to the Leader and Team Admin.
	if caller.Role == authpkg.RoleManager && !strings.HasPrefix(leader.Status.RoomID, "!") {
		return coordinationEvent{}, 409, "Manager and Team Leader handoff room is not ready"
	}
	event := coordinationEvent{Kind: "handoff", Recipient: leader.Name, OriginEventID: source, RoomID: leader.Status.RoomID, Text: spec, SourceRoute: map[string]any{"channel": "matrix", "target_session": room, "target_user": user}}
	if caller.Role == authpkg.RoleTeamLeader {
		// A persisted binding is authoritative even if Matrix room metadata was removed.
		binding, err := NewTaskRecoveryHandler(h, h.coordination.deps).roomTaskBinding(ctx, room)
		if err != nil {
			return coordinationEvent{}, 503, "task room binding unavailable"
		}
		if binding != nil {
			return coordinationEvent{}, 403, "continue the existing Task in its room"
		}
		event.RoomID = room
	}
	resolved, err := h.coordination.resolve(ctx, event, caller)
	if err != nil {
		return coordinationEvent{}, 403, "task source or Leader route unavailable"
	}
	return resolved, 0, ""
}

// Read the immutable incoming message using the registered dispatch identity.
// A model's summary can supplement this requirement, never replace it.
func (h *CoordinationHandler) taskSourceRequest(ctx context.Context, manager, room, id, requester string) (string, int) {
	return h.taskSourceRequestFor(ctx, "manager", manager, room, id, requester)
}

func (h *CoordinationHandler) taskSourceRequestFor(ctx context.Context, kind, actor, room, id, requester string) (string, int) {
	return h.captureTaskSource(ctx, kind, actor, room, id, requester, nil)
}

func (h *CoordinationHandler) taskMatrixGet(ctx context.Context, kind, actor, endpoint string) (*http.Response, error) {
	if h.deps.Provisioner == nil || h.deps.MatrixConfig.ServerURL == "" {
		return nil, errors.New("Matrix service unavailable")
	}
	token, err := h.deps.Provisioner.AgentMatrixToken(ctx, kind, actor)
	if err != nil {
		return nil, errors.New("Matrix service unavailable")
	}
	target := strings.TrimRight(h.deps.MatrixConfig.ServerURL, "/") + endpoint
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, errors.New("Matrix service unavailable")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return h.http.Do(req)
}

func (h *CoordinationHandler) taskRoomEvent(ctx context.Context, kind, actor, room, id string) (taskTimelineEvent, int) {
	var event taskTimelineEvent
	response, err := h.taskMatrixGet(ctx, kind, actor, "/_matrix/client/v3/rooms/"+url.PathEscape(room)+"/event/"+url.PathEscape(id))
	if err != nil {
		return event, http.StatusServiceUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusNotFound {
		return event, http.StatusForbidden
	}
	if response.StatusCode != http.StatusOK {
		return event, http.StatusServiceUnavailable
	}

	if json.NewDecoder(io.LimitReader(response.Body, 128<<10)).Decode(&event) != nil {
		return event, http.StatusServiceUnavailable
	}
	if event.ID != id || event.Room != room {
		return event, http.StatusForbidden
	}
	return event, 0
}

func (h *CoordinationHandler) captureTaskSource(ctx context.Context, kind, actor, room, id, requester string, capture *taskSourceCapture) (string, int) {
	event, status := h.taskRoomEvent(ctx, kind, actor, room, id)
	if status != 0 {
		return "", status
	}
	if event.Sender != requester || strings.TrimSpace(event.Content.Body) == "" || len(event.Content.Body) > 64<<10 {
		return "", http.StatusForbidden
	}
	switch event.Type {
	case "m.room.message":
		if capture != nil {
			switch {
			case event.hasFile():
				capture.files = append(capture.files, event.sourceFile())
			case event.Content.Msgtype == "m.text":
				capture.event = event.ID
				capture.text = event.Content.Body
				capture.relation = event.Content.Relation
			}
		}
		if event.Content.Msgtype != "" {
			return event.Content.Body, 0
		}
	case service.GroupControlEvent:
		if status := h.promotedTaskSourceStatus(ctx, kind, actor, room, id, requester, event.Content.Body); status != 0 {
			return "", status
		}
		return event.Content.Body, 0
	}
	return "", http.StatusForbidden
}

// Keep the accepted event's Matrix ID and use the Controller's promotion as
// authority for treating a closed-run supplement as an ordinary user message.
func (h *CoordinationHandler) promotedTaskSourceStatus(ctx context.Context, kind, actor, room, event, requester, body string) int {
	if kind != "worker" {
		return http.StatusForbidden
	}
	worker, err := h.worker(ctx, actor)
	if err != nil || worker.Status.MatrixUserID == "" {
		return http.StatusForbidden
	}
	store := service.WorkerMatrixStore{Storage: h.deps.OSS}
	input, err := store.Input(ctx, worker.Spec.EffectiveWorkerName(worker.Name), service.WorkerMatrixEventKey(room, event))
	if errors.Is(err, os.ErrNotExist) {
		return http.StatusForbidden
	}
	if err != nil {
		return http.StatusServiceUnavailable
	}
	if input.Intent != "message" || input.PromotedFor != worker.Status.MatrixUserID || input.Input.Type != service.GroupControlEvent ||
		input.Input.Sender != requester || !input.MatchesBody(body) {
		return http.StatusForbidden
	}
	return 0
}

func validateTaskOriginCommit(w http.ResponseWriter, current, next []byte) bool {
	before, had := rawJSONField(current, "task_origin")
	after, has := rawJSONField(next, "task_origin")
	if had != has || (had && !sameJSONValue(before, after)) {
		writeError(w, 403, "original task source and dispatch identity are server-owned")
		return false
	}
	if had {
		for _, field := range []string{"source_room_id", "requester", "reply_route", "requester_reply_route", "task_id", "task_kind", "team_id", "handoff_id", "spec", "title", "room_id"} {
			a, hasA := rawJSONField(current, field)
			b, hasB := rawJSONField(next, field)
			if hasA != hasB || (hasA && !sameJSONValue(a, b)) {
				writeError(w, 403, "original task request and reply routes are immutable")
				return false
			}
		}
	}
	return true
}

// A structured tool decision authorizes the pending call. Counting its
// own receipt as a new instruction would invalidate every approved create.
// Preserve edits, free text and malformed controls as ordinary inputs.
func taskApprovalReceipt(raw json.RawMessage, sender, body string) bool {
	var a struct {
		Kind    string
		Actor   string
		Answer  string
		Agent   string `json:"agent_id"`
		Tool    string `json:"tool_name"`
		ID      string `json:"confirmation_id"`
		Context string `json:"context_id"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &a) != nil || a.Kind != "tool_approval" || a.Actor != sender || a.Tool != "task" || a.Context == "" || a.ID == "" {
		return false
	}
	local, _, ok := strings.Cut(a.Agent, ":")
	if !ok || !strings.HasPrefix(local, "@") || strings.ContainsAny(a.ID, " \n\t\r") {
		return false
	}
	return a.Answer == "approved" && (body == "批准请求 "+a.ID || body == local+" 批准请求 "+a.ID)
}

// taskNewerInputsFor compares a native input frontier against the Matrix room's
// current timeline. It never classifies request intent or creates a task.
func (h *CoordinationHandler) taskNewerInputsFor(ctx context.Context, kind, actor, room, requester, frontier string) ([]map[string]string, int) {
	return h.taskInputWindow(ctx, kind, actor, room, requester, frontier, nil)
}

func (h *CoordinationHandler) taskInputWindow(ctx context.Context, kind, actor, room, requester, frontier string, older *[]taskTimelineEvent) ([]map[string]string, int) {
	if !strings.HasPrefix(frontier, "$") {
		return nil, http.StatusBadRequest
	}
	types := []string{"m.room.message"}
	if kind == "worker" {
		types = append(types, service.GroupControlEvent)
	}
	filter, _ := json.Marshal(map[string]any{"senders": []string{requester}, "types": types})
	query := url.Values{"dir": {"b"}, "limit": {"51"}, "filter": {string(filter)}}
	response, err := h.taskMatrixGet(ctx, kind, actor, "/_matrix/client/v3/rooms/"+url.PathEscape(room)+"/messages?"+query.Encode())
	if err != nil {
		return nil, http.StatusServiceUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, http.StatusServiceUnavailable
	}
	var page struct {
		Chunk []taskTimelineEvent `json:"chunk"`
	}
	if json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&page) != nil {
		return nil, http.StatusServiceUnavailable
	}
	var updates []map[string]string
	for i, event := range page.Chunk {
		if !strings.HasPrefix(event.ID, "$") || event.Sender != requester {
			return nil, http.StatusServiceUnavailable
		}
		if event.Type == service.GroupControlEvent {
			status := h.promotedTaskSourceStatus(ctx, kind, actor, room, event.ID, requester, event.Content.Body)
			if status == http.StatusForbidden {
				continue
			}
			if status != 0 {
				return nil, status
			}
		} else if event.Type != "m.room.message" {
			return nil, http.StatusServiceUnavailable
		}
		if event.ID == frontier {
			if older != nil {
				*older = page.Chunk[i+1:]
			}
			for left, right := 0, len(updates)-1; left < right; left, right = left+1, right-1 {
				updates[left], updates[right] = updates[right], updates[left]
			}
			return updates, 0
		}
		if (event.Type == "m.room.message" && event.Content.Msgtype == "") || strings.TrimSpace(event.Content.Body) == "" || len(event.Content.Body) > 64<<10 || len(updates) >= 50 {
			return nil, http.StatusServiceUnavailable
		}
		if event.Type == "m.room.message" && event.Content.Msgtype == "m.text" && taskApprovalReceipt(event.Content.Answer, requester, event.Content.Body) {
			continue
		}
		updates = append(updates, map[string]string{"eventId": event.ID, "userId": requester, "roomId": room, "body": event.Content.Body})
	}
	return nil, http.StatusServiceUnavailable // Missing frontier is not evidence of freshness.
}
