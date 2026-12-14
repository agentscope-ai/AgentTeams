package module

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"time"
)

// Recorder persists module version state (55 §6 ops.module_versions).
type Recorder interface {
	Record(ctx context.Context, module, version, status, previous, sha, manifestHash string) error
}

// SQLRecorder writes ops.module_versions.
type SQLRecorder struct {
	DB  *sql.DB
	Now func() time.Time
}

func (r *SQLRecorder) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

// Record upserts one module version state row.
func (r *SQLRecorder) Record(ctx context.Context, moduleID, version, status, previous, sha, manifestHash string) error {
	if moduleID == "" || version == "" || status == "" {
		return fmt.Errorf("module: recorder: module, version and status are required")
	}
	now := r.now()
	_, err := r.DB.ExecContext(ctx, "INSERT INTO module_versions (module_id, version, status, previous_version, sha256, manifest_hash, installed_at, activated_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE status = VALUES(status), previous_version = VALUES(previous_version), sha256 = COALESCE(VALUES(sha256), sha256), manifest_hash = COALESCE(VALUES(manifest_hash), manifest_hash), updated_at = VALUES(updated_at), activated_at = IF(VALUES(status) = 'active', VALUES(updated_at), activated_at)",
		moduleID, version, status, nullStr(previous), nullStr(sha), nullStr(manifestHash), now, activeAt(status, now), now)
	if err != nil {
		return fmt.Errorf("module: recorder upsert: %w", err)
	}
	return nil
}

func activeAt(status string, now time.Time) any {
	if status == "active" {
		return now
	}
	return nil
}

func digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
