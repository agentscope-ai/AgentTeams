package taskforge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// ParentMismatch is one task whose service parent differs from the meta image.
type ParentMismatch struct {
	TaskID        string `json:"task_id"`
	MetaParent    string `json:"meta_parent"`
	ServiceParent string `json:"service_parent"`
}

// ReconcileReport is the dry-run comparison between a project meta image and
// the task module's task rows (T4b parent reconciliation, slice B).
type ReconcileReport struct {
	ProjectUID       string           `json:"project_uid"`
	InSync           bool             `json:"in_sync"`
	Expected         int              `json:"expected"`
	Mirrored         int              `json:"mirrored"`
	MissingTasks     []string         `json:"missing_tasks,omitempty"`
	ParentMismatches []ParentMismatch `json:"parent_mismatches,omitempty"`
	ExtraTasks       []string         `json:"extra_tasks,omitempty"`
}

const reconcileListCap = 100

// ReconcileProjectTasks compares the committed meta image with the task
// module: which tasks are still missing, which parent links disagree, and
// which service rows the meta no longer mentions. Read-only.
func (c *Client) ReconcileProjectTasks(ctx context.Context, cl Claims, snap ProjectSnapshot) (ReconcileReport, error) {
	report := ReconcileReport{ProjectUID: snap.ProjectUID, Expected: len(snap.Tasks)}
	projectUID := strings.TrimSpace(snap.ProjectUID)
	if projectUID == "" {
		return report, fmt.Errorf("taskforge: reconcile requires a project uid")
	}
	status, raw, err := c.internalJSON(ctx, cl, http.MethodGet, "/internal/v1/tasks",
		url.Values{"project_uid": {projectUID}, "limit": {"200"}}, nil)
	if err != nil {
		return report, err
	}
	if status != http.StatusOK {
		return report, fmt.Errorf("taskforge: reconcile list tasks of %s: HTTP %d", projectUID, status)
	}
	var listed struct {
		Tasks []struct {
			ID           string `json:"id"`
			ParentTaskID string `json:"parent_task_id"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		return report, fmt.Errorf("taskforge: reconcile decode: %w", err)
	}
	service := map[string]string{}
	for _, t := range listed.Tasks {
		service[t.ID] = t.ParentTaskID
	}
	expected := map[string]string{}
	for _, t := range snap.Tasks {
		expected[t.TaskID] = strings.TrimSpace(t.ParentTaskID)
	}
	for taskID, parent := range expected {
		serviceParent, ok := service[taskID]
		if !ok {
			report.MissingTasks = append(report.MissingTasks, taskID)
			continue
		}
		report.Mirrored++
		if serviceParent != parent {
			report.ParentMismatches = append(report.ParentMismatches, ParentMismatch{
				TaskID: taskID, MetaParent: parent, ServiceParent: serviceParent,
			})
		}
	}
	for taskID := range service {
		if _, ok := expected[taskID]; !ok {
			report.ExtraTasks = append(report.ExtraTasks, taskID)
		}
	}
	sort.Strings(report.MissingTasks)
	sort.Strings(report.ExtraTasks)
	sort.Slice(report.ParentMismatches, func(i, j int) bool {
		return report.ParentMismatches[i].TaskID < report.ParentMismatches[j].TaskID
	})
	if len(report.MissingTasks) > reconcileListCap {
		report.MissingTasks = report.MissingTasks[:reconcileListCap]
	}
	if len(report.ExtraTasks) > reconcileListCap {
		report.ExtraTasks = report.ExtraTasks[:reconcileListCap]
	}
	if len(report.ParentMismatches) > reconcileListCap {
		report.ParentMismatches = report.ParentMismatches[:reconcileListCap]
	}
	report.InSync = len(report.MissingTasks) == 0 && len(report.ParentMismatches) == 0
	return report, nil
}
