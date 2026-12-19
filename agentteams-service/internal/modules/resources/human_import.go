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

// HumanIDAnnotation optionally pins human_uid (identity model §2.1); the
// importer generates a ULID when it is absent (-style stable ids).
const HumanIDAnnotation = "agentteams.io/human-id"

// HumanRecord is one res.humans row.
type HumanRecord struct {
	HumanUID string
	Username string
	Document []byte
}

// HumanImportResult reports one Human CR import batch.
type HumanImportResult struct {
	Created   int
	Updated   int
	Unchanged int
	Errors    []string
}

// ImportHumans upserts controller Human CRs into res.humans. The full CR is
// stored as the projection; username is the lookup key and human_uid is
// immutable across renames/updates.
func (s *SQLStore) ImportHumans(ctx context.Context, docs []json.RawMessage) (HumanImportResult, error) {
	var result HumanImportResult
	now := s.now()
	for i, raw := range docs {
		outcome, err := s.importHuman(ctx, raw, now)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("item %d: %v", i, err))
			continue
		}
		switch outcome {
		case humanCreated:
			result.Created++
		case humanUpdated:
			result.Updated++
		default:
			result.Unchanged++
		}
	}
	return result, nil
}

type humanImportOutcome int

const (
	humanUnchanged humanImportOutcome = iota
	humanCreated
	humanUpdated
)

func (s *SQLStore) importHuman(ctx context.Context, raw json.RawMessage, now time.Time) (humanImportOutcome, error) {
	var doc HumanDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return 0, fmt.Errorf("decode human: %w", err)
	}
	username := strings.TrimSpace(doc.Metadata.Name)
	if username == "" {
		return 0, errors.New("human metadata.name is required")
	}
	annotated := strings.TrimSpace(doc.Metadata.Annotations[HumanIDAnnotation])
	if annotated != "" && !ValidTeamUID(annotated) {
		return 0, fmt.Errorf("annotation %s=%q is not a 26-char ULID", HumanIDAnnotation, annotated)
	}

	var outcome humanImportOutcome
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var (
			uid      string
			existing []byte
		)
		lerr := tx.QueryRowContext(ctx,
			"SELECT human_uid, human_json FROM humans WHERE username = ? FOR UPDATE", username).Scan(&uid, &existing)
		switch {
		case lerr == nil:
			if annotated != "" && annotated != uid {
				return fmt.Errorf("annotation %s=%q conflicts with stored human_uid %q", HumanIDAnnotation, annotated, uid)
			}
			if existingGen, _ := humanGeneration(existing); existingGen > 0 {
				incomingGen, _ := humanGeneration(raw)
				if incomingGen == 0 || incomingGen < existingGen {
					outcome = humanUnchanged
					return nil
				}
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM human_deletions WHERE human_uid = ?", uid); err != nil {
				return fmt.Errorf("clear human tombstone %q: %w", username, err)
			}
			if jsonEqual(existing, raw) {
				if err := replaceHumanAccess(ctx, tx, uid, doc.Spec.AccessibleTeams, doc.Spec.AccessibleWorkers, now); err != nil {
					return err
				}
				outcome = humanUnchanged
				return nil
			}
			if _, err := tx.ExecContext(ctx,
				"UPDATE humans SET human_json = ?, updated_at = ? WHERE human_uid = ?", raw, now, uid); err != nil {
				return fmt.Errorf("update human %q: %w", username, err)
			}
			if err := replaceHumanAccess(ctx, tx, uid, doc.Spec.AccessibleTeams, doc.Spec.AccessibleWorkers, now); err != nil {
				return err
			}
			outcome = humanUpdated
			return nil
		case errors.Is(lerr, sql.ErrNoRows):
			if annotated != "" {
				uid = annotated
			} else {
				generated, gerr := NewTeamUID()
				if gerr != nil {
					return gerr
				}
				uid = generated
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO humans (human_uid, username, human_json, updated_at) VALUES (?, ?, ?, ?)",
				uid, username, raw, now); err != nil {
				return fmt.Errorf("insert human %q: %w", username, err)
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM human_deletions WHERE human_uid = ?", uid); err != nil {
				return fmt.Errorf("clear human tombstone %q: %w", username, err)
			}
			if err := replaceHumanAccess(ctx, tx, uid, doc.Spec.AccessibleTeams, doc.Spec.AccessibleWorkers, now); err != nil {
				return err
			}
			outcome = humanCreated
			return nil
		default:
			return fmt.Errorf("lock human %q: %w", username, lerr)
		}
	})
	if err != nil {
		return 0, err
	}
	return outcome, nil
}

// GetHumanByUsername reads the projection for a future ACL resolver/tests.
func (s *SQLStore) GetHumanByUsername(ctx context.Context, username string) (*HumanRecord, error) {
	rec := &HumanRecord{}
	err := s.DB.QueryRowContext(ctx,
		"SELECT h.human_uid, h.username, h.human_json"+humanSelectFrom+" AND h.username = ?", username).
		Scan(&rec.HumanUID, &rec.Username, &rec.Document)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("resources: human %q: %w", username, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("resources: get human %q: %w", username, err)
	}
	return rec, nil
}
