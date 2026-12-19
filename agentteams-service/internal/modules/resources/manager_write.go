package resources

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/outbox"
)

const (
	managerProvisionEvent = "manager_provision"

	managerProvisionGenerationAnnotation  = "agentteams.io/provision-generation"
	managerProvisionIncarnationAnnotation = "agentteams.io/provision-incarnation"
)

// ManagerNativeWriter is the service-native Manager write face. Create/Update
// commit the row and its manager_provision outbox event in one transaction.
type ManagerNativeWriter interface {
	CreateManager(ctx context.Context, name string, spec json.RawMessage) (*ManagerRecord, error)
	UpdateManager(ctx context.Context, name string, spec json.RawMessage) (*ManagerRecord, error)
}

type managerProvisionPayload struct {
	Name        string          `json:"name"`
	Generation  int64           `json:"generation"`
	Incarnation string          `json:"incarnation,omitempty"`
	Spec        json.RawMessage `json:"spec,omitempty"`
}

// managerDocumentWithSpec preserves the existing CR status/metadata while
// replacing the service-owned spec and bumping the projection generation.
func managerDocumentWithSpec(existing []byte, name string, generation int64, incarnation string, spec json.RawMessage) ([]byte, error) {
	doc := map[string]json.RawMessage{}
	if len(existing) > 0 {
		if err := json.Unmarshal(existing, &doc); err != nil {
			return nil, fmt.Errorf("decode manager document: %w", err)
		}
	}
	if doc == nil {
		doc = map[string]json.RawMessage{}
	}
	meta := map[string]json.RawMessage{}
	if raw, ok := doc["metadata"]; ok && len(raw) > 0 {
		if err := json.Unmarshal(raw, &meta); err != nil {
			return nil, fmt.Errorf("decode manager metadata: %w", err)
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
		doc["kind"] = json.RawMessage(`"Manager"`)
	}
	return json.Marshal(doc)
}

func managerGeneration(raw []byte) (int64, string) {
	var doc managerDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return 0, ""
	}
	gen, _ := strconv.ParseInt(doc.Metadata.Annotations[managerProvisionGenerationAnnotation], 10, 64)
	return gen, doc.Metadata.Annotations[managerProvisionIncarnationAnnotation]
}

// CreateManager creates or restores the Manager row and emits the provision
// outbox event. A live row with the same name is a conflict.
func (s *SQLStore) CreateManager(ctx context.Context, name string, spec json.RawMessage) (*ManagerRecord, error) {
	now := s.now()
	uid, err := NewTeamUID()
	if err != nil {
		return nil, err
	}
	generation := now.UnixNano()
	doc, err := managerDocumentWithSpec(nil, name, generation, uid, spec)
	if err != nil {
		return nil, err
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var existingUID string
		var deleted sql.NullTime
		err := tx.QueryRowContext(ctx,
			"SELECT manager_uid, deleted_at FROM managers WHERE name = ? FOR UPDATE", name).
			Scan(&existingUID, &deleted)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO managers (manager_uid, name, manager_json, updated_at) VALUES (?, ?, ?, ?)",
				uid, name, doc, now); err != nil {
				return fmt.Errorf("insert manager %q: %w", name, err)
			}
		case err != nil:
			return fmt.Errorf("lock manager %q: %w", name, err)
		case !deleted.Valid:
			return ErrConflict
		default:
			uid = existingUID
			doc, err = managerDocumentWithSpec(nil, name, generation, uid, spec)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				"UPDATE managers SET manager_json = ?, updated_at = ?, deleted_at = NULL WHERE manager_uid = ?",
				doc, now, uid); err != nil {
				return fmt.Errorf("restore manager %q: %w", name, err)
			}
		}
		payload := managerProvisionPayload{Name: name, Generation: generation, Incarnation: uid, Spec: spec}
		if err := outbox.Enqueue(ctx, tx, outbox.Event{
			WorkerName:  name,
			Generation:  generation,
			EventType:   managerProvisionEvent,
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
	return &ManagerRecord{ManagerUID: uid, Name: name, Document: doc}, nil
}

// UpdateManager replaces the spec of a live Manager row and emits the
// provision outbox event; metadata/status survive from the stored CR.
func (s *SQLStore) UpdateManager(ctx context.Context, name string, spec json.RawMessage) (*ManagerRecord, error) {
	now := s.now()
	var uid string
	var existing []byte
	var doc []byte
	generation := now.UnixNano()
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx,
			"SELECT manager_uid, manager_json FROM managers WHERE name = ? AND deleted_at IS NULL FOR UPDATE", name).
			Scan(&uid, &existing)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock manager %q: %w", name, err)
		}
		doc, err = managerDocumentWithSpec(existing, name, generation, uid, spec)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE managers SET manager_json = ?, updated_at = ? WHERE manager_uid = ?",
			doc, now, uid); err != nil {
			return fmt.Errorf("update manager %q: %w", name, err)
		}
		payload := managerProvisionPayload{Name: name, Generation: generation, Incarnation: uid, Spec: spec}
		if err := outbox.Enqueue(ctx, tx, outbox.Event{
			WorkerName:  name,
			Generation:  generation,
			EventType:   managerProvisionEvent,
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
	return &ManagerRecord{ManagerUID: uid, Name: name, Document: doc}, nil
}

// managerSpecMap decodes a manager CR document into an editable spec map.
func managerSpecMap(raw []byte) (map[string]json.RawMessage, error) {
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

func jsonNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

func managerPromptSourceWorkspace(raw []byte) bool {
	var doc managerDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false
	}
	return doc.Metadata.Annotations["agentteams.io/prompt-source"] == "workspace-v1"
}
