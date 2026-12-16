package knowledge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// pc_probe.go is the PowerContext-side reader of the knowledge indexer.
// It speaks only the artifact routes the service proxy already exposes on
// its internal face (no new proxy routes are added):

//	GET {base}/scopes/{pc_scope_id}/artifacts/{family}?limit=&cursor=
//	GET {base}/scopes/{pc_scope_id}/artifacts/{family}/{artifact_id}
//	POST {base}/memory/list   (body states=["active"])
//
// The last route is the PowerContext atomic-memory list
// (POST /v1/atomic-memory/list). Unlike the generic artifact collection
// route, it filters by artifact lifecycle state and is therefore the only
// enumeration that excludes forgotten (tombstoned) memory records.

// base is the service own internal face (http://<loopback>/internal/v1/mem)
// and the probe authenticates with the service internal bearer token plus
// the replay-window timestamp and request-id headers, the same guard chain
// every other internal caller uses.

// PCProbe reads one PowerContext scope artifact collection.
type PCProbe interface {
	// ArtifactPage returns one page of a family artifact collection;
	// cursor "" starts at the first page, and the returned next cursor is
	// "" when the page is the last one.
	ArtifactPage(ctx context.Context, pcScopeID, family, cursor string) ([]pcArtifactItem, string, error)
	// Artifact returns one artifact revision, including its content.
	Artifact(ctx context.Context, pcScopeID, family, artifactID string) (*pcArtifactItem, error)
	// ListActiveMemories returns one page of the scope's active
	// atomic-memory records; cursor "" starts at the first page and the
	// returned next cursor is "" when the page is the last one. Forgotten,
	// merged and retired records never appear (PC filters server-side).
	ListActiveMemories(ctx context.Context, pcScopeID, cursor string) ([]pcAtomicMemoryRecord, string, error)
}

// pcArtifactItem mirrors the powercontext ArtifactCollectionItem /
// ArtifactRevision wire shape (fields the indexer consumes).
type pcArtifactItem struct {
	ScopeID       string          `json:"scope_id"`
	Family        string          `json:"family"`
	ArtifactID    string          `json:"artifact_id"`
	Revision      int64           `json:"revision"`
	Content       json.RawMessage `json:"content"`
	Sources       []pcSourceRef   `json:"sources"`
	Artifacts     []pcArtifactRef `json:"artifacts"`
	ContentDigest string          `json:"content_digest"`
	Title         *string         `json:"title"`
	Summary       *string         `json:"summary"`
	PublishedAt   *time.Time      `json:"published_at"`
}

type pcSourceRef struct {
	SourceType string `json:"source_type"`
	SourceID   string `json:"source_id"`
}

type pcArtifactRef struct {
	Family     string `json:"family"`
	ArtifactID string `json:"artifact_id"`
	Revision   int64  `json:"revision"`
}

type pcArtifactPage struct {
	Items      []pcArtifactItem `json:"items"`
	NextCursor *string          `json:"next_cursor"`
}

// pcAtomicMemoryRecord mirrors the powercontext AtomicMemoryRecord wire
// shape of POST /v1/atomic-memory/list (fields the indexer consumes).
type pcAtomicMemoryRecord struct {
	Artifact     pcAtomicArtifactRef `json:"artifact"`
	Kind         string              `json:"kind"`
	Text         string              `json:"text"`
	State        string              `json:"state"`
	StateVersion int64               `json:"state_version"`
	MergedIntoID *string             `json:"merged_into_id"`
}

type pcAtomicArtifactRef struct {
	Family     string `json:"family"`
	ArtifactID string `json:"artifact_id"`
	Revision   int64  `json:"revision"`
}

type pcAtomicMemoryPage struct {
	Items      []pcAtomicMemoryRecord `json:"items"`
	NextCursor *string                `json:"next_cursor"`
}

// HTTPPCProbe is the PCProbe over the internal proxy face.
type HTTPPCProbe struct {
	BaseURL string // e.g. http://127.0.0.1:18080/internal/v1/mem
	Token   string
	Client  *http.Client
	Now     func() time.Time
}

// NewHTTPPCProbe builds the probe; client/now defaults are 30s and time.Now.
func NewHTTPPCProbe(baseURL, token string) *HTTPPCProbe {
	return &HTTPPCProbe{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Token:   token,
		Client:  &http.Client{Timeout: 30 * time.Second},
		Now:     time.Now,
	}
}

// ArtifactPage implements PCProbe.
func (p *HTTPPCProbe) ArtifactPage(ctx context.Context, pcScopeID, family, cursor string) ([]pcArtifactItem, string, error) {
	rawURL := p.BaseURL + "/scopes/" + url.PathEscape(pcScopeID) +
		"/artifacts/" + url.PathEscape(family) + "?limit=100"
	if cursor != "" {
		rawURL += "&cursor=" + url.QueryEscape(cursor)
	}
	var page pcArtifactPage
	if err := p.get(ctx, rawURL, &page); err != nil {
		return nil, "", err
	}
	next := ""
	if page.NextCursor != nil {
		next = *page.NextCursor
	}
	return page.Items, next, nil
}

// Artifact implements PCProbe.
func (p *HTTPPCProbe) Artifact(ctx context.Context, pcScopeID, family, artifactID string) (*pcArtifactItem, error) {
	rawURL := p.BaseURL + "/scopes/" + url.PathEscape(pcScopeID) +
		"/artifacts/" + url.PathEscape(family) + "/" + url.PathEscape(artifactID)
	var item pcArtifactItem
	if err := p.get(ctx, rawURL, &item); err != nil {
		return nil, err
	}
	return &item, nil
}

// ListActiveMemories implements PCProbe over the state-filtered
// atomic-memory list. states=["active"] is explicit (not the server
// default) so the KB projection cannot silently start including
// tombstones if the upstream default ever changes.
func (p *HTTPPCProbe) ListActiveMemories(ctx context.Context, pcScopeID, cursor string) ([]pcAtomicMemoryRecord, string, error) {
	body := map[string]any{
		"scope_id": pcScopeID,
		"states":   []string{"active"},
		"limit":    100,
	}
	if cursor != "" {
		body["cursor"] = cursor
	}
	var page pcAtomicMemoryPage
	if err := p.post(ctx, "/memory/list", body, &page); err != nil {
		return nil, "", err
	}
	next := ""
	if page.NextCursor != nil {
		next = *page.NextCursor
	}
	return page.Items, next, nil
}

func (p *HTTPPCProbe) get(ctx context.Context, rawURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("knowledge/pcprobe: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+p.Token)
	req.Header.Set("X-AT-Timestamp", p.Now().UTC().Format(time.RFC3339))
	req.Header.Set("X-AT-Request-Id", "knowledge-indexer-"+time.Now().UTC().Format("20060102T150405.000000000Z"))

	resp, err := p.Client.Do(req)
	if err != nil {
		return fmt.Errorf("knowledge/pcprobe: %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("knowledge/pcprobe: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("knowledge/pcprobe: %s: HTTP %d: %s", rawURL, resp.StatusCode, tail(string(body), 256))
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("knowledge/pcprobe: decode response from %s: %w", rawURL, err)
	}
	return nil
}

// post sends one JSON request against {base}{path} with the same auth
// headers and response handling as get.
func (p *HTTPPCProbe) post(ctx context.Context, path string, payload any, out any) error {
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("knowledge/pcprobe: encode body for %s: %w", path, err)
	}
	rawURL := p.BaseURL + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(rawBody))
	if err != nil {
		return fmt.Errorf("knowledge/pcprobe: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+p.Token)
	req.Header.Set("X-AT-Timestamp", p.Now().UTC().Format(time.RFC3339))
	req.Header.Set("X-AT-Request-Id", "knowledge-indexer-"+time.Now().UTC().Format("20060102T150405.000000000Z"))
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.Client.Do(req)
	if err != nil {
		return fmt.Errorf("knowledge/pcprobe: %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("knowledge/pcprobe: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("knowledge/pcprobe: %s: HTTP %d: %s", rawURL, resp.StatusCode, tail(string(body), 256))
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("knowledge/pcprobe: decode response from %s: %w", rawURL, err)
	}
	return nil
}

func tail(s string, n int) string {
	if len(s) <= n {
		return strings.TrimSpace(s)
	}
	return "..." + strings.TrimSpace(s[len(s)-n:])
}
