package taskforge

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var ErrUnavailable = errors.New("taskforge: unavailable")

type Client struct {
	BaseURL   *url.URL
	Secret    string
	Token     string
	HTTP      *http.Client
	UserAgent string
}

type HealthStatus struct {
	Status string `json:"status"`
}

func NewClient(baseURL, secret string) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("taskforge: invalid base URL")
	}
	return &Client{BaseURL: u, Secret: secret, HTTP: &http.Client{Timeout: 10 * time.Second}, UserAgent: "agentteams-controller"}, nil
}

func (c *Client) Do(ctx context.Context, cl Claims, method, path string, query url.Values, body []byte) (*http.Response, error) {
	return c.DoWithHeaders(ctx, cl, method, path, query, body, nil)
}

// DoWithHeaders is Do plus the caller's Idempotency-Key/If-Match. Only those
// two headers are forwarded; arbitrary caller headers are not.
func (c *Client) DoWithHeaders(ctx context.Context, cl Claims, method, path string, query url.Values, body []byte, headers http.Header) (*http.Response, error) {
	if c == nil || c.BaseURL == nil {
		return nil, fmt.Errorf("taskforge: client is not configured")
	}
	// R4b grants G1 / B+: resolve a worker actor's service-issued
	// worker_uid before signing. The lookup uses a system claim, so it
	// never recurses into this resolution.
	if cl.ActorType == ActorWorker && cl.PrincipalUID == "" && cl.ActorID != "" {
		if uid, err := c.GetWorkerUID(ctx, Claims{ActorType: ActorSystem, ActorID: "controller-principal-resolve", Audience: cl.Audience, IssuedAt: cl.IssuedAt}, cl.ActorID); err == nil && uid != "" {
			cl.PrincipalUID = uid
		}
	}
	if err := cl.Validate(); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(path, "/internal/v1/") || strings.Contains(path, "..") {
		return nil, fmt.Errorf("taskforge: path must be a fixed /internal/v1 path")
	}
	u := *c.BaseURL
	u.Path = strings.TrimRight(c.BaseURL.Path, "/") + path
	u.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	req.Header.Set("Content-Type", "application/json")
	if cl.IsV1() {
		if cl.TokenJTI == "" {
			buf := make([]byte, 16)
			_, _ = rand.Read(buf)
			cl.TokenJTI = hex.EncodeToString(buf)
		}
		req.Header.Set("X-Atf-Audience", cl.Audience)
		req.Header.Set("X-Atf-Project", cl.ProjectUID)
	}
	req.Header.Set("X-Atf-Actor-Type", string(cl.ActorType))
	req.Header.Set("X-Atf-Actor", cl.ActorID)
	req.Header.Set("X-Atf-On-Behalf-Of", cl.OnBehalfOf)
	req.Header.Set("X-Atf-Team", cl.TeamID)
	if len(cl.Teams) > 0 {
		req.Header.Set("X-Atf-Teams", strings.Join(cl.Teams, ","))
	}
	if cl.PrincipalUID != "" {
		req.Header.Set("X-Atf-Principal-UID", cl.PrincipalUID)
	}
	if cl.OwnerHuman != "" {
		req.Header.Set("X-Atf-Owner-Human", cl.OwnerHuman)
	}
	if cl.ExternalAgentRole != "" {
		req.Header.Set("X-Atf-External-Agent-Role", cl.ExternalAgentRole)
	}
	if cl.Human {
		req.Header.Set("X-Atf-Human", "1")
	}
	req.Header.Set("X-Request-Id", cl.RequestID)
	req.Header.Set("X-Trace-Id", cl.TraceID)
	req.Header.Set("X-Atf-Token-Jti", cl.TokenJTI)
	req.Header.Set("X-Atf-Issued-At", strconv.FormatInt(cl.IssuedAt, 10))
	principalKind := "agent"
	if cl.ActorType == ActorHuman {
		principalKind = "human"
	}
	req.Header.Set("X-AT-Actor-Type", principalKind)
	req.Header.Set("X-AT-Actor-UID", cl.ActorID)
	req.Header.Set("X-Atf-Signature", Sign(c.Secret, cl))
	if headers != nil {
		if v := headers.Get("Idempotency-Key"); v != "" {
			req.Header.Set("Idempotency-Key", v)
		}
		if v := headers.Get("If-Match"); v != "" {
			req.Header.Set("If-Match", v)
		}
	}
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return resp, nil
}

func (c *Client) Health(ctx context.Context, cl Claims) (HealthStatus, error) {
	resp, err := c.Do(ctx, cl, http.MethodGet, "/internal/v1/healthz", nil, nil)
	if err != nil {
		return HealthStatus{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return HealthStatus{}, fmt.Errorf("taskforge: health status %d", resp.StatusCode)
	}
	var out HealthStatus
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return HealthStatus{}, fmt.Errorf("taskforge: decode health: %w", err)
	}
	return out, nil
}

// SyncWorkflow mirrors a project meta write into the task module .
// It returns nil only on a 2xx response; the caller treats a failure as a
// retryable/best-effort dual-write error and never blocks the meta write.
func (c *Client) SyncWorkflow(ctx context.Context, cl Claims, projectUID string, payload []byte) error {
	if strings.TrimSpace(projectUID) == "" {
		return fmt.Errorf("taskforge: sync workflow requires a project uid")
	}
	resp, err := c.Do(ctx, cl, http.MethodPost, "/internal/v1/workflows/"+url.PathEscape(projectUID)+"/sync", nil, payload)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf("taskforge: sync workflow: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
}

// DBWorkflowNode/DBWorkflowEdge/DBWorkflow are the task module DB workflow
// projection used by the read cutover.
type DBWorkflowNode struct {
	NodeKey string `json:"node_key"`
	Title   string `json:"title"`
	Status  string `json:"status"`
	TaskID  string `json:"task_id,omitempty"`
}

type DBWorkflowEdge struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type DBWorkflow struct {
	InstanceID string `json:"instance_id"`
	Status     string `json:"status"`
	// Version is the service-side workflow_instances version counter (
	// consistency anchor for the service-backed workflow read path).
	Version int64            `json:"version"`
	Nodes   []DBWorkflowNode `json:"nodes"`
	Edges   []DBWorkflowEdge `json:"edges"`
}

// GetWorkflow reads the DB workflow projection for a project .
// A 404 returns ErrUnavailable so the caller falls back to meta.
func (c *Client) GetWorkflow(ctx context.Context, cl Claims, projectUID string) (*DBWorkflow, error) {
	if strings.TrimSpace(projectUID) == "" {
		return nil, fmt.Errorf("taskforge: get workflow requires a project uid")
	}
	resp, err := c.Do(ctx, cl, http.MethodGet, "/internal/v1/workflows/"+url.PathEscape(projectUID), nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if resp.Header.Get("X-Atf-ACL-Hidden") == "1" {
			return nil, ErrACLHidden
		}
		return nil, ErrUnavailable
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("taskforge: get workflow: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out DBWorkflow
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("taskforge: decode workflow: %w", err)
	}
	return &out, nil
}

// ErrNotFound signals that the resource does not exist in the service (HTTP
// 404). It is an import-coverage signal, not an availability fault: callers
// may fall back to the legacy object for an unimported project, never for an
// ACL-hidden one (see ErrACLHidden).
var ErrNotFound = errors.New("taskforge: not found")

// ErrACLHidden is a service 404 that carries the internal
// X-Atf-ACL-Hidden: 1 marker: the resource exists but the caller is not a
// member/has no scope. It must NEVER fall back to legacy storage, otherwise
// the legacy read would re-expose an ACL-hidden project. External handlers
// answer the same hidden 404 as ErrNotFound.
var ErrACLHidden = errors.New("taskforge: acl hidden")

// StatusError is a non-2xx response from the service other than 404. It
// preserves the HTTP status so the caller can fail closed with the right
// response (for example a denied read hidden as 404) instead of treating
// every failure as a legacy fallback.
type StatusError struct {
	StatusCode int
	Path       string
	Body       string
}

func (e *StatusError) Error() string {
	msg := fmt.Sprintf("taskforge: GET %s: HTTP %d", e.Path, e.StatusCode)
	if e.Body != "" {
		msg += ": " + e.Body
	}
	return msg
}

// HTTPStatus returns the service HTTP status carried by err, or 0 when err
// did not come from a service HTTP response.
func HTTPStatus(err error) int {
	var se *StatusError
	if errors.As(err, &se) {
		return se.StatusCode
	}
	return 0
}

// metaReadLimit bounds the passthrough bodies of the service-backed
// reads (project/task detail, project task list).
const metaReadLimit = 8 << 20

// readJSON is the thin fetcher: fixed GET, bounded body, 404 mapped to
// ErrNotFound (or ErrACLHidden when the internal marker is set), non-2xx
// mapped to a typed StatusError.
func (c *Client) readJSON(ctx context.Context, cl Claims, path string, query url.Values) ([]byte, error) {
	resp, err := c.Do(ctx, cl, http.MethodGet, path, query, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if resp.Header.Get("X-Atf-ACL-Hidden") == "1" {
			return nil, ErrACLHidden
		}
		return nil, ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, &StatusError{StatusCode: resp.StatusCode, Path: path, Body: strings.TrimSpace(string(raw))}
	}
	return io.ReadAll(io.LimitReader(resp.Body, metaReadLimit))
}

// ResolveProjectRef resolves a project reference to the service's canonical
// project_uid. The service accepts a project_uid, a legacy project key, or a
// work.project_aliases alias on this read, so the controller never has to
// guess which namespace a protocol document's project_id belongs to. An
// unknown reference returns ErrNotFound (or ErrACLHidden when the service
// hides it) — callers must fail closed, never write the raw ref as a uid.
func (c *Client) ResolveProjectRef(ctx context.Context, cl Claims, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fmt.Errorf("taskforge: resolve project ref requires a project uid, key or alias")
	}
	body, err := c.readJSON(ctx, cl, "/internal/v1/projects/"+url.PathEscape(ref), nil)
	if err != nil {
		return "", err
	}
	var p struct {
		ProjectUID string `json:"project_uid"`
	}
	if jerr := json.Unmarshal(body, &p); jerr != nil {
		return "", fmt.Errorf("taskforge: resolve project ref %q: decode: %w", ref, jerr)
	}
	if strings.TrimSpace(p.ProjectUID) == "" {
		return "", fmt.Errorf("taskforge: resolve project ref %q: service returned no project_uid", ref)
	}
	return p.ProjectUID, nil
}

// GetProjectMeta reads the service project row (detail cutover). The
// raw JSON is returned so the controller can pass the service view through
// unchanged; X-Workflow-Source: service is set by the handler.
func (c *Client) GetProjectMeta(ctx context.Context, cl Claims, projectUID string) ([]byte, error) {
	if strings.TrimSpace(projectUID) == "" {
		return nil, fmt.Errorf("taskforge: get project meta requires a project uid")
	}
	return c.readJSON(ctx, cl, "/internal/v1/projects/"+url.PathEscape(projectUID), nil)
}

// GetTaskMeta reads the service task row (detail cutover).
// GetWorkerUID resolves a worker name to its service-issued worker_uid
// (R4b grants G1 / B+). Returns "" when the worker has no UID yet.
func (c *Client) GetWorkerUID(ctx context.Context, cl Claims, name string) (string, error) {
	data, err := c.readJSON(ctx, cl, "/internal/v1/workers/"+url.PathEscape(name)+"/uid", nil)
	if err != nil {
		return "", err
	}
	var resp struct {
		WorkerUID string `json:"worker_uid"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", err
	}
	return resp.WorkerUID, nil
}

func (c *Client) GetTaskMeta(ctx context.Context, cl Claims, taskID string) ([]byte, error) {
	if strings.TrimSpace(taskID) == "" {
		return nil, fmt.Errorf("taskforge: get task meta requires a task id")
	}
	return c.readJSON(ctx, cl, "/internal/v1/tasks/"+url.PathEscape(taskID), nil)
}

// GetProjectRooms reads the service-side room bindings of one project
// (L1 rooms cutover). The path segment may be the project UID or the
// project key — the service resolves both. The raw JSON is returned so the
// controller can pass the service view through unchanged; the handler sets
// X-Workflow-Source: service.
func (c *Client) GetProjectRooms(ctx context.Context, cl Claims, projectUID string) ([]byte, error) {
	if strings.TrimSpace(projectUID) == "" {
		return nil, fmt.Errorf("taskforge: get project rooms requires a project uid or key")
	}
	return c.readJSON(ctx, cl, "/internal/v1/projects/"+url.PathEscape(projectUID)+"/rooms", nil)
}

// PutProjectRoom binds one Matrix room to the project (SPEC-PROJECT-UID-CA
// v2 C-side public write face). The service owns the uniqueness rules
// (room_id primary key, uk_project_primary) and answers 201/409/400; the
// status and body are handed to the caller verbatim.
func (c *Client) PutProjectRoom(ctx context.Context, cl Claims, projectUID string, body []byte) (int, []byte, error) {
	if strings.TrimSpace(projectUID) == "" {
		return 0, nil, fmt.Errorf("taskforge: put project room requires a project uid or key")
	}
	resp, err := c.Do(ctx, cl, http.MethodPut, "/internal/v1/projects/"+url.PathEscape(projectUID)+"/rooms", nil, body)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, rerr := io.ReadAll(resp.Body)
	if rerr != nil {
		return 0, nil, fmt.Errorf("taskforge: read project room binding response: %w", rerr)
	}
	return resp.StatusCode, data, nil
}

// DeleteProjectRoom removes one room binding of the project. The service
// answers 200 with {deleted:true} or 404 when the room is not bound; the
// status and body are handed to the caller verbatim.
func (c *Client) DeleteProjectRoom(ctx context.Context, cl Claims, projectUID, roomID string) (int, []byte, error) {
	if strings.TrimSpace(projectUID) == "" || strings.TrimSpace(roomID) == "" {
		return 0, nil, fmt.Errorf("taskforge: delete project room requires a project uid or key and room id")
	}
	resp, err := c.Do(ctx, cl, http.MethodDelete, "/internal/v1/projects/"+url.PathEscape(projectUID)+"/rooms/"+url.PathEscape(roomID), nil, nil)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, rerr := io.ReadAll(resp.Body)
	if rerr != nil {
		return 0, nil, fmt.Errorf("taskforge: read project room unbind response: %w", rerr)
	}
	return resp.StatusCode, data, nil
}

// GetProjectEvents reads the service's task transition event feed for
// one project (L1 events cutover). The service answers in the
// controller-local response shape (project_id + events[] + next_cursor),
// so the caller serves the bytes verbatim. limit is 1..200; cursor is
// the opaque service-issued resume anchor ("" = from the start).
func (c *Client) GetProjectEvents(ctx context.Context, cl Claims, projectUID string, limit int, cursor string) ([]byte, error) {
	if strings.TrimSpace(projectUID) == "" {
		return nil, fmt.Errorf("taskforge: get project events requires a project uid or key")
	}
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	return c.readJSON(ctx, cl, "/internal/v1/projects/"+url.PathEscape(projectUID)+"/events", q)
}

// GetProjectHistory reads the service-plane project lifecycle history
// (C① new feature; PROJECT-P1-HISTORY-20261209.md). The service answers in
// its own response shape ({project_uid, snapshots[], count}) and the caller
// serves the bytes verbatim. Pre-feature projects answer an honest empty
// list (count: 0) rather than a 404, so the controller cutover treats a
// 200 as authoritative even when empty.
func (c *Client) GetProjectHistory(ctx context.Context, cl Claims, projectUID string) ([]byte, error) {
	if strings.TrimSpace(projectUID) == "" {
		return nil, fmt.Errorf("taskforge: get project history requires a project uid or key")
	}
	return c.readJSON(ctx, cl, "/internal/v1/projects/"+url.PathEscape(projectUID)+"/history", nil)
}

// ListProjectTasks reads the service task rows for one project (
// workflow cutover: assignee enrichment and the includeTasks payload).
func (c *Client) ListProjectTasks(ctx context.Context, cl Claims, projectUID string) ([]byte, error) {
	if strings.TrimSpace(projectUID) == "" {
		return nil, fmt.Errorf("taskforge: list project tasks requires a project uid")
	}
	q := url.Values{}
	q.Set("project_uid", projectUID)
	return c.readJSON(ctx, cl, "/internal/v1/tasks", q)
}

// ListProjectNodes reads the service-owned project node tree (subproject /
// phase / module display rows). The path segment may be the project UID or
// the project key — the service resolves both. Authorization is the service
// project ACL applied on the resolved project; a denied read is the same
// (ACL-hidden) 404 as a missing project.
func (c *Client) ListProjectNodes(ctx context.Context, cl Claims, projectUID string) ([]byte, error) {
	if strings.TrimSpace(projectUID) == "" {
		return nil, fmt.Errorf("taskforge: list project nodes requires a project uid")
	}
	return c.readJSON(ctx, cl, "/internal/v1/projects/"+url.PathEscape(projectUID)+"/nodes", nil)
}

// ListTeamTasks reads the service task rows attributed to one storage team
// (the recovery cutover recovery cutover: the service-side equivalent of the classic OSS
// scan of teams/{team}/shared/tasks/). An empty teamID omits the team
// filter, which the caller then narrows to team-less rows (the global
// scope of shared/tasks/).
func (c *Client) ListTeamTasks(ctx context.Context, cl Claims, teamID string) ([]byte, error) {
	q := url.Values{}
	if teamID != "" {
		q.Set("team_id", teamID)
	}
	return c.readJSON(ctx, cl, "/internal/v1/tasks", q)
}

// NotificationRoute is one service ops.notification_routes row. The controller
// owns the route that delivers task.submit/task.accept signals to its internal
// webhook; the service publisher falls back to its queue channel for event
// kinds with no matching route, so without this row an accepted candidate is
// never projected into the main Task plan and dependents are never dispatched.
type NotificationRoute struct {
	RouteID    string   `json:"route_id,omitempty"`
	ScopeType  string   `json:"scope_type"`
	ScopeID    string   `json:"scope_id,omitempty"`
	EventKinds []string `json:"event_kinds"`
	Channel    string   `json:"channel"`
	Target     string   `json:"target,omitempty"`
	Enabled    bool     `json:"enabled"`
}

// UpsertNotificationRoute creates or replaces one service notification route.
// The route id is stable, so a repeated call is an idempotent upsert (the
// service uses INSERT .. ON DUPLICATE KEY UPDATE on route_id).
func (c *Client) UpsertNotificationRoute(ctx context.Context, cl Claims, route NotificationRoute) error {
	body, err := json.Marshal(route)
	if err != nil {
		return fmt.Errorf("taskforge: encode notification route: %w", err)
	}
	resp, err := c.Do(ctx, cl, http.MethodPost, "/internal/v1/notifications/routes", nil, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("taskforge: upsert notification route: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}
