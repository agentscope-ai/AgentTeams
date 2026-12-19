package resources

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/outbox"
)

const (
	humanProvisionEvent   = "human_provision"
	humanDeprovisionEvent = "human_deprovision"
)

// HumanNativeWriter is the service-native Human write face.
type HumanNativeWriter interface {
	CreateHumanNative(ctx context.Context, name string, spec json.RawMessage) (*HumanRecord, error)
	UpdateHumanNative(ctx context.Context, name string, spec json.RawMessage) (*HumanRecord, error)
	DeleteHumanNative(ctx context.Context, name string) error
}

type humanProvisionPayload struct {
	Name        string          `json:"name"`
	Generation  int64           `json:"generation"`
	Incarnation string          `json:"incarnation,omitempty"`
	Spec        json.RawMessage `json:"spec,omitempty"`
}

// humanDocumentWithSpec preserves labels/annotations/status while replacing
// the service-owned spec and bumping the projection generation.
func humanDocumentWithSpec(existing []byte, name string, generation int64, incarnation string, spec json.RawMessage) ([]byte, error) {
	doc := map[string]json.RawMessage{}
	if len(existing) > 0 {
		if err := json.Unmarshal(existing, &doc); err != nil {
			return nil, fmt.Errorf("decode human document: %w", err)
		}
	}
	if doc == nil {
		doc = map[string]json.RawMessage{}
	}
	meta := map[string]json.RawMessage{}
	if raw, ok := doc["metadata"]; ok && len(raw) > 0 {
		if err := json.Unmarshal(raw, &meta); err != nil {
			return nil, fmt.Errorf("decode human metadata: %w", err)
		}
	}
	if meta == nil {
		meta = map[string]json.RawMessage{}
	}
	nameJSON, err := json.Marshal(name)
	if err != nil {
		return nil, err
	}
	meta["name"] = nameJSON
	annotations := map[string]string{}
	if raw, ok := meta["annotations"]; ok && len(raw) > 0 {
		_ = json.Unmarshal(raw, &annotations)
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[managerProvisionGenerationAnnotation] = strconv.FormatInt(generation, 10)
	annotations[managerProvisionIncarnationAnnotation] = incarnation
	annotationsJSON, err := json.Marshal(annotations)
	if err != nil {
		return nil, err
	}
	meta["annotations"] = annotationsJSON
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	doc["metadata"] = metaJSON
	doc["spec"] = spec
	if _, ok := doc["apiVersion"]; !ok {
		doc["apiVersion"] = json.RawMessage(`"agentteams.io/v1beta1"`)
	}
	if _, ok := doc["kind"]; !ok {
		doc["kind"] = json.RawMessage(`"Human"`)
	}
	return json.Marshal(doc)
}

func humanGeneration(raw []byte) (int64, string) {
	var doc HumanDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return 0, ""
	}
	gen, _ := strconv.ParseInt(doc.Metadata.Annotations[managerProvisionGenerationAnnotation], 10, 64)
	return gen, doc.Metadata.Annotations[managerProvisionIncarnationAnnotation]
}

func humanSpecMap(raw []byte) (map[string]json.RawMessage, error) {
	var doc struct {
		Spec map[string]json.RawMessage `json:"spec"`
	}
	if len(raw) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if doc.Spec == nil {
		doc.Spec = map[string]json.RawMessage{}
	}
	return doc.Spec, nil
}

func humanAccessFromDocument(raw []byte) ([]string, []string) {
	var doc HumanDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, nil
	}
	return doc.Spec.AccessibleTeams, doc.Spec.AccessibleWorkers
}

func (s *SQLStore) humanTombstoned(ctx context.Context, tx *sql.Tx, uid string) (bool, error) {
	var marker string
	err := tx.QueryRowContext(ctx, "SELECT human_uid FROM human_deletions WHERE human_uid = ?", uid).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// CreateHumanNative creates (or restores) the Human row and enqueues the
// controller provision event in the same transaction.
func (s *SQLStore) CreateHumanNative(ctx context.Context, name string, spec json.RawMessage) (*HumanRecord, error) {
	now := s.now()
	uid, err := NewTeamUID()
	if err != nil {
		return nil, err
	}
	generation := now.UnixNano()
	doc, err := humanDocumentWithSpec(nil, name, generation, uid, spec)
	if err != nil {
		return nil, err
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var existingUID string
		var existing []byte
		lerr := tx.QueryRowContext(ctx,
			"SELECT human_uid, human_json FROM humans WHERE username = ? FOR UPDATE", name).Scan(&existingUID, &existing)
		switch {
		case errors.Is(lerr, sql.ErrNoRows):
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO humans (human_uid, username, human_json, updated_at) VALUES (?, ?, ?, ?)",
				uid, name, doc, now); err != nil {
				return fmt.Errorf("insert human %q: %w", name, err)
			}
		case lerr != nil:
			return fmt.Errorf("lock human %q: %w", name, lerr)
		default:
			tombstoned, err := s.humanTombstoned(ctx, tx, existingUID)
			if err != nil {
				return fmt.Errorf("check human tombstone %q: %w", name, err)
			}
			if !tombstoned {
				return ErrConflict
			}
			uid = existingUID
			doc, err = humanDocumentWithSpec(existing, name, generation, uid, spec)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				"UPDATE humans SET human_json = ?, updated_at = ? WHERE human_uid = ?", doc, now, uid); err != nil {
				return fmt.Errorf("restore human %q: %w", name, err)
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM human_deletions WHERE human_uid = ?", uid); err != nil {
			return fmt.Errorf("clear human tombstone %q: %w", name, err)
		}
		teams, workers := humanAccessFromDocument(doc)
		if err := replaceHumanAccess(ctx, tx, uid, teams, workers, now); err != nil {
			return err
		}
		payload := humanProvisionPayload{Name: name, Generation: generation, Incarnation: uid, Spec: spec}
		if err := outbox.Enqueue(ctx, tx, outbox.Event{
			WorkerName:  name,
			Generation:  generation,
			EventType:   humanProvisionEvent,
			Payload:     payload,
			Incarnation: uid,
		}, now); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &HumanRecord{HumanUID: uid, Username: name, Document: doc}, nil
}

// UpdateHumanNative replaces the spec of a live Human row; metadata/status
// survive and the controller provision event carries the new spec.
func (s *SQLStore) UpdateHumanNative(ctx context.Context, name string, spec json.RawMessage) (*HumanRecord, error) {
	now := s.now()
	var uid string
	var existing, doc []byte
	generation := now.UnixNano()
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		lerr := tx.QueryRowContext(ctx,
			"SELECT human_uid, human_json FROM humans WHERE username = ? FOR UPDATE", name).Scan(&uid, &existing)
		if errors.Is(lerr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if lerr != nil {
			return fmt.Errorf("lock human %q: %w", name, lerr)
		}
		tombstoned, err := s.humanTombstoned(ctx, tx, uid)
		if err != nil {
			return fmt.Errorf("check human tombstone %q: %w", name, err)
		}
		if tombstoned {
			return ErrNotFound
		}
		doc, err = humanDocumentWithSpec(existing, name, generation, uid, spec)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE humans SET human_json = ?, updated_at = ? WHERE human_uid = ?", doc, now, uid); err != nil {
			return fmt.Errorf("update human %q: %w", name, err)
		}
		teams, workers := humanAccessFromDocument(doc)
		if err := replaceHumanAccess(ctx, tx, uid, teams, workers, now); err != nil {
			return err
		}
		payload := humanProvisionPayload{Name: name, Generation: generation, Incarnation: uid, Spec: spec}
		if err := outbox.Enqueue(ctx, tx, outbox.Event{
			WorkerName:  name,
			Generation:  generation,
			EventType:   humanProvisionEvent,
			Payload:     payload,
			Incarnation: uid,
		}, now); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &HumanRecord{HumanUID: uid, Username: name, Document: doc}, nil
}

// DeleteHumanNative tombstones a live Human row and enqueues the controller
// deprovision event.
func (s *SQLStore) DeleteHumanNative(ctx context.Context, name string) error {
	now := s.now()
	return s.withTx(ctx, func(tx *sql.Tx) error {
		var uid string
		lerr := tx.QueryRowContext(ctx,
			"SELECT human_uid FROM humans WHERE username = ? FOR UPDATE", name).Scan(&uid)
		if errors.Is(lerr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if lerr != nil {
			return fmt.Errorf("lock human %q for delete: %w", name, lerr)
		}
		tombstoned, err := s.humanTombstoned(ctx, tx, uid)
		if err != nil {
			return fmt.Errorf("check human tombstone %q: %w", name, err)
		}
		if tombstoned {
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO human_deletions (human_uid, deleted_at, reason) VALUES (?, ?, 'service') "+
				"ON DUPLICATE KEY UPDATE deleted_at = VALUES(deleted_at), reason = VALUES(reason)",
			uid, now); err != nil {
			return fmt.Errorf("tombstone human %q: %w", name, err)
		}
		generation := now.UnixNano()
		payload := humanProvisionPayload{Name: name, Generation: generation, Incarnation: uid}
		if err := outbox.Enqueue(ctx, tx, outbox.Event{
			WorkerName:  name,
			Generation:  generation,
			EventType:   humanDeprovisionEvent,
			Payload:     payload,
			Incarnation: uid,
		}, now); err != nil {
			return err
		}
		return nil
	})
}
