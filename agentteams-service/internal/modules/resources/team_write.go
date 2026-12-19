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
	teamProvisionEvent   = "team_provision"
	teamDeprovisionEvent = "team_deprovision"
)

// TeamNativeWriter is the service-native Team write face.
type TeamNativeWriter interface {
	CreateTeamNative(ctx context.Context, slug string, spec json.RawMessage, createdBy ...string) (*TeamRecord, error)
	UpdateTeamNative(ctx context.Context, slug string, spec json.RawMessage) (*TeamRecord, error)
	DeleteTeamNative(ctx context.Context, slug string) error
}

type teamProvisionPayload struct {
	Name        string          `json:"name"`
	Generation  int64           `json:"generation"`
	Incarnation string          `json:"incarnation,omitempty"`
	Spec        json.RawMessage `json:"spec,omitempty"`
}

func teamDocumentWithSpec(existing []byte, slug string, generation int64, incarnation string, spec json.RawMessage) ([]byte, []byte, error) {
	doc := map[string]json.RawMessage{}
	if len(existing) > 0 {
		if err := json.Unmarshal(existing, &doc); err != nil {
			return nil, nil, fmt.Errorf("decode team document: %w", err)
		}
	}
	if doc == nil {
		doc = map[string]json.RawMessage{}
	}
	meta := map[string]json.RawMessage{}
	if raw, ok := doc["metadata"]; ok && len(raw) > 0 {
		if err := json.Unmarshal(raw, &meta); err != nil {
			return nil, nil, fmt.Errorf("decode team metadata: %w", err)
		}
	}
	if meta == nil {
		meta = map[string]json.RawMessage{}
	}
	nameJSON, err := json.Marshal(slug)
	if err != nil {
		return nil, nil, err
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
	annotations[TeamIDAnnotation] = incarnation
	annotationsJSON, err := json.Marshal(annotations)
	if err != nil {
		return nil, nil, err
	}
	meta["annotations"] = annotationsJSON
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return nil, nil, err
	}
	doc["metadata"] = metaJSON
	doc["spec"] = spec
	if _, ok := doc["apiVersion"]; !ok {
		doc["apiVersion"] = json.RawMessage(`"agentteams.io/v1beta1"`)
	}
	if _, ok := doc["kind"]; !ok {
		doc["kind"] = json.RawMessage(`"Team"`)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, nil, err
	}
	var parsed TeamDocument
	_ = json.Unmarshal(raw, &parsed)
	phase := parsed.Status.Phase
	if phase == "" {
		phase = "Pending"
	}
	return raw, []byte(phase), nil
}

func teamGeneration(raw []byte) (int64, string) {
	var doc TeamDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return 0, ""
	}
	gen, _ := strconv.ParseInt(doc.Metadata.Annotations[managerProvisionGenerationAnnotation], 10, 64)
	return gen, doc.Metadata.Annotations[managerProvisionIncarnationAnnotation]
}

func teamSpecMap(raw []byte) (map[string]json.RawMessage, error) {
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

func teamMembersFromDocument(raw []byte) []TeamWorkerRef {
	var doc TeamDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	return doc.Spec.WorkerMembers
}

func teamPhaseFromDocument(raw []byte) string {
	var doc TeamDocument
	if err := json.Unmarshal(raw, &doc); err == nil && doc.Status.Phase != "" {
		return doc.Status.Phase
	}
	return "Pending"
}

func (s *SQLStore) teamTombstoned(ctx context.Context, tx *sql.Tx, uid string) (bool, error) {
	var marker string
	err := tx.QueryRowContext(ctx, "SELECT team_uid FROM team_deletions WHERE team_uid = ?", uid).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// CreateTeamNative inserts (or restores) a Team row plus projection and
// enqueues the controller provision event in one transaction.
func (s *SQLStore) CreateTeamNative(ctx context.Context, slug string, spec json.RawMessage, createdBy ...string) (*TeamRecord, error) {
	now := s.now()
	creator := ""
	if len(createdBy) > 0 {
		creator = createdBy[0]
	}
	uid, err := NewTeamUID()
	if err != nil {
		return nil, err
	}
	generation := now.UnixNano()
	doc, phaseRaw, err := teamDocumentWithSpec(nil, slug, generation, uid, spec)
	if err != nil {
		return nil, err
	}
	phase := string(phaseRaw)
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var existingUID string
		lerr := tx.QueryRowContext(ctx,
			"SELECT team_uid FROM teams WHERE team_slug = ? FOR UPDATE", slug).Scan(&existingUID)
		switch {
		case errors.Is(lerr, sql.ErrNoRows):
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO teams (team_uid, team_slug, display_name, crd_name, crd_uid, status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
				uid, slug, teamDisplayName(doc), slug, teamMetadataUID(doc), phase, now, now); err != nil {
				return fmt.Errorf("insert team %q: %w", slug, err)
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO team_projections (team_uid, team_json, updated_at) VALUES (?, ?, ?)",
				uid, doc, now); err != nil {
				return fmt.Errorf("insert team projection %q: %w", slug, err)
			}
		case lerr != nil:
			return fmt.Errorf("lock team %q: %w", slug, lerr)
		default:
			tombstoned, err := s.teamTombstoned(ctx, tx, existingUID)
			if err != nil {
				return fmt.Errorf("check team tombstone %q: %w", slug, err)
			}
			if !tombstoned {
				return ErrConflict
			}
			uid = existingUID
			doc, phaseRaw, err = teamDocumentWithSpec(nil, slug, generation, uid, spec)
			if err != nil {
				return err
			}
			phase = string(phaseRaw)
			if _, err := tx.ExecContext(ctx,
				"UPDATE teams SET display_name = ?, crd_name = ?, crd_uid = ?, status = ?, updated_at = ? WHERE team_uid = ?",
				teamDisplayName(doc), slug, teamMetadataUID(doc), phase, now, uid); err != nil {
				return fmt.Errorf("restore team %q: %w", slug, err)
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO team_projections (team_uid, team_json, updated_at) VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE team_json = VALUES(team_json), updated_at = VALUES(updated_at)",
				uid, doc, now); err != nil {
				return fmt.Errorf("restore team projection %q: %w", slug, err)
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM team_deletions WHERE team_uid = ?", uid); err != nil {
			return fmt.Errorf("clear team tombstone %q: %w", slug, err)
		}
		if err := replaceTeamMemberships(ctx, tx, uid, slug, teamMembersFromDocument(doc), now); err != nil {
			return err
		}
		if creator != "" {
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO resource_creators (kind, resource_name, created_by, created_at) VALUES ('team', ?, ?, ?) "+
					"ON DUPLICATE KEY UPDATE created_by = VALUES(created_by), created_at = VALUES(created_at)",
				slug, creator, now); err != nil {
				return fmt.Errorf("record team creator %q: %w", slug, err)
			}
		}
		payload := teamProvisionPayload{Name: slug, Generation: generation, Incarnation: uid, Spec: spec}
		if err := outbox.Enqueue(ctx, tx, outbox.Event{
			WorkerName:  slug,
			Generation:  generation,
			EventType:   teamProvisionEvent,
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
	return &TeamRecord{TeamUID: uid, Slug: slug, DisplayName: teamDisplayName(doc), Status: phase, Document: doc}, nil
}

// UpdateTeamNative replaces the spec of a live Team row and enqueues the
// controller provision event.
func (s *SQLStore) UpdateTeamNative(ctx context.Context, slug string, spec json.RawMessage) (*TeamRecord, error) {
	now := s.now()
	var uid string
	var existing, doc []byte
	generation := now.UnixNano()
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		lerr := tx.QueryRowContext(ctx,
			"SELECT team_uid FROM teams WHERE team_slug = ? FOR UPDATE", slug).Scan(&uid)
		if errors.Is(lerr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if lerr != nil {
			return fmt.Errorf("lock team %q: %w", slug, lerr)
		}
		tombstoned, err := s.teamTombstoned(ctx, tx, uid)
		if err != nil {
			return fmt.Errorf("check team tombstone %q: %w", slug, err)
		}
		if tombstoned {
			return ErrNotFound
		}
		if err := tx.QueryRowContext(ctx, "SELECT team_json FROM team_projections WHERE team_uid = ?", uid).Scan(&existing); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read team projection %q: %w", slug, err)
		}
		var phaseRaw []byte
		doc, phaseRaw, err = teamDocumentWithSpec(existing, slug, generation, uid, spec)
		if err != nil {
			return err
		}
		phase := string(phaseRaw)
		if _, err := tx.ExecContext(ctx,
			"UPDATE teams SET display_name = ?, crd_name = ?, status = ?, updated_at = ? WHERE team_uid = ?",
			teamDisplayName(doc), slug, phase, now, uid); err != nil {
			return fmt.Errorf("update team %q: %w", slug, err)
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE team_projections SET team_json = ?, updated_at = ? WHERE team_uid = ?", doc, now, uid); err != nil {
			return fmt.Errorf("update team projection %q: %w", slug, err)
		}
		if err := replaceTeamMemberships(ctx, tx, uid, slug, teamMembersFromDocument(doc), now); err != nil {
			return err
		}
		payload := teamProvisionPayload{Name: slug, Generation: generation, Incarnation: uid, Spec: spec}
		if err := outbox.Enqueue(ctx, tx, outbox.Event{
			WorkerName:  slug,
			Generation:  generation,
			EventType:   teamProvisionEvent,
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
	return &TeamRecord{TeamUID: uid, Slug: slug, DisplayName: teamDisplayName(doc), Status: teamPhaseFromDocument(doc), Document: doc}, nil
}

// DeleteTeamNative tombstones a live Team row and enqueues the controller
// deprovision event.
func (s *SQLStore) DeleteTeamNative(ctx context.Context, slug string) error {
	now := s.now()
	return s.withTx(ctx, func(tx *sql.Tx) error {
		var uid string
		lerr := tx.QueryRowContext(ctx,
			"SELECT team_uid FROM teams WHERE team_slug = ? FOR UPDATE", slug).Scan(&uid)
		if errors.Is(lerr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if lerr != nil {
			return fmt.Errorf("lock team %q for delete: %w", slug, lerr)
		}
		tombstoned, err := s.teamTombstoned(ctx, tx, uid)
		if err != nil {
			return fmt.Errorf("check team tombstone %q: %w", slug, err)
		}
		if tombstoned {
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO team_deletions (team_uid, deleted_at, reason) VALUES (?, ?, 'service') "+
				"ON DUPLICATE KEY UPDATE deleted_at = VALUES(deleted_at), reason = VALUES(reason)", uid, now); err != nil {
			return fmt.Errorf("tombstone team %q: %w", slug, err)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM worker_memberships WHERE team_uid = ?", uid); err != nil {
			return fmt.Errorf("clear memberships for %q: %w", slug, err)
		}
		generation := now.UnixNano()
		payload := teamProvisionPayload{Name: slug, Generation: generation, Incarnation: uid}
		if err := outbox.Enqueue(ctx, tx, outbox.Event{
			WorkerName:  slug,
			Generation:  generation,
			EventType:   teamDeprovisionEvent,
			Payload:     payload,
			Incarnation: uid,
		}, now); err != nil {
			return err
		}
		return nil
	})
}

func teamDisplayName(raw []byte) string {
	var doc TeamDocument
	if err := json.Unmarshal(raw, &doc); err == nil {
		return doc.Spec.TeamName
	}
	return ""
}

func teamMetadataUID(raw []byte) string {
	var doc TeamDocument
	if err := json.Unmarshal(raw, &doc); err == nil {
		return doc.Metadata.UID
	}
	return ""
}
