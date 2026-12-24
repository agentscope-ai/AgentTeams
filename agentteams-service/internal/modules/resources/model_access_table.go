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
	modelAccessTableProvisionEvent   = "model_access_table_provision"
	modelAccessTableDeprovisionEvent = "model_access_table_deprovision"
	ModelAccessTableIDAnnotation     = "agentteams.io/table-id"
)

// ModelAccessTableStore is the read face for service-owned model grant tables.
type ModelAccessTableStore interface {
	ListModelAccessTables(ctx context.Context) ([]*ModelAccessTableRecord, error)
	GetModelAccessTable(ctx context.Context, name string) (*ModelAccessTableRecord, error)
}

// ModelAccessTableNativeWriter is the service-native write face.
type ModelAccessTableNativeWriter interface {
	CreateModelAccessTableNative(ctx context.Context, name string, spec json.RawMessage) (*ModelAccessTableRecord, error)
	UpdateModelAccessTableNative(ctx context.Context, name string, spec json.RawMessage) (*ModelAccessTableRecord, error)
	DeleteModelAccessTableNative(ctx context.Context, name string) error
}

type ModelAccessTableSpec struct {
	Main      *ModelAccessSurface `json:"main,omitempty"`
	Spawn     *ModelAccessSurface `json:"spawn,omitempty"`
	CodingCli []ModelAccessCli    `json:"codingCli,omitempty"`
}

type ModelAccessTableResponse struct {
	Name      string              `json:"name"`
	Main      *ModelAccessSurface `json:"main,omitempty"`
	Spawn     *ModelAccessSurface `json:"spawn,omitempty"`
	CodingCli []ModelAccessCli    `json:"codingCli,omitempty"`
}

type ModelAccessTableListResponse struct {
	Tables []ModelAccessTableResponse `json:"tables"`
	Total  int                        `json:"total"`
}

type ModelAccessTableRecord struct {
	TableUID string
	Name     string
	Document []byte
}

type modelAccessTableDocument struct {
	Metadata struct {
		Name        string            `json:"name"`
		UID         string            `json:"uid,omitempty"`
		Annotations map[string]string `json:"annotations,omitempty"`
	} `json:"metadata"`
	Spec ModelAccessTableSpec `json:"spec"`
}

type modelAccessTableProvisionPayload struct {
	Name        string          `json:"name"`
	Generation  int64           `json:"generation"`
	Incarnation string          `json:"incarnation,omitempty"`
	Spec        json.RawMessage `json:"spec,omitempty"`
}

func modelAccessTableDocumentWithSpec(existing []byte, name string, generation int64, incarnation string, spec json.RawMessage) ([]byte, error) {
	doc := map[string]json.RawMessage{}
	if len(existing) > 0 {
		if err := json.Unmarshal(existing, &doc); err != nil {
			return nil, fmt.Errorf("decode model access table document: %w", err)
		}
	}
	if doc == nil {
		doc = map[string]json.RawMessage{}
	}
	meta := map[string]json.RawMessage{}
	if raw, ok := doc["metadata"]; ok && len(raw) > 0 {
		if err := json.Unmarshal(raw, &meta); err != nil {
			return nil, fmt.Errorf("decode model access table metadata: %w", err)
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
	annotations[ModelAccessTableIDAnnotation] = incarnation
	annJSON, err := json.Marshal(annotations)
	if err != nil {
		return nil, err
	}
	meta["annotations"] = annJSON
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
		doc["kind"] = json.RawMessage(`"ModelAccessTable"`)
	}
	return json.Marshal(doc)
}

func modelAccessTableGeneration(raw []byte) (int64, string) {
	var doc modelAccessTableDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return 0, ""
	}
	gen, _ := strconv.ParseInt(doc.Metadata.Annotations[managerProvisionGenerationAnnotation], 10, 64)
	return gen, doc.Metadata.Annotations[managerProvisionIncarnationAnnotation]
}

func modelAccessTableFromDocument(raw []byte) *ModelAccessTableRecord {
	var doc modelAccessTableDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	return &ModelAccessTableRecord{Name: doc.Metadata.Name, Document: raw}
}

func (r *ModelAccessTableRecord) Response() ModelAccessTableResponse {
	var doc modelAccessTableDocument
	_ = json.Unmarshal(r.Document, &doc)
	return ModelAccessTableResponse{Name: doc.Metadata.Name, Main: doc.Spec.Main, Spawn: doc.Spec.Spawn, CodingCli: doc.Spec.CodingCli}
}

func (s *SQLStore) ListModelAccessTables(ctx context.Context) ([]*ModelAccessTableRecord, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT table_uid, name, table_json FROM model_access_tables WHERE deleted_at IS NULL ORDER BY name ASC")
	if err != nil {
		return nil, fmt.Errorf("resources: list model access tables: %w", err)
	}
	defer rows.Close()
	var out []*ModelAccessTableRecord
	for rows.Next() {
		var uid, name string
		var raw []byte
		if err := rows.Scan(&uid, &name, &raw); err != nil {
			return nil, err
		}
		if rec := modelAccessTableFromDocument(raw); rec != nil {
			rec.TableUID = uid
			rec.Name = name
			out = append(out, rec)
		}
	}
	return out, rows.Err()
}

func (s *SQLStore) GetModelAccessTable(ctx context.Context, name string) (*ModelAccessTableRecord, error) {
	var raw []byte
	err := s.DB.QueryRowContext(ctx, "SELECT table_json FROM model_access_tables WHERE name = ? AND deleted_at IS NULL", name).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("resources: get model access table %q: %w", name, err)
	}
	rec := modelAccessTableFromDocument(raw)
	if rec == nil {
		return nil, ErrNotFound
	}
	return rec, nil
}

func (s *SQLStore) modelAccessTableTombstoned(ctx context.Context, tx *sql.Tx, uid string) (bool, error) {
	var deleted sql.NullTime
	err := tx.QueryRowContext(ctx, "SELECT deleted_at FROM model_access_tables WHERE table_uid = ?", uid).Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return deleted.Valid, nil
}

func (s *SQLStore) CreateModelAccessTableNative(ctx context.Context, name string, spec json.RawMessage) (*ModelAccessTableRecord, error) {
	now := s.now()
	uid, err := NewTeamUID()
	if err != nil {
		return nil, err
	}
	generation := now.UnixNano()
	doc, err := modelAccessTableDocumentWithSpec(nil, name, generation, uid, spec)
	if err != nil {
		return nil, err
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var existingUID string
		var existing []byte
		lerr := tx.QueryRowContext(ctx,
			"SELECT table_uid, table_json FROM model_access_tables WHERE name = ? FOR UPDATE", name).Scan(&existingUID, &existing)
		switch {
		case errors.Is(lerr, sql.ErrNoRows):
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO model_access_tables (table_uid, name, table_json, updated_at) VALUES (?, ?, ?, ?)",
				uid, name, doc, now); err != nil {
				return fmt.Errorf("insert model access table %q: %w", name, err)
			}
		case lerr != nil:
			return fmt.Errorf("lock model access table %q: %w", name, lerr)
		default:
			tombstoned, err := s.modelAccessTableTombstoned(ctx, tx, existingUID)
			if err != nil {
				return err
			}
			if !tombstoned {
				return ErrConflict
			}
			uid = existingUID
			doc, err = modelAccessTableDocumentWithSpec(existing, name, generation, uid, spec)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				"UPDATE model_access_tables SET table_json = ?, updated_at = ?, deleted_at = NULL WHERE table_uid = ?",
				doc, now, uid); err != nil {
				return fmt.Errorf("restore model access table %q: %w", name, err)
			}
		}
		payload := modelAccessTableProvisionPayload{Name: name, Generation: generation, Incarnation: uid, Spec: spec}
		if err := outbox.Enqueue(ctx, tx, outbox.Event{
			WorkerName:  name,
			Generation:  generation,
			EventType:   modelAccessTableProvisionEvent,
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
	return &ModelAccessTableRecord{TableUID: uid, Name: name, Document: doc}, nil
}

func (s *SQLStore) UpdateModelAccessTableNative(ctx context.Context, name string, spec json.RawMessage) (*ModelAccessTableRecord, error) {
	now := s.now()
	var uid string
	var existing, doc []byte
	generation := now.UnixNano()
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		lerr := tx.QueryRowContext(ctx,
			"SELECT table_uid, table_json FROM model_access_tables WHERE name = ? AND deleted_at IS NULL FOR UPDATE", name).Scan(&uid, &existing)
		if errors.Is(lerr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if lerr != nil {
			return fmt.Errorf("lock model access table %q: %w", name, lerr)
		}
		var docErr error
		doc, docErr = modelAccessTableDocumentWithSpec(existing, name, generation, uid, spec)
		if docErr != nil {
			return docErr
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE model_access_tables SET table_json = ?, updated_at = ? WHERE table_uid = ?", doc, now, uid); err != nil {
			return fmt.Errorf("update model access table %q: %w", name, err)
		}
		payload := modelAccessTableProvisionPayload{Name: name, Generation: generation, Incarnation: uid, Spec: spec}
		if err := outbox.Enqueue(ctx, tx, outbox.Event{
			WorkerName:  name,
			Generation:  generation,
			EventType:   modelAccessTableProvisionEvent,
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
	return &ModelAccessTableRecord{TableUID: uid, Name: name, Document: doc}, nil
}

func (s *SQLStore) DeleteModelAccessTableNative(ctx context.Context, name string) error {
	now := s.now()
	return s.withTx(ctx, func(tx *sql.Tx) error {
		var uid string
		lerr := tx.QueryRowContext(ctx,
			"SELECT table_uid FROM model_access_tables WHERE name = ? AND deleted_at IS NULL FOR UPDATE", name).Scan(&uid)
		if errors.Is(lerr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if lerr != nil {
			return fmt.Errorf("lock model access table %q: %w", name, lerr)
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE model_access_tables SET deleted_at = ?, updated_at = ? WHERE table_uid = ?", now, now, uid); err != nil {
			return fmt.Errorf("tombstone model access table %q: %w", name, err)
		}
		generation := now.UnixNano()
		payload := modelAccessTableProvisionPayload{Name: name, Generation: generation, Incarnation: uid}
		if err := outbox.Enqueue(ctx, tx, outbox.Event{
			WorkerName:  name,
			Generation:  generation,
			EventType:   modelAccessTableDeprovisionEvent,
			Payload:     payload,
			Incarnation: uid,
		}, now); err != nil {
			return err
		}
		return nil
	})
}

// ImportModelAccessTable is the offline migration arm for model access tables.
func (s *SQLStore) ImportModelAccessTable(ctx context.Context, raw json.RawMessage) (string, string, error) {
	var doc modelAccessTableDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", "", err
	}
	name := doc.Metadata.Name
	if name == "" {
		return "", "", errors.New("model access table metadata.name is required")
	}
	uid, err := NewTeamUID()
	if err != nil {
		return "", "", err
	}
	var existing []byte
	now := s.now()
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var existingUID string
		lerr := tx.QueryRowContext(ctx,
			"SELECT table_uid, table_json FROM model_access_tables WHERE name = ? FOR UPDATE", name).Scan(&existingUID, &existing)
		switch {
		case errors.Is(lerr, sql.ErrNoRows):
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO model_access_tables (table_uid, name, table_json, updated_at) VALUES (?, ?, ?, ?)",
				uid, name, raw, now); err != nil {
				return err
			}
		case lerr != nil:
			return lerr
		default:
			if existingGen, _ := modelAccessTableGeneration(existing); existingGen > 0 {
				incomingGen, _ := modelAccessTableGeneration(raw)
				if incomingGen == 0 || incomingGen < existingGen {
					return nil
				}
			}
			uid = existingUID
			if _, err := tx.ExecContext(ctx,
				"UPDATE model_access_tables SET table_json = ?, updated_at = ?, deleted_at = NULL WHERE table_uid = ?",
				raw, now, uid); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", "", err
	}
	return name, uid, nil
}
