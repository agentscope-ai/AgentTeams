package task

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
)

var sha256Pattern = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// ArtifactInput is the body of POST /tasks/{id}/artifacts (21 §4.2).
type ArtifactInput struct {
	Name        string `json:"name"`
	ObjectKey   string `json:"object_key"`
	Provider    string `json:"provider"`
	Bucket      string `json:"bucket"`
	VersionID   string `json:"version_id"`
	ETag        string `json:"etag"`
	SnapshotID  string `json:"snapshot_id"`
	ContentType string `json:"content_type"`
	Sha256      string `json:"sha256"`
	Size        int64  `json:"size"`
}

// RegisterArtifact validates and stores one artifact reference (sha256 is
// mandatory per the contract; bytes stay in object storage).
func (s *Store) RegisterArtifact(ctx context.Context, taskID string, in ArtifactInput, a Actor) (*Artifact, error) {
	t, err := s.Get(ctx, taskID)
	if err != nil {
		return nil, err
	}
	in.Name = strings.TrimSpace(in.Name)
	in.ObjectKey = strings.TrimSpace(in.ObjectKey)
	in.Sha256 = strings.ToLower(strings.TrimSpace(in.Sha256))
	if in.Name == "" {
		return nil, fmt.Errorf("%w: name is required", ErrArtifactInvalid)
	}
	if strings.HasPrefix(in.ObjectKey, "/") || strings.Contains(in.ObjectKey, "..") || strings.TrimSpace(in.ObjectKey) == "" {
		return nil, fmt.Errorf("%w: object_key must be a relative safe key", ErrArtifactInvalid)
	}
	if !sha256Pattern.MatchString(in.Sha256) {
		return nil, fmt.Errorf("%w: sha256 must be 64 hex characters", ErrArtifactInvalid)
	}
	if in.Size < 0 {
		return nil, fmt.Errorf("%w: size must be >= 0", ErrArtifactInvalid)
	}
	// 04 storage-ref contract: optional identity fields, but when present they
	// must be short safe strings (MinIO/RustFS provider, bucket and version).
	for name, v := range map[string]string{
		"provider": in.Provider, "bucket": in.Bucket, "version_id": in.VersionID,
		"etag": in.ETag, "snapshot_id": in.SnapshotID,
	} {
		v = strings.TrimSpace(v)
		if strings.ContainsAny(v, "\x00\r\n") || len(v) > 191 {
			return nil, fmt.Errorf("%w: %s is invalid", ErrArtifactInvalid, name)
		}
	}
	in.Provider = strings.TrimSpace(in.Provider)
	in.Bucket = strings.TrimSpace(in.Bucket)
	in.VersionID = strings.TrimSpace(in.VersionID)
	in.ETag = strings.TrimSpace(in.ETag)
	in.SnapshotID = strings.TrimSpace(in.SnapshotID)
	now := s.now()
	a2 := &Artifact{ArtifactID: NewID(), Name: in.Name, ObjectKey: in.ObjectKey, Provider: in.Provider, Bucket: in.Bucket, VersionID: in.VersionID, ETag: in.ETag, SnapshotID: in.SnapshotID, Size: in.Size, Version: 1, Sha256: in.Sha256, CreatedAt: now}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO task_artifacts (artifact_id, task_id, team_uid, project_uid, name, object_key, provider, bucket, version_id, etag, snapshot_id, size, version, sha256, content_type, source, registered_by_type, registered_by_id, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, 'worker', ?, ?, ?)",
			a2.ArtifactID, taskID, nullStr(t.ExecutingTeamID), t.ProjectUID, in.Name, in.ObjectKey,
			nullStr(in.Provider), nullStr(in.Bucket), nullStr(in.VersionID), nullStr(in.ETag), nullStr(in.SnapshotID),
			in.Size, in.Sha256, nullStr(in.ContentType), a.ActorTypeOrSystem(), nullStr(a.ID), now); err != nil {
			return fmt.Errorf("task: register artifact: %w", err)
		}
		if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task.artifact_registered", Action("artifact.register"), a, "", now); err != nil {
			return err
		}
		return auditRecord(ctx, tx, t, a, "task.artifact.register", now)
	})
	if err != nil {
		return nil, err
	}
	return a2, nil
}
