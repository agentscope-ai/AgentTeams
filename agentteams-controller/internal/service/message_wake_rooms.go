package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

// Cached hints only narrow the lookup. Verify current ownership in storage
// before waking a sleeping Leader, including on a cache hit.
type wakeHint struct {
	key, task, owner string
	until            time.Time
}

func (r *MessageWakeRouter) dynamicRecipient(ctx context.Context, room string, human *v1.Human, target *v1.Worker, now time.Time) (*v1.Worker, error) {
	if r.matrix == nil || r.store == nil {
		return nil, nil
	}
	hint, err := r.roomHint(ctx, room, now)
	if err != nil || hint.key == "" {
		return nil, err
	}
	var owners v1.TeamList
	if err := r.lookup(ctx, hint.key, &owners); err != nil || len(owners.Items) != 1 {
		return nil, err
	}
	team := &owners.Items[0]
	// Explicit mentions retain their exact recipient. Only implicit Human
	// messages route to the default Leader (including assistant topics).
	w := target
	if target == nil {
		w, err = r.leader(ctx, team)
	} else if hint.task == "" || wakeMember(team, target) == nil {
		return nil, nil
	}
	if err != nil || !r.pending(w) {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ok, err := r.ownsRoom(ctx, hint, room, team, human, w)
	if !ok || err != nil {
		return nil, err
	}
	return w, nil
}

func (r *MessageWakeRouter) roomHint(ctx context.Context, room string, now time.Time) (wakeHint, error) {
	value, err, _ := r.flight.Do("meta:"+room, func() (any, error) {
		if v, ok := r.rooms.Get(room); ok && now.Before(v.(wakeHint).until) {
			return v, nil
		}
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		state, err := r.matrix.LookupRoom(ctx, room)
		if err != nil {
			return nil, err
		}
		hint := wakeHint{until: now.Add(30 * time.Second)}
		meta := state.Meta
		switch meta["roomKind"] {
		case "task_room":
			team, _ := meta["teamName"].(string)
			id, _ := meta["taskId"].(string)
			if state.IsTask && team != "" && CoordinationSafeID.MatchString(id) {
				hint.key, hint.task = "team:"+team, id
			}
		case "assistant_topic":
			if id, _ := meta["assistantId"].(string); strings.HasPrefix(id, "@") {
				hint.key = id
				hint.owner, _ = meta["ownerId"].(string)
			}
		}
		if hint.key != "" {
			hint.until = now.Add(5 * time.Minute)
		}
		r.rooms.Add(room, hint)
		return hint, nil
	})
	if err != nil {
		return wakeHint{}, err
	}
	return value.(wakeHint), nil
}

func (r *MessageWakeRouter) ownsRoom(ctx context.Context, hint wakeHint, room string, team *v1.Team, human *v1.Human, w *v1.Worker) (bool, error) {
	if hint.task != "" {
		scope := team.Spec.EffectiveTeamName(team.Name)
		if !StorageTeamSafe(scope) {
			return false, nil
		}
		var task struct {
			ID   string `json:"task_id"`
			Kind string `json:"task_kind"`
			Room string `json:"room_id"`
		}
		if err := r.readJSON(ctx, TeamTaskMetaKey(scope, hint.task), &task); err != nil {
			return false, err
		}
		return task.ID == hint.task && task.Room == room && task.Kind == "main", nil
	}
	if !TeamAdminHuman(team, human) || human.Status.MatrixUserID != hint.owner || w.Status.MatrixUserID != hint.key || team.Status.LeaderDMRoomID == "" {
		return false, nil
	}
	recipient := TeamAssistantRecipient(hint.owner, string(human.UID))
	if team.Status.AssistantRecipient != recipient {
		return false, nil
	}
	prefix := "teams/" + team.Name + "/roles/leader/users/" + recipient
	var topics []AssistantTopic
	if err := r.readJSON(ctx, AssistantTopicKey(prefix, team.Status.LeaderDMRoomID, hint.key, string(w.UID)), &topics); err != nil {
		return false, err
	}
	for _, topic := range topics {
		if topic.RoomID == room && !topic.Deleted && !topic.Deleting && topic.ArchivedAt == 0 {
			return true, nil
		}
	}
	return false, nil
}

func (r *MessageWakeRouter) readJSON(ctx context.Context, key string, out any) error {
	data, err := r.store.GetObject(ctx, key)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}
