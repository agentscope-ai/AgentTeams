package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

// Keep accepted text in the worker's private runtime scope. Never copy it to
// the shared plan, notifications, or a spec that could later be reassigned.
type acceptedSupplement struct {
	Event string `json:"event"`
	Text  string `json:"text"`
}

func supplementKey(worker, team, task, room string) string {
	prefix := "agents/" + worker
	return prefix + "/runtime/matrix/supplements/" + service.WorkerTaskSessionKey(prefix, team, task) + "/" + service.WorkerMatrixEventKey(room, task) + ".json"
}

func saveTaskSupplement(ctx context.Context, store oss.StorageClient, worker, team, task string, input service.WorkerMatrixInput) error {
	c := input.Input.Content
	body, _ := c["body"].(string)
	if input.Input.Type != service.GroupControlEvent || c["action"] != "steer" || strings.TrimSpace(body) == "" ||
		(c["msgtype"] != nil && c["msgtype"] != "m.text") || c["url"] != nil || c["file"] != nil {
		return nil
	}
	key := supplementKey(worker, team, task, input.RoomID)
	writer, ok := store.(interface {
		conditionalWriter
		createIfAbsentWriter
	})
	if !ok {
		return oss.ErrConditionalUnsupported
	}
	for range 4 {
		data, err := store.GetObject(ctx, key)
		var entries []acceptedSupplement
		missing := errors.Is(err, os.ErrNotExist)
		if !missing {
			if err != nil {
				return err
			}
			if err = json.Unmarshal(data, &entries); err != nil {
				return err
			}
			for _, e := range entries {
				if e.Event == input.EventID {
					return nil
				}
			}
		}
		next, _ := json.Marshal(append(entries, acceptedSupplement{input.EventID, body}))
		if missing {
			err = writer.PutObjectIfNoneMatchStrict(ctx, key, next)
		} else {
			err = writer.PutObjectIfMatchStrict(ctx, key, next, contentETag(data))
		}
		if !errors.Is(err, oss.ErrPreconditionFailed) {
			return err
		}
	}
	return oss.ErrPreconditionFailed
}

type taskBeginAttempt struct {
	projectTaskMeta
	SubmissionID string `json:"submission_id"`
	ReviewID     string `json:"review_id"`
}

// Only follow a contiguous run of the same step and assignee in this plan.
func revisionSupplements(ctx context.Context, store oss.StorageClient, worker, team, room string, node projectTaskMeta, attempts map[string]taskBeginAttempt) (string, error) {
	// A resumed execution keeps its task ID and has no revision link.
	chain := []string{node.TaskID}
	for node.StepID != "" && node.AssignedTo != "" {
		previous := node.RevisionOf
		if previous == "" {
			previous = node.ReworkOf
		}
		old, ok := attempts[previous]
		if previous == "" || !ok || old.TaskID != previous || old.StepID != node.StepID || old.AssignedTo != node.AssignedTo {
			break
		}
		if len(chain) > len(attempts) {
			return "", service.ErrWorkerStateInvalid
		}
		chain = append(chain, previous)
		node = old.projectTaskMeta
	}
	var lines []string
	for i := len(chain) - 1; i >= 0; i-- {
		data, err := store.GetObject(ctx, supplementKey(worker, team, chain[i], room))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		var entries []acceptedSupplement
		if err = json.Unmarshal(data, &entries); err != nil {
			return "", err
		}
		for _, entry := range entries {
			lines = append(lines, entry.Text)
		}
	}
	return strings.Join(lines, "\n"), nil
}
