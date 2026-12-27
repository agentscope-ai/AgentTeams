package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// ServiceResourceReader reads res.* documents from the service internal
// face (R3-2 P5): GET /internal/v1/resources/{kind}[/{name}]. Handlers
// that used to call h.client.Get/List on CRs use this reader when
// ServiceURL + InternalToken are configured, so the read survives
// AGENTTEAMS_KINE=off. A nil reader keeps the CR fallback.
type ServiceResourceReader struct {
	baseURL string
	token   string
	client  *http.Client
	seq     atomic.Uint64
	now     func() time.Time
}

// NewServiceResourceReader builds a reader. Callers must supply a
// non-empty service URL and the shared internal token.
func NewServiceResourceReader(serviceURL, token string) *ServiceResourceReader {
	return &ServiceResourceReader{
		baseURL: strings.TrimRight(strings.TrimSpace(serviceURL), "/"),
		token:   strings.TrimSpace(token),
		client:  &http.Client{Timeout: 10 * time.Second},
		now:     time.Now,
	}
}

func (r *ServiceResourceReader) requestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("read-%d-%s", r.seq.Add(1), hex.EncodeToString(b[:]))
}

// GetDoc fetches one resource document by kind and name. The second
// return is false when the resource is absent (HTTP 404).
func (r *ServiceResourceReader) GetDoc(ctx context.Context, kind, name string) (json.RawMessage, bool, error) {
	if r == nil || r.baseURL == "" || r.token == "" {
		return nil, false, fmt.Errorf("service resource reader is not configured")
	}
	status, raw, err := r.do(ctx, kind, name)
	if err != nil {
		return nil, false, err
	}
	if status == http.StatusNotFound {
		return nil, false, nil
	}
	if status != http.StatusOK {
		return nil, false, fmt.Errorf("service resource read %s/%s: HTTP %d: %s", kind, name, status, strings.TrimSpace(string(raw)))
	}
	return json.RawMessage(raw), true, nil
}

// ListDocs fetches all documents of a kind.
func (r *ServiceResourceReader) ListDocs(ctx context.Context, kind string) ([]json.RawMessage, error) {
	if r == nil || r.baseURL == "" || r.token == "" {
		return nil, fmt.Errorf("service resource reader is not configured")
	}
	status, raw, err := r.do(ctx, kind, "")
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("service resource list %s: HTTP %d: %s", kind, status, strings.TrimSpace(string(raw)))
	}
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("decode service resource list %s: %w", kind, err)
	}
	return list.Items, nil
}

func (r *ServiceResourceReader) do(ctx context.Context, kind, name string) (int, []byte, error) {
	path := "/internal/v1/resources/" + kind
	if name != "" {
		path += "/" + name
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.baseURL+path, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("build resource read request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("X-AT-Timestamp", r.now().UTC().Format(time.RFC3339))
	req.Header.Set("X-AT-Request-Id", r.requestID())
	resp, err := r.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("service resource read request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("read service resource response: %w", err)
	}
	return resp.StatusCode, raw, nil
}
