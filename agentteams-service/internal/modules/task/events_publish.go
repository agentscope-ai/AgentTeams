package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/notify"
)

var (
	// ErrInvalidEventKind marks an outbox event kind outside the notify
	// catalog.
	ErrInvalidEventKind = errors.New("task: invalid event_kind")
	// ErrInvalidEventRequest marks a malformed outbox publish request.
	ErrInvalidEventRequest = errors.New("task: event_kind and project_uid are required")
)

// PublishOutboxEvent writes one externally produced domain event into the
// transactional outbox (the controller in dual-write mode uses this instead of
// emitting a file-backed signal only). It returns the outbox row id.
func (s *Store) PublishOutboxEvent(ctx context.Context, projectUID, taskID, kind string, payload map[string]any, a Actor) (string, error) {
	projectUID = strings.TrimSpace(projectUID)
	if projectUID == "" {
		return "", ErrInvalidEventRequest
	}
	kind = strings.TrimSpace(kind)
	if !notify.IsKnownEventKind(kind) {
		return "", fmt.Errorf("%w: %s", ErrInvalidEventKind, kind)
	}
	if payload == nil {
		payload = map[string]any{}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("task: event payload: %w", err)
	}
	var tid any
	if strings.TrimSpace(taskID) != "" {
		tid = taskID
	}
	id := NewID()
	now := s.now()
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO task_outbox (id, project_uid, task_id, event_kind, payload_json, status, attempts, available_at, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 'pending', 0, ?, ?, ?)",
			id, projectUID, tid, kind, string(raw), now, now, now)
		if err != nil {
			return fmt.Errorf("task: publish event: %w", err)
		}
		return audit.Record(ctx, tx, audit.Event{
			RequestID: a.RequestID, ActorType: a.Type, ActorID: a.ID,
			OnBehalfOfType: a.OnBehalfOfType, OnBehalfOfID: a.OnBehalfOfID,
			ProjectUID: projectUID, TaskID: strings.TrimSpace(taskID),
			Action: "event.publish", Decision: "allow", TokenJTI: a.TokenJTI, Client: a.Client,
		}, now)
	})
	if err != nil {
		return "", err
	}
	return id, nil
}
