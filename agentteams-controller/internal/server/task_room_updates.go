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

func (h *TaskHandler) publishTaskRoomUpdate(ctx context.Context, key string, main map[string]any, update taskRoomUpdate) bool {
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

func (h *TaskHandler) publishTaskOverview(ctx context.Context, key string, main, plan map[string]any, overview string) bool {
	return h.publishTaskRoomUpdate(ctx, key, main, taskRoomUpdate{
		actor: coordinationString(plan, "actor_name"), txn: "task-plan-overview:" + coordinationString(plan, "id"),
		content: taskBusinessText(overview, coordinationString(plan, "run_id")),
		acknowledge: func(saved map[string]any, event string) bool {
			if coordinationString(saved, "overview_event_id") != "" {
				return false
			}
			saved["overview_event_id"] = event
			return true
		},
	})
}

func (h *TaskHandler) publishTaskReview(ctx context.Context, key string, main, child map[string]any, review taskReview) {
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

// Publish plan changes in commit order using the same retry mechanism as
// the initial overview. Only the announcement is retried on a lost response.
func (h *TaskHandler) publishPlanMessages(ctx context.Context, key string, main map[string]any) bool {
	saved := coordinationMap(main, "task_plan")
	overview := coordinationString(coordinationMap(saved, "request"), "overview")
	actor := coordinationString(saved, "actor_name")
	if overview != "" && coordinationString(saved, "overview_event_id") == "" {
		if !h.publishTaskOverview(ctx, key, main, saved, overview) {
			return false
		}
	}
	rounds, _ := saved["pending_amendments"].([]any)
	for _, raw := range rounds {
		round, _ := raw.(string)
		change := coordinationMap(coordinationMap(main, "task_plan_amendments"), round)
		note := coordinationString(change, "note")
		if note == "" {
			return false
		}
		sent := h.publishTaskRoomUpdate(ctx, key, main, taskRoomUpdate{
			actor: actor, txn: "task-amendment:" + round,
			content: taskBusinessText(note, coordinationString(change, "run_id")),
			acknowledge: func(saved map[string]any, _ string) bool {
				pending, _ := saved["pending_amendments"].([]any)
				if len(pending) == 0 || pending[0] != round {
					return false
				}
				if len(pending) == 1 {
					delete(saved, "pending_amendments")
				} else {
					saved["pending_amendments"] = pending[1:]
				}
				return true
			},
		})
		if !sent {
			return false
		}
	}
	return true
}

// Send the context of a mention first, including on recovery. A pending
// review only concerns its own replacement, never unrelated parallel work.
func (h *TaskHandler) publishAssignmentContext(ctx context.Context, e coordinationEvent, main map[string]any) bool {
	key := coordinationPlanPath(e, "meta.json")
	if !h.publishPlanMessages(ctx, key, main) {
		return false
	}
	pending := coordinationMap(coordinationMap(main, "task_plan"), "pending_reviews")
	if len(pending) == 0 {
		return true
	}
	nodes, _ := main["tasks"].([]any)
	for _, raw := range nodes {
		node, _ := raw.(map[string]any)
		if node["task_id"] != e.TaskID {
			continue
		}
		prior := coordinationString(node, "revision_of")
		return prior == "" || pending[prior] == nil
	}
	return true
}
