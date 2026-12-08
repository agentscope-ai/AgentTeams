package taskforge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ProjectSnapshot is the task/project mirror payload of one committed project
// meta write (W2 dual write for the task module, T4b slice A).
type ProjectSnapshot struct {
	ProjectUID string         `json:"project_uid"`
	ProjectKey string         `json:"project_key,omitempty"`
	Title      string         `json:"title,omitempty"`
	TeamID     string         `json:"team_id,omitempty"`
	Status     string         `json:"status,omitempty"`
	Tasks      []TaskSnapshot `json:"tasks"`
}

// TaskSnapshot is one task of the mirrored project.
type TaskSnapshot struct {
	TaskID       string   `json:"task_id"`
	ParentTaskID string   `json:"parent_task_id,omitempty"`
	Title        string   `json:"title,omitempty"`
	AssigneeID   string   `json:"assignee_id,omitempty"`
	DependsOn    []string `json:"depends_on,omitempty"`
	Status       string   `json:"status,omitempty"`
}

// internalJSON performs one internal call and decodes a JSON body (nil ok to
// discard). It returns the status code and the raw body.
func (c *Client) internalJSON(ctx context.Context, cl Claims, method, path string, query url.Values, body any) (int, []byte, error) {
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("taskforge: encode body: %w", err)
		}
	}
	resp, err := c.Do(ctx, cl, method, path, query, payload)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, nil
}

// SyncProjectTasks mirrors a committed project meta image into the task
// module: the project row first, then one create per task that is still
// missing, parents before their subtasks. The service POST endpoints are
// plain inserts, so an existing row is left untouched (the kernel copy only
// grows parent links for rows it has not seen yet; status resync stays with
// the transition API).
func (c *Client) SyncProjectTasks(ctx context.Context, cl Claims, snap ProjectSnapshot) error {
	projectUID := strings.TrimSpace(snap.ProjectUID)
	if projectUID == "" {
		return fmt.Errorf("taskforge: sync project tasks requires a project uid")
	}
	escaped := url.PathEscape(projectUID)
	status, _, err := c.internalJSON(ctx, cl, http.MethodGet, "/internal/v1/projects/"+escaped, nil, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		ownerScope, ownerTeam := "global", ""
		if strings.TrimSpace(snap.TeamID) != "" {
			ownerScope, ownerTeam = "team", snap.TeamID
		}
		projectKey := strings.TrimSpace(snap.ProjectKey)
		if projectKey == "" {
			projectKey = projectUID
		}
		body := map[string]any{
			"project_uid": projectUID, "project_key": projectKey,
			"owner_scope": ownerScope, "name": snap.Title, "status": snap.Status,
		}
		if ownerTeam != "" {
			body["owner_team_id"] = ownerTeam
		}
		status, raw, err := c.internalJSON(ctx, cl, http.MethodPost, "/internal/v1/projects", nil, body)
		if err != nil {
			return err
		}
		if status != http.StatusOK && status != http.StatusCreated {
			return fmt.Errorf("taskforge: create project %s: HTTP %d: %s", projectUID, status, strings.TrimSpace(string(raw)))
		}
	} else if status != http.StatusOK {
		return fmt.Errorf("taskforge: read project %s: HTTP %d", projectUID, status)
	}

	status, raw, err := c.internalJSON(ctx, cl, http.MethodGet, "/internal/v1/tasks", url.Values{"project_uid": {projectUID}, "limit": {"200"}}, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("taskforge: list tasks of %s: HTTP %d", projectUID, status)
	}
	var listed struct {
		Tasks []struct {
			ID string `json:"id"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		return fmt.Errorf("taskforge: decode task list: %w", err)
	}
	existing := map[string]bool{}
	for _, t := range listed.Tasks {
		existing[t.ID] = true
	}

	parentOf := map[string]string{}
	for _, t := range snap.Tasks {
		parentOf[t.TaskID] = strings.TrimSpace(t.ParentTaskID)
	}
	byID := map[string]TaskSnapshot{}
	for _, t := range snap.Tasks {
		byID[t.TaskID] = t
	}
	// Parent-first creation: repeat passes until no progress, so a snapshot
	// whose order does not put parents first still mirrors correctly.
	for remaining := len(byID); remaining > 0; {
		progressed := 0
		for taskID, task := range byID {
			if existing[taskID] {
				delete(byID, taskID)
				remaining--
				continue
			}
			parent := parentOf[taskID]
			if parent != "" && !existing[parent] {
				continue // parent not mirrored yet (or not part of this snapshot)
			}
			body := map[string]any{"id": taskID, "project_uid": projectUID, "title": task.Title}
			if parent != "" {
				body["parent_task_id"] = parent
			}
			if strings.TrimSpace(task.AssigneeID) != "" {
				body["assignee_type"] = "worker"
				body["assignee_id"] = task.AssigneeID
			}
			status, raw, err := c.internalJSON(ctx, cl, http.MethodPost, "/internal/v1/tasks", nil, body)
			if err != nil {
				return err
			}
			switch {
			case status == http.StatusOK || status == http.StatusCreated:
			case status == http.StatusInternalServerError || status == http.StatusConflict:
				// A concurrent writer may have created the row; confirm.
				if getStatus, _, getErr := c.internalJSON(ctx, cl, http.MethodGet, "/internal/v1/tasks/"+url.PathEscape(taskID), nil, nil); getErr == nil && getStatus == http.StatusOK {
					// already present, count as mirrored
				} else {
					return fmt.Errorf("taskforge: create task %s: HTTP %d: %s", taskID, status, strings.TrimSpace(string(raw)))
				}
			default:
				return fmt.Errorf("taskforge: create task %s: HTTP %d: %s", taskID, status, strings.TrimSpace(string(raw)))
			}
			existing[taskID] = true
			delete(byID, taskID)
			remaining--
			progressed++
		}
		if remaining <= 0 {
			break
		}
		if progressed == 0 {
			var orphans []string
			for taskID := range byID {
				orphans = append(orphans, taskID)
			}
			sortStrings(orphans)
			return fmt.Errorf("taskforge: mirror stuck on tasks with unmaterialized parents: %v", orphans)
		}
	}
	return nil
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}
