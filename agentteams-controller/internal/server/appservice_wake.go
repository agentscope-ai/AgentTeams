package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// These are informer indexes, not selectors sent to the Kubernetes API.
// The Sleeping index loses its entry on wake and regains it on the next sleep.
const wakeIndex = "agentteams.matrixWake"

func wakeKeys(obj client.Object) []string {
	if !obj.GetDeletionTimestamp().IsZero() {
		return nil
	}
	switch x := obj.(type) {
	case *v1.Worker:
		if x.Spec.DesiredState() == "Sleeping" && x.Status.MatrixUserID != "" {
			return []string{x.Status.MatrixUserID, x.Status.RoomID}
		}
	case *v1.Human:
		return []string{x.Status.MatrixUserID}
	case *v1.Team:
		keys := []string{x.Status.TeamRoomID, x.Status.LeaderDMRoomID, "team:" + x.Name, "team:" + x.Spec.EffectiveTeamName(x.Name)}
		for _, m := range x.Status.Members {
			keys = append(keys, m.MatrixUserID, m.RoomID)
		}
		return keys
	}
	return nil
}

func IndexWakeRoutes(ctx context.Context, index client.FieldIndexer) error {
	for _, obj := range []client.Object{&v1.Worker{}, &v1.Human{}, &v1.Team{}} {
		if err := index.IndexField(ctx, obj, wakeIndex, wakeKeys); err != nil {
			return err
		}
	}
	return nil
}

func (h *AppserviceHandler) lookup(ctx context.Context, key string, list client.ObjectList) error {
	opts := []client.ListOption{client.InNamespace(h.namespace)}
	if h.indexed {
		opts = append(opts, client.MatchingFields{wakeIndex: key})
	}
	return h.client.List(ctx, list, opts...)
}

func (e matrixEvent) implicitInput() bool {
	c := e.Content
	body := strings.TrimSpace(c.Body)
	return c.MsgType == "m.text" && body != "" && !strings.HasPrefix(body, "/") &&
		c.Edit == nil && c.Internal == nil && c.Progress == nil && c.Trigger == nil &&
		c.Control == nil && c.Answer == nil && (c.Mentions == nil || !c.Mentions.Room)
}

func (h *AppserviceHandler) routeWake(ctx context.Context, room, sender, target string) error {
	if !strings.HasPrefix(room, "!") || len(room) > 255 || !strings.HasPrefix(sender, "@") {
		return nil
	}
	key := room
	if target != "" {
		if !strings.HasPrefix(target, "@") {
			return nil
		}
		key = target
	}
	var workers v1.WorkerList
	if err := h.lookup(ctx, key, &workers); err != nil {
		return err
	}
	var candidate *v1.Worker
	for i := range workers.Items {
		w := &workers.Items[i]
		if slices.Contains(wakeKeys(w), key) {
			if candidate != nil {
				return nil
			}
			candidate = w
		}
	}
	if target != "" && (candidate == nil || h.alreadyWoken(candidate)) {
		return nil // A directed message to an awake Worker ends at the local index.
	}
	if target != "" && candidate.Status.RoomID == room {
		return h.wake(ctx, candidate)
	}
	var teams v1.TeamList
	if err := h.lookup(ctx, room, &teams); err != nil {
		return err
	}
	for i := range teams.Items {
		t := &teams.Items[i]
		if !slices.Contains(wakeKeys(t), room) {
			continue
		}
		if target != "" {
			for _, m := range t.Status.Members {
				if m.Name == candidate.Name && m.MatrixUserID == target && isTeamMemberRef(t, m.Name) &&
					(m.Role == roleTeamWorker || m.Role == roleTeamLeader) &&
					(room == m.RoomID || room == t.Status.TeamRoomID || (room == t.Status.LeaderDMRoomID && m.Role == roleTeamLeader)) {
					return h.wake(ctx, candidate)
				}
			}
			return nil
		}
	}
	var humans v1.HumanList
	if err := h.lookup(ctx, sender, &humans); err != nil {
		return err
	}
	for i := range humans.Items {
		human := &humans.Items[i]
		if !slices.Contains(wakeKeys(human), sender) {
			continue
		}
		if candidate != nil && candidate.Status.RoomID == room {
			return h.wake(ctx, candidate)
		}
		for j := range teams.Items {
			t := &teams.Items[j]
			if !t.DeletionTimestamp.IsZero() {
				continue
			}
			if room == t.Status.TeamRoomID || (room == t.Status.LeaderDMRoomID && teamAdminHuman(t, human)) {
				return h.wakeLeader(ctx, t, human, room, target, wakeHint{})
			}
		}
		if h.archives == nil || h.archives.deps.OSS == nil {
			return nil
		}
		hint, err := h.roomHint(ctx, room)
		if err != nil || hint.key == "" {
			return err
		}
		var owners v1.TeamList
		if err := h.lookup(ctx, hint.key, &owners); err != nil {
			return err
		}
		for j := range owners.Items {
			t := &owners.Items[j]
			if slices.Contains(wakeKeys(t), hint.key) {
				return h.wakeLeader(ctx, t, human, room, target, hint)
			}
		}
		return nil
	}
	return nil
}

// A cached room hint only narrows the lookup. Check ownership in storage
// before acting on a sleeping Leader. Never trust room metadata alone.
type wakeHint struct {
	key, task, owner string
	until            time.Time
}

func (h *AppserviceHandler) roomHint(ctx context.Context, room string) (wakeHint, error) {
	value, err, _ := h.flight.Do("meta:"+room, func() (any, error) {
		if v, ok := h.rooms.Get(room); ok && h.now().Before(v.(wakeHint).until) {
			return v, nil
		}
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		token, err := h.archives.adminToken(ctx)
		if err != nil {
			return nil, err
		}
		code, body, err := h.archives.request(ctx, token, http.MethodGet, taskRoomPath(room, "archive"))
		if err != nil {
			return nil, err
		}
		hint := wakeHint{until: h.now().Add(30 * time.Second)}
		if code == http.StatusOK {
			var state taskRoomArchiveStatus
			if err := json.Unmarshal(body, &state); err != nil {
				return nil, err
			}
			meta := state.Meta
			switch meta["roomKind"] {
			case "task_room":
				if id := coordinationString(meta, "taskId"); state.IsTask && coordinationSafeID.MatchString(id) {
					hint.key, hint.task = "team:"+coordinationString(meta, "teamName"), id
				}
			case "assistant_topic":
				if id := coordinationString(meta, "assistantId"); strings.HasPrefix(id, "@") {
					hint.key, hint.owner = id, coordinationString(meta, "ownerId")
				}
			}
		} else if code != http.StatusNotFound {
			return nil, fmt.Errorf("Matrix wake route returned HTTP %d", code)
		}
		if hint.key != "" {
			hint.until = h.now().Add(5 * time.Minute)
		}
		h.rooms.Add(room, hint)
		return hint, nil
	})
	if err != nil {
		return wakeHint{}, err
	}
	return value.(wakeHint), nil
}

func (h *AppserviceHandler) wakeLeader(ctx context.Context, team *v1.Team, human *v1.Human, room, target string, hint wakeHint) error {
	name := ""
	for _, member := range team.Spec.WorkerMembers {
		if member.Role == roleTeamLeader {
			if name != "" {
				return nil
			}
			name = member.Name
		}
	}
	if name == "" {
		return nil
	}
	var w v1.Worker
	if err := h.client.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: name}, &w); err != nil {
		return client.IgnoreNotFound(err)
	}
	if w.Spec.DesiredState() != "Sleeping" || w.Status.MatrixUserID == "" || (target != "" && target != w.Status.MatrixUserID) || h.alreadyWoken(&w) {
		return nil
	}
	if hint.key == "" {
		return h.wake(ctx, &w)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	assistant := AssistantHandler{deps: h.archives.deps}
	if hint.task != "" {
		scope := team.Spec.EffectiveTeamName(team.Name)
		if !coordinationStorageTeamSafe(scope) {
			return nil
		}
		var task struct {
			ID   string `json:"task_id"`
			Kind string `json:"task_kind"`
			Room string `json:"room_id"`
		}
		if _, err := assistant.load(ctx, taskMetaKeys(hint.task, scope)[0], &task); err != nil {
			return err
		}
		if task.ID == hint.task && task.Room == room && task.Kind == "main" {
			return h.wake(ctx, &w)
		}
		return nil
	}
	if !teamAdminHuman(team, human) || human.Status.MatrixUserID != hint.owner || w.Status.MatrixUserID != hint.key || team.Status.LeaderDMRoomID == "" {
		return nil
	}
	recipient := service.TeamAssistantRecipient(hint.owner, string(human.UID))
	if team.Status.AssistantRecipient != recipient {
		return nil
	}
	prefix := "teams/" + team.Name + "/roles/leader/users/" + recipient
	var topics []assistantTopic
	if _, err := assistant.load(ctx, assistantTopicKey(prefix, team.Status.LeaderDMRoomID, hint.key, string(w.UID)), &topics); err != nil {
		return err
	}
	for _, topic := range topics {
		if topic.RoomID == room && !topic.Deleted && !topic.Deleting && topic.ArchivedAt == 0 {
			return h.wake(ctx, &w)
		}
	}
	return nil
}

// The informer can briefly expose the pre-write snapshot. Do not suppress a
// later sleep, even if it happens within milliseconds of the previous wake.
func (h *AppserviceHandler) alreadyWoken(w *v1.Worker) bool {
	version, ok := h.woken.Get(w.UID)
	return w.UID != "" && w.ResourceVersion != "" && ok && version == w.ResourceVersion
}

func (h *AppserviceHandler) wake(ctx context.Context, w *v1.Worker) error {
	if w.Spec.DesiredState() != "Sleeping" || !w.DeletionTimestamp.IsZero() {
		return nil
	}
	// A stale snapshot conflicts rather than overwriting a stop or a new
	// identity. The homeserver retries failures with a fresh snapshot.
	_, err, _ := h.flight.Do("worker:"+w.Name+":"+w.ResourceVersion, func() (any, error) {
		if h.alreadyWoken(w) {
			return nil, nil
		}
		version := w.ResourceVersion
		now := h.now().UTC().Format(time.RFC3339)
		if isLastActiveNewer(now, w.Status.LastActiveAt) {
			w.Status.LastActiveAt = now
			if err := h.client.Status().Update(ctx, w); err != nil {
				return nil, err
			}
		}
		running := "Running"
		w.Spec.State = &running
		if err := h.client.Update(ctx, w); err != nil {
			return nil, err
		}
		h.woken.Add(w.UID, version)
		return nil, nil
	})
	return err
}
