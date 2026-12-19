package resources

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ManagerImportResult reports one Manager CR import batch.
type ManagerImportResult struct {
	Created   int
	Updated   int
	Unchanged int
	Errors    []string
}

type managerDocument struct {
	Metadata struct {
		Name        string            `json:"name"`
		Annotations map[string]string `json:"annotations,omitempty"`
	} `json:"metadata"`
	Spec struct {
		ApprovalMode  string            `json:"approvalMode,omitempty"`
		Model         string            `json:"model,omitempty"`
		ModelProvider string            `json:"modelProvider,omitempty"`
		Runtime       string            `json:"runtime,omitempty"`
		Image         string            `json:"image,omitempty"`
		State         *string           `json:"state,omitempty"`
		Env           map[string]string `json:"env,omitempty"`
	} `json:"spec"`
	Status struct {
		Ready        bool   `json:"ready,omitempty"`
		Phase        string `json:"phase,omitempty"`
		MatrixUserID string `json:"matrixUserID,omitempty"`
		RoomID       string `json:"roomID,omitempty"`
		Version      string `json:"version,omitempty"`
		Message      string `json:"message,omitempty"`
		WelcomeSent  bool   `json:"welcomeSent,omitempty"`
	} `json:"status"`
}

// ManagerRecord is one res.managers row.
type ManagerRecord struct {
	ManagerUID string
	Name       string
	Document   []byte
}

// ImportManagers upserts controller Manager CRs into res.managers. The full
// CR is stored as the projection; name is the lookup key and manager_uid is
// immutable across updates. Manager is a deployment singleton in R2
// (R2-0 Q3); the unique name allows a later multi-Manager version without a
// schema reset.
func (s *SQLStore) ImportManagers(ctx context.Context, docs []json.RawMessage) (ManagerImportResult, error) {
	return s.importManagers(ctx, docs, true)
}

// ImportManagersForProjection imports controller Manager CRs for the live
// projector. Unlike the offline importer it never revives a service-created
// tombstone; a native delete must stay deleted until the service write path
// explicitly recreates the row.
func (s *SQLStore) ImportManagersForProjection(ctx context.Context, docs []json.RawMessage) (ManagerImportResult, error) {
	return s.importManagers(ctx, docs, false)
}

func (s *SQLStore) importManagers(ctx context.Context, docs []json.RawMessage, restoreDeleted bool) (ManagerImportResult, error) {
	var result ManagerImportResult
	now := s.now()
	for i, raw := range docs {
		outcome, err := s.importManager(ctx, raw, now, restoreDeleted)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("item %d: %v", i, err))
			continue
		}
		switch outcome {
		case managerCreated:
			result.Created++
		case managerUpdated:
			result.Updated++
		default:
			result.Unchanged++
		}
	}
	return result, nil
}

type managerImportOutcome int

const (
	managerUnchanged managerImportOutcome = iota
	managerCreated
	managerUpdated
)

func (s *SQLStore) importManager(ctx context.Context, raw json.RawMessage, now time.Time, restoreDeleted bool) (managerImportOutcome, error) {
	var doc managerDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return 0, fmt.Errorf("decode manager: %w", err)
	}
	name := strings.TrimSpace(doc.Metadata.Name)
	if name == "" {
		return 0, errors.New("manager metadata.name is required")
	}

	var outcome managerImportOutcome
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var (
			uid      string
			existing []byte
			deleted  sql.NullTime
		)
		lerr := tx.QueryRowContext(ctx,
			"SELECT manager_uid, manager_json, deleted_at FROM managers WHERE name = ? FOR UPDATE", name).
			Scan(&uid, &existing, &deleted)
		switch {
		case lerr == nil:
			if deleted.Valid && !restoreDeleted {
				outcome = managerUnchanged
				return nil
			}
			if !restoreDeleted {
				existingGen, existingInc := managerGeneration(existing)
				incomingGen, incomingInc := managerGeneration(raw)
				// A controller projection without a generation (or an older
				// generation) must not overwrite a service-owned Manager row.
				if existingGen > 0 && (incomingGen < existingGen ||
					incomingGen == existingGen && incomingInc != "" && existingInc != "" && incomingInc != existingInc) {
					outcome = managerUnchanged
					return nil
				}
			}
			if jsonEqual(existing, raw) && !deleted.Valid {
				outcome = managerUnchanged
				return nil
			}
			if _, err := tx.ExecContext(ctx,
				"UPDATE managers SET manager_json = ?, updated_at = ?, deleted_at = NULL WHERE manager_uid = ?",
				raw, now, uid); err != nil {
				return fmt.Errorf("update manager %q: %w", name, err)
			}
			outcome = managerUpdated
			return nil
		case errors.Is(lerr, sql.ErrNoRows):
			generated, gerr := NewTeamUID()
			if gerr != nil {
				return gerr
			}
			uid = generated
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO managers (manager_uid, name, manager_json, updated_at) VALUES (?, ?, ?, ?)",
				uid, name, raw, now); err != nil {
				return fmt.Errorf("insert manager %q: %w", name, err)
			}
			outcome = managerCreated
			return nil
		default:
			return fmt.Errorf("lock manager %q: %w", name, lerr)
		}
	})
	if err != nil {
		return 0, err
	}
	return outcome, nil
}

// ListManagers returns every live Manager projection ordered by name.
func (s *SQLStore) ListManagers(ctx context.Context) ([]*ManagerRecord, error) {
	rows, err := s.DB.QueryContext(ctx,
		"SELECT manager_uid, name, manager_json FROM managers WHERE deleted_at IS NULL ORDER BY name ASC")
	if err != nil {
		return nil, fmt.Errorf("resources: list managers: %w", err)
	}
	defer rows.Close()
	var out []*ManagerRecord
	for rows.Next() {
		rec := &ManagerRecord{}
		if err := rows.Scan(&rec.ManagerUID, &rec.Name, &rec.Document); err != nil {
			return nil, fmt.Errorf("resources: scan manager: %w", err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("resources: list managers: %w", err)
	}
	return out, nil
}

// GetManager returns one live Manager projection.
func (s *SQLStore) GetManager(ctx context.Context, name string) (*ManagerRecord, error) {
	rec := &ManagerRecord{}
	err := s.DB.QueryRowContext(ctx,
		"SELECT manager_uid, name, manager_json FROM managers WHERE name = ? AND deleted_at IS NULL", name).
		Scan(&rec.ManagerUID, &rec.Name, &rec.Document)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("resources: get manager %q: %w", name, err)
	}
	return rec, nil
}

// MarkManagerDeleted hides a controller-deleted Manager from the read path.
// Unknown names are a no-op, matching the Human/Team tombstones.
func (s *SQLStore) MarkManagerDeleted(ctx context.Context, name string) error {
	now := s.now()
	if _, err := s.DB.ExecContext(ctx,
		"UPDATE managers SET deleted_at = ?, updated_at = ? WHERE name = ? AND deleted_at IS NULL",
		now, now, name); err != nil {
		return fmt.Errorf("resources: mark manager %q deleted: %w", name, err)
	}
	return nil
}
