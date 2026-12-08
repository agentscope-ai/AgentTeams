package task

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// linkProjectWorkflowInstance records the project's default workflow instance
// on the projects row (16 §4.9: projects.workflow_instance_id = 项目主实例;
// 16 L426: no FK, application-layer consistency). It is called inside the same
// transaction as every default-instance creation path (legacy import, template
// instantiate, U6 lazy workstream generation) so the link lands atomically.
//
// Idempotent: a project already linked to a different instance keeps its value
// rather than being clobbered — the link is set once, on first creation.
func linkProjectWorkflowInstance(ctx context.Context, tx *sql.Tx, projectUID, instanceID string) error {
	projectUID = strings.TrimSpace(projectUID)
	instanceID = strings.TrimSpace(instanceID)
	if projectUID == "" || instanceID == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE projects SET workflow_instance_id = ? WHERE project_uid = ? AND (workflow_instance_id IS NULL OR workflow_instance_id = ?)",
		instanceID, projectUID, instanceID); err != nil {
		return fmt.Errorf("task: link project workflow instance: %w", err)
	}
	return nil
}
