package taskforge

import (
	"context"
	"fmt"
	"net/http"
	"strings"
)

// PublishEventRequest is one outbox event published by the controller.
type PublishEventRequest struct {
	EventKind  string         `json:"event_kind"`
	ProjectUID string         `json:"project_uid"`
	TaskID     string         `json:"task_id,omitempty"`
	Payload    map[string]any `json:"payload,omitempty"`
	Source     string         `json:"source,omitempty"`
}

// PublishEvent publishes one controller-produced domain event into the task
// module's transactional outbox (B5: signal events must reach the same notify
// pipeline as task events instead of living only as OSS signal files).
func (c *Client) PublishEvent(ctx context.Context, cl Claims, req PublishEventRequest) error {
	if strings.TrimSpace(req.EventKind) == "" || strings.TrimSpace(req.ProjectUID) == "" {
		return fmt.Errorf("taskforge: publish event requires event_kind and project_uid")
	}
	status, raw, err := c.internalJSON(ctx, cl, http.MethodPost, "/internal/v1/events", nil, req)
	if err != nil {
		return err
	}
	if status != http.StatusOK && status != http.StatusCreated {
		return fmt.Errorf("taskforge: publish event %s: HTTP %d: %s", req.EventKind, status, strings.TrimSpace(string(raw)))
	}
	return nil
}
