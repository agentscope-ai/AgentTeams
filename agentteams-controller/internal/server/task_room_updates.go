package server

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

// Room updates are presentation only. The saved overview and the current
// review per execution are their durable sources. On a lost send or CAS
// response, the normal task scan retries the same Matrix transaction.
type taskRoomUpdate struct {
	actor, txn  string
	content     map[string]any
	acknowledge func(plan map[string]any, event string) bool
}

func (h *ProjectHandler) publishTaskRoomUpdate(ctx context.Context, key string, main map[string]any, update taskRoomUpdate) bool {
	strict, ok := h.oss.(conditionalWriter)
	if !ok || h.coordination == nil || main["status"] == "cancelled" {
		return false
	}
	plan := coordinationMap(main, "task_plan")
	room := coordinationString(main, "room_id")
	if room == "" || room != plan["room_id"] {
		return false
	}

	// Keep the usual ordering on a healthy server, with a short budget
	// independent of Matrix's longer control-message timeout.
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	event, err := h.coordination.sendMatrixContent(ctx, authpkg.RoleTeamLeader, update.actor, room, update.txn, update.content, true)
	if err != nil {
		return false
	}
	for attempt := 0; attempt < 3; attempt++ {
		latest, _, body, err := h.readTaskPlan(ctx, key, coordinationString(plan, "id"))
		if err != nil || latest["room_id"] != room {
			return false
		}
		saved := coordinationMap(latest, "task_plan")
		if !update.acknowledge(saved, event) {
			return true
		}
		next, _ := json.Marshal(latest)
		if len(next) > taskMetaCommitMaxBytes {
			return false
		}
		err = strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(body))
		if errors.Is(err, oss.ErrPreconditionFailed) {
			continue
		}
		return err == nil
	}
	return false
}

func (h *ProjectHandler) publishTaskOverview(ctx context.Context, key string, main map[string]any, plan taskPlan) {
	h.publishTaskRoomUpdate(ctx, key, main, taskRoomUpdate{
		actor: plan.ActorName, txn: "task-plan-overview:" + plan.ID,
		content: taskBusinessText(plan.Request.Overview, plan.RunID),
		acknowledge: func(saved map[string]any, event string) bool {
			if coordinationString(saved, "overview_event_id") != "" {
				return false
			}
			saved["overview_event_id"] = event
			return true
		},
	})
}

func (h *ProjectHandler) publishTaskReview(ctx context.Context, key string, main, child map[string]any, review taskReview) {
	id := coordinationString(child, "task_id")
	pending := coordinationMap(coordinationMap(main, "task_plan"), "pending_reviews")
	if pending[id] != review.ID {
		return
	}
	_, leader := parseActor(review.Actor)
	sent := h.publishTaskRoomUpdate(ctx, key, main, taskRoomUpdate{
		actor: leader, txn: "task-review:" + review.ID,
		content: taskReviewContent(main, child, review),
		acknowledge: func(saved map[string]any, _ string) bool {
			reviews := coordinationMap(saved, "pending_reviews")
			if reviews[id] != review.ID {
				return false
			}
			delete(reviews, id)
			if len(reviews) == 0 {
				delete(saved, "pending_reviews")
			}
			return true
		},
	})
	if sent {
		delete(pending, id)
	}
}
