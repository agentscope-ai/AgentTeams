package knowledge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// reme_graph.go is the agent KB/KG graph authority client.
//
// Agent graphs come from ReMe's graph_snapshot job. Two deployed shapes are
// supported by the same parser:
//   - QwenPaw embedded remelight: GET /api/agents/{agentID}/memory/graph
//     returns the GraphSnapshot object directly (plus section/relative_path
//     annotations);
//   - ReMe HTTP service: POST /graph_snapshot returns the ReMe Response
//     envelope {answer: GraphSnapshot, success, metadata}.
//
// The client is deliberately opt-in: the indexer only calls it when a URL
// template is configured. Any transport/HTTP/parse failure falls back to the
// existing S3 Markdown wikilink extraction (see agent_graph.go); an agent
// scope must never disappear because a ReMe graph endpoint is unreachable.

// GraphSnapshotNode is one node in a ReMe GraphSnapshot (version 1). The
// section/relative_path fields are QwenPaw additions and are intentionally
// accepted but not used: node IDs/paths are already workspace-relative.
type GraphSnapshotNode struct {
	ID           string `json:"id"`
	Path         string `json:"path"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	Indexed      bool   `json:"indexed"`
	Virtual      bool   `json:"virtual"`
	Section      string `json:"section,omitempty"`
	RelativePath string `json:"relative_path,omitempty"`
}

// GraphSnapshotEdge is one directed category or wikilink edge.
type GraphSnapshotEdge struct {
	Source       string `json:"source"`
	Target       string `json:"target"`
	TargetAnchor string `json:"target_anchor,omitempty"`
}

// GraphSnapshot is the frozen ReMe graph_snapshot payload (version 1).
type GraphSnapshot struct {
	Version int                 `json:"version"`
	Nodes   []GraphSnapshotNode `json:"nodes"`
	Edges   []GraphSnapshotEdge `json:"edges"`
}

// GraphSnapshotSource reads one agent scope's authoritative ReMe graph.
// Implementations are injectable for tests; the production implementation is
// HTTPGraphSnapshotClient.
type GraphSnapshotSource interface {
	GraphSnapshot(ctx context.Context, owner string) (*GraphSnapshot, error)
}

// GraphSnapshotHTTPError reports a non-2xx response. The body is bounded and
// retained for operator diagnostics; it is never rendered to end users.
type GraphSnapshotHTTPError struct {
	StatusCode int
	Body       string
}

func (e *GraphSnapshotHTTPError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("knowledge: reme graph snapshot: HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("knowledge: reme graph snapshot: HTTP %d: %s", e.StatusCode, e.Body)
}

// HTTPGraphSnapshotConfig configures the generic ReMe/QwenPaw graph client.
// URLTemplate must contain {owner}; it may also contain {agent_id} for
// QwenPaw's /api/agents/{agentID}/memory/graph route.
type HTTPGraphSnapshotConfig struct {
	URLTemplate string
	Method      string
	AgentID     string
	BearerToken string
	Timeout     time.Duration
	Client      *http.Client
}

// HTTPGraphSnapshotClient calls one configured ReMe graph endpoint per agent.
type HTTPGraphSnapshotClient struct {
	urlTemplate string
	method      string
	agentID     string
	bearerToken string
	client      *http.Client
}

const (
	defaultGraphSnapshotTimeout = 5 * time.Second
	maxGraphSnapshotBodyBytes   = 8 << 20 // 8 MiB: a defensive read cap, not a contract
	maxGraphSnapshotErrorBytes  = 512
)

var graphSnapshotOwnerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// NewHTTPGraphSnapshotClient validates and constructs the client. The URL
// template must contain {owner}; this prevents one static endpoint from being
// silently reused for every agent scope.
func NewHTTPGraphSnapshotClient(cfg HTTPGraphSnapshotConfig) (*HTTPGraphSnapshotClient, error) {
	template := strings.TrimSpace(cfg.URLTemplate)
	if template == "" {
		return nil, errors.New("knowledge: reme graph URL template is empty")
	}
	if !strings.Contains(template, "{owner}") {
		return nil, errors.New("knowledge: reme graph URL template must contain {owner}")
	}
	method := strings.ToUpper(strings.TrimSpace(cfg.Method))
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodPost {
		return nil, fmt.Errorf("knowledge: reme graph method %q is not GET or POST", cfg.Method)
	}
	agentID := strings.TrimSpace(cfg.AgentID)
	if agentID == "" {
		agentID = "default"
	}
	if !validGraphSnapshotPart(agentID) {
		return nil, fmt.Errorf("knowledge: invalid reme graph agent id %q", agentID)
	}
	sample := strings.NewReplacer("{owner}", "owner", "{agent_id}", agentID).Replace(template)
	parsed, err := url.Parse(sample)
	if err != nil || parsed.Host == "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("knowledge: invalid reme graph URL template %q", template)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultGraphSnapshotTimeout
	}
	client := cfg.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	return &HTTPGraphSnapshotClient{
		urlTemplate: template,
		method:      method,
		agentID:     agentID,
		bearerToken: strings.TrimSpace(cfg.BearerToken),
		client:      client,
	}, nil
}

func validGraphSnapshotPart(value string) bool {
	return value != "" && value != "." && value != ".." &&
		!strings.Contains(value, "..") && graphSnapshotOwnerPattern.MatchString(value)
}

// GraphSnapshot implements GraphSnapshotSource.
func (c *HTTPGraphSnapshotClient) GraphSnapshot(ctx context.Context, owner string) (*GraphSnapshot, error) {
	owner = strings.TrimSpace(owner)
	if !validGraphSnapshotPart(owner) {
		return nil, fmt.Errorf("knowledge: invalid agent owner %q for reme graph", owner)
	}
	endpoint := strings.NewReplacer(
		"{owner}", owner,
		"{agent_id}", c.agentID,
	).Replace(c.urlTemplate)
	var body io.Reader
	if c.method == http.MethodPost {
		body = strings.NewReader("{}")
	}
	req, err := http.NewRequestWithContext(ctx, c.method, endpoint, body)
	if err != nil {
		return nil, fmt.Errorf("knowledge: build reme graph request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if c.method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("knowledge: reme graph request for %s: %w", owner, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxGraphSnapshotBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("knowledge: read reme graph response for %s: %w", owner, err)
	}
	if len(raw) > maxGraphSnapshotBodyBytes {
		return nil, fmt.Errorf("knowledge: reme graph response for %s exceeds %d bytes", owner, maxGraphSnapshotBodyBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &GraphSnapshotHTTPError{
			StatusCode: resp.StatusCode,
			Body:       boundedGraphSnapshotBody(raw),
		}
	}
	return ParseGraphSnapshot(raw)
}

func boundedGraphSnapshotBody(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if len(text) > maxGraphSnapshotErrorBytes {
		text = text[:maxGraphSnapshotErrorBytes]
	}
	return text
}

// ParseGraphSnapshot decodes either a direct GraphSnapshot document
// (QwenPaw memory/graph) or a ReMe Response envelope whose answer is the
// snapshot (POST /graph_snapshot). Unknown fields are ignored so QwenPaw's
// section/relative_path annotations remain compatible.
func ParseGraphSnapshot(raw []byte) (*GraphSnapshot, error) {
	var envelope struct {
		Answer  json.RawMessage     `json:"answer"`
		Success *bool               `json:"success"`
		Version int                 `json:"version"`
		Nodes   []GraphSnapshotNode `json:"nodes"`
		Edges   []GraphSnapshotEdge `json:"edges"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("knowledge: parse reme graph snapshot: %w", err)
	}
	if envelope.Success != nil && !*envelope.Success {
		message := strings.TrimSpace(string(envelope.Answer))
		if message == "" {
			message = "response reported success=false"
		}
		if len(message) > maxGraphSnapshotErrorBytes {
			message = message[:maxGraphSnapshotErrorBytes]
		}
		return nil, fmt.Errorf("knowledge: reme graph snapshot failed: %s", message)
	}
	var snapshot GraphSnapshot
	if len(envelope.Answer) > 0 && string(envelope.Answer) != "null" {
		if err := json.Unmarshal(envelope.Answer, &snapshot); err != nil {
			return nil, fmt.Errorf("knowledge: parse reme graph snapshot answer: %w", err)
		}
	} else {
		snapshot = GraphSnapshot{
			Version: envelope.Version,
			Nodes:   envelope.Nodes,
			Edges:   envelope.Edges,
		}
	}
	if snapshot.Version != 1 {
		return nil, fmt.Errorf("knowledge: unsupported reme graph snapshot version %d", snapshot.Version)
	}
	if snapshot.Nodes == nil {
		snapshot.Nodes = []GraphSnapshotNode{}
	}
	if snapshot.Edges == nil {
		snapshot.Edges = []GraphSnapshotEdge{}
	}
	return &snapshot, nil
}
