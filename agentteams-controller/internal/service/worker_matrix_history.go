package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
)

const workerMatrixHistoryPage = 8

// ReclaimHistory walks one page of the current Worker's previously retired
// events. Each event must have its own durable terminal proof.
func (s *WorkerMatrixStore) ReclaimHistory(ctx context.Context, name string, start WorkerStart) error {
	state, _, err := s.Load(ctx, name)
	if err != nil || state.ActiveStart != start {
		return err
	}
	cursorKey := state.MemberPrefix + "/runtime/matrix/history-sweep.json"
	var after, cursorETag string
	if data, err := s.Storage.GetObject(ctx, cursorKey); err == nil {
		if err := json.Unmarshal(data, &after); err != nil {
			return err
		}
		cursorETag = workerMatrixETag(data)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	prefix := state.MemberPrefix + "/runtime/matrix/events/"
	objects, next, err := s.Storage.ListObjectsRecursive(ctx, prefix, after, workerMatrixHistoryPage)
	if err != nil {
		return err
	}
	for _, object := range objects {
		key, ok := strings.CutSuffix(object.Name, ".json")
		if !ok {
			continue
		}
		input, etag, err := s.InputSnapshot(ctx, name, key)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrWorkerStateInvalid) {
			continue
		}
		if err != nil {
			return err
		}
		pending, err := input.NeedsPending()
		if err != nil || pending {
			continue
		}
		if slices.Contains(state.Pending, key) {
			// An earlier index CAS may have lost to an unrelated input.
			// Retire rechecks ownership and preserves any backfill anchor.
			err = s.Retire(ctx, name, start, key)
		} else {
			err = s.reclaimMatrixPayload(ctx, key, input, etag)
		}
		if err != nil && !errors.Is(err, ErrWorkerStateConflict) {
			return err
		}
	}
	if next == after {
		return nil
	}
	// Save progress separately so a background page never changes the
	// consumer's cursor ETag. Stop if the Worker was replaced mid-page.
	current, _, err := s.Load(ctx, name)
	if err != nil || current.ActiveStart != start {
		return err
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	return putWorkerRuntimeJSON(ctx, s.Storage, cursorKey, data, cursorETag)
}

func (s *WorkerMatrixStore) reclaimMatrixPayload(ctx context.Context, eventKey string, input *WorkerMatrixInput, etag string) error {
	if input.ContentDigest != "" {
		return nil
	}
	if input.Intent == "message" {
		// A cancellation before any native receipt or checkpoint can
		// leave this event as the only copy of the original message.
		var execution struct {
			State      string    `json:"state"`
			Checkpoint *struct{} `json:"checkpoint"`
		}
		if len(input.Execution) > 0 {
			if err := json.Unmarshal(input.Execution, &execution); err != nil {
				return err
			}
			if execution.State == "failed" || (execution.State == "cancelled" && input.NativeCommit == nil && execution.Checkpoint == nil) {
				return nil
			}
		}
		// Legacy flat result objects can still serve other in-flight messages.
		if err := s.Storage.DeletePrefix(ctx, input.ResultPrefix()); err != nil {
			return err
		}
	}
	content, err := json.Marshal(input.Input.Content)
	if err != nil {
		return err
	}
	input.ContentDigest = matrixPayloadDigest(content)
	if input.PromotedFor != "" {
		body, _ := input.Input.Content["body"].(string)
		input.BodyDigest = matrixPayloadDigest([]byte(body))
	}
	// Keep the routing fields needed for idempotent control RPCs.
	var routing map[string]any
	if input.Intent == "control" {
		routing = map[string]any{}
		if id := input.DigestReceiptID(); id != "" {
			routing["org.agentteams.coordination"] = map[string]any{"channel_meta": map[string]any{
				"teamharness_coordination": map[string]any{"kind": "assistant_digest", "id": id},
			}}
		}
		for _, field := range []string{"action", "targets", "com.agentteams.control"} {
			if value, ok := input.Input.Content[field]; ok {
				routing[field] = value
			}
		}
	}
	input.Input.Content = routing
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	return putWorkerRuntimeJSON(ctx, s.Storage, input.MemberPrefix+"/runtime/matrix/events/"+eventKey+".json", data, etag)
}
