package resources

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// TeamIDAnnotation is the optional controller projection of team_uid
// (identity model §2.2). When present the importer honours it; otherwise it
// generates a ULID and the service DB remains the authority (/).
const TeamIDAnnotation = "agentteams.io/team-id"

// TeamImportResult reports one import batch. Errors are per document; one
// bad CR does not abort the rest of the file.
type TeamImportResult struct {
	Created   int
	Updated   int
	Unchanged int
	Errors    []string
}

type teamImportOutcome int

const (
	teamCreated teamImportOutcome = iota
	teamUpdated
	teamUnchanged
)

// ImportTeams upserts controller Team documents into res.teams plus
// team_projections. The raw document is stored untouched so the read API
// keeps every field the controller served, including ones this slice does
// not decode yet.
func (s *SQLStore) ImportTeams(ctx context.Context, docs []json.RawMessage) (TeamImportResult, error) {
	var result TeamImportResult
	now := s.now()
	for i, raw := range docs {
		slug, outcome, err := s.importTeam(ctx, raw, now)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("item %d: %v", i, err))
			continue
		}
		switch outcome {
		case teamCreated:
			result.Created++
		case teamUpdated:
			result.Updated++
		case teamUnchanged:
			result.Unchanged++
		}
		_ = slug
	}
	return result, nil
}

func (s *SQLStore) importTeam(ctx context.Context, raw json.RawMessage, now time.Time) (string, teamImportOutcome, error) {
	var doc TeamDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", 0, fmt.Errorf("decode team: %w", err)
	}
	slug := strings.TrimSpace(doc.Metadata.Name)
	if slug == "" {
		return "", 0, errors.New("team metadata.name is required")
	}
	phase := doc.Status.Phase
	if phase == "" {
		phase = "Pending"
	}
	annotated := strings.TrimSpace(doc.Metadata.Annotations[TeamIDAnnotation])
	if annotated != "" && !ValidTeamUID(annotated) {
		return slug, 0, fmt.Errorf("annotation %s=%q is not a 26-char ULID", TeamIDAnnotation, annotated)
	}

	var outcome teamImportOutcome
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var (
			uid       string
			crdUID    string
			display   string
			status    string
			existing  []byte
			rowExists bool
		)
		err := tx.QueryRowContext(ctx,
			"SELECT team_uid, COALESCE(crd_uid, ''), COALESCE(display_name, ''), status FROM teams WHERE team_slug = ? FOR UPDATE",
			slug).Scan(&uid, &crdUID, &display, &status)
		switch {
		case err == nil:
			rowExists = true
		case errors.Is(err, sql.ErrNoRows):
			rowExists = false
		default:
			return fmt.Errorf("lock team %q: %w", slug, err)
		}

		if !rowExists {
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
				"INSERT INTO teams (team_uid, team_slug, display_name, crd_name, crd_uid, status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
				uid, slug, doc.Spec.TeamName, slug, doc.Metadata.UID, phase, now, now); err != nil {
				return fmt.Errorf("insert team %q: %w", slug, err)
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO team_projections (team_uid, team_json, updated_at) VALUES (?, ?, ?)",
				uid, raw, now); err != nil {
				return fmt.Errorf("insert projection %q: %w", slug, err)
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM team_deletions WHERE team_uid = ?", uid); err != nil {
				return fmt.Errorf("clear tombstone %q: %w", slug, err)
			}
			if err := replaceTeamMemberships(ctx, tx, uid, slug, doc.Spec.WorkerMembers, now); err != nil {
				return err
			}
			outcome = teamCreated
			return nil
		}

		// team_uid is immutable : the stored value wins over a changed
		// annotation, but a conflicting annotation is a import error.
		if annotated != "" && annotated != uid {
			return fmt.Errorf("annotation %s=%q conflicts with stored team_uid %q", TeamIDAnnotation, annotated, uid)
		}
		if err := tx.QueryRowContext(ctx,
			"SELECT team_json FROM team_projections WHERE team_uid = ?", uid).Scan(&existing); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read projection %q: %w", slug, err)
		}
		if existingGen, _ := teamGeneration(existing); existingGen > 0 {
			incomingGen, _ := teamGeneration(raw)
			if incomingGen == 0 || incomingGen < existingGen {
				outcome = teamUnchanged
				return nil
			}
		}
		// A response-derived upsert has no metadata.uid; keep the imported
		// one instead of clobbering it with an empty string.
		newCRDUID := crdUID
		if doc.Metadata.UID != "" {
			newCRDUID = doc.Metadata.UID
		}
		sameDoc := jsonEqual(existing, raw)
		if display == doc.Spec.TeamName && status == phase && crdUID == newCRDUID && sameDoc {
			// The document is unchanged, but the membership table may be
			// missing/stale from an older build; keep it in sync.
			if err := replaceTeamMemberships(ctx, tx, uid, slug, doc.Spec.WorkerMembers, now); err != nil {
				return err
			}
			outcome = teamUnchanged
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE teams SET display_name = ?, crd_name = ?, crd_uid = ?, status = ?, updated_at = ? WHERE team_uid = ?",
			doc.Spec.TeamName, slug, newCRDUID, phase, now, uid); err != nil {
			return fmt.Errorf("update team %q: %w", slug, err)
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO team_projections (team_uid, team_json, updated_at) VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE team_json = VALUES(team_json), updated_at = VALUES(updated_at)",
			uid, raw, now); err != nil {
			return fmt.Errorf("upsert projection %q: %w", slug, err)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM team_deletions WHERE team_uid = ?", uid); err != nil {
			return fmt.Errorf("clear tombstone %q: %w", slug, err)
		}
		if err := replaceTeamMemberships(ctx, tx, uid, slug, doc.Spec.WorkerMembers, now); err != nil {
			return err
		}
		outcome = teamUpdated
		return nil
	})
	if err != nil {
		return slug, 0, err
	}
	return slug, outcome, nil
}

// jsonEqual compares two JSON documents semantically (key order, whitespace
// and MySQL's JSON normalization must not count as a change).
func jsonEqual(a, b []byte) bool {
	if len(a) == 0 || len(b) == 0 {
		return len(a) == 0 && len(b) == 0
	}
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		return bytes.Equal(a, b)
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		return bytes.Equal(a, b)
	}
	return reflect.DeepEqual(av, bv)
}
