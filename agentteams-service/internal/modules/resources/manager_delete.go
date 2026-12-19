package resources

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/outbox"
)

// managerDeprovisionEvent is the ops.outbox event type the controller
// manager deprovision route consumes.
const managerDeprovisionEvent = "manager_deprovision"

// ManagerDeleter is the write face used by the native Manager DELETE route.
type ManagerDeleter interface {
	SoftDeleteManager(ctx context.Context, name string) error
}

type managerDeprovisionPayload struct {
	Name        string `json:"name"`
	Generation  int64  `json:"generation"`
	Incarnation string `json:"incarnation"`
}

// SoftDeleteManager tombstones the Manager row and enqueues the controller
// deprovision instruction in one transaction. The controller CR remains
// durable only until the outbox dispatcher removes it.
func (s *SQLStore) SoftDeleteManager(ctx context.Context, name string) error {
	now := s.now()
	return s.withTx(ctx, func(tx *sql.Tx) error {
		var uid string
		err := tx.QueryRowContext(ctx,
			"SELECT manager_uid FROM managers WHERE name = ? AND deleted_at IS NULL FOR UPDATE", name).
			Scan(&uid)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("resources: lock manager %q: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE managers SET deleted_at = ?, updated_at = ? WHERE name = ? AND deleted_at IS NULL",
			now, now, name); err != nil {
			return fmt.Errorf("resources: mark manager %q deleted: %w", name, err)
		}
		generation := now.UnixNano()
		payload := managerDeprovisionPayload{Name: name, Generation: generation, Incarnation: uid}
		if err := outbox.Enqueue(ctx, tx, outbox.Event{
			WorkerName:  name,
			Generation:  generation,
			EventType:   managerDeprovisionEvent,
			Payload:     payload,
			Incarnation: uid,
		}, now); err != nil {
			return err
		}
		return nil
	})
}
