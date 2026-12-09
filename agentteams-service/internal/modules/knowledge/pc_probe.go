package knowledge

import (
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
// its internal face (no new proxy routes are added by W4):

//	GET {base}/scopes/{pc_scope_id}/artifacts/{family}?limit=&cursor=
//	GET {base}/scopes/{pc_scope_id}/artifacts/{family}/{artifact_id}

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

func tail(s string, n int) string {
	if len(s) <= n {
		return strings.TrimSpace(s)
	}
	return "..." + strings.TrimSpace(s[len(s)-n:])
}
