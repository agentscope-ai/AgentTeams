// Package resourcereader reads res.* documents from the agentteams-service
// internal face (R3-2 P5): GET /internal/v1/resources/{kind}[/{name}].
//
// It is the shared typed read face for hidden CR reads in handlers that
// used to call client.Get/List on Worker/Team/Human/Manager CRs. The
// service returns CR-shaped documents for all four kinds, so callers
// decode straight into api/v1beta1 types. A Reader built without a
// service URL or token is unconfigured: Configured reports false and
// callers keep the CR fallback (KINE=on). When configured, a transport
// or non-404 error is returned to the caller instead of silently
// falling back to a possibly-dead CR client.
package resourcereader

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

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

// Reader fetches CR-shaped resource documents from the service.
type Reader struct {
	baseURL string
	token   string
	client  *http.Client
	seq     atomic.Uint64
	now     func() time.Time
}

// New builds a Reader. Callers must supply a non-empty service URL and
// the shared internal token; otherwise the Reader is unconfigured.
func New(serviceURL, token string) *Reader {
	return &Reader{
		baseURL: strings.TrimRight(strings.TrimSpace(serviceURL), "/"),
		token:   strings.TrimSpace(token),
		client:  &http.Client{Timeout: 10 * time.Second},
		now:     time.Now,
	}
}

// Configured reports whether a service URL and token were supplied.
func (r *Reader) Configured() bool {
	return r != nil && r.baseURL != "" && r.token != ""
}

func (r *Reader) requestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("read-%d-%s", r.seq.Add(1), hex.EncodeToString(b[:]))
}

// GetDoc fetches one resource document by kind and name. The second
// return is false when the resource is absent (HTTP 404).
func (r *Reader) GetDoc(ctx context.Context, kind, name string) (json.RawMessage, bool, error) {
	if !r.Configured() {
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
func (r *Reader) ListDocs(ctx context.Context, kind string) ([]json.RawMessage, error) {
	if !r.Configured() {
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

func (r *Reader) do(ctx context.Context, kind, name string) (int, []byte, error) {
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

// get decodes one document into out. found is false when absent.
func (r *Reader) get(ctx context.Context, kind, name string, out any) (bool, error) {
	raw, found, err := r.GetDoc(ctx, kind, name)
	if err != nil || !found {
		return found, err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return false, fmt.Errorf("decode service %s %q: %w", kind, name, err)
	}
	return true, nil
}

// list decodes all documents of a kind into the list object's Items.
func (r *Reader) list(ctx context.Context, kind string, out any) error {
	docs, err := r.ListDocs(ctx, kind)
	if err != nil {
		return err
	}
	items := make([]json.RawMessage, 0, len(docs))
	items = append(items, docs...)
	// Decode through a generic envelope so each List type keeps its
	// Items field; callers pass a pointer to the v1beta1 List type.
	var envelope struct {
		Items []json.RawMessage `json:"items"`
	}
	envelope.Items = items
	raw, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode service list %s: %w", kind, err)
	}
	return nil
}

// GetWorker fetches one Worker CR-shaped document. found is false
// when the worker is absent.
func (r *Reader) GetWorker(ctx context.Context, name string, out *v1beta1.Worker) (bool, error) {
	return r.get(ctx, "workers", name, out)
}

// GetTeam fetches one Team CR-shaped document.
func (r *Reader) GetTeam(ctx context.Context, name string, out *v1beta1.Team) (bool, error) {
	return r.get(ctx, "teams", name, out)
}

// GetHuman fetches one Human CR-shaped document.
func (r *Reader) GetHuman(ctx context.Context, name string, out *v1beta1.Human) (bool, error) {
	return r.get(ctx, "humans", name, out)
}

// GetManager fetches one Manager CR-shaped document.
func (r *Reader) GetManager(ctx context.Context, name string, out *v1beta1.Manager) (bool, error) {
	return r.get(ctx, "managers", name, out)
}

// ListWorkers fetches all Worker documents.
func (r *Reader) ListWorkers(ctx context.Context, out *v1beta1.WorkerList) error {
	return r.list(ctx, "workers", out)
}

// ListTeams fetches all Team documents.
func (r *Reader) ListTeams(ctx context.Context, out *v1beta1.TeamList) error {
	return r.list(ctx, "teams", out)
}

// ListHumans fetches all Human documents.
func (r *Reader) ListHumans(ctx context.Context, out *v1beta1.HumanList) error {
	return r.list(ctx, "humans", out)
}

// ListManagers fetches all Manager documents.
func (r *Reader) ListManagers(ctx context.Context, out *v1beta1.ManagerList) error {
	return r.list(ctx, "managers", out)
}
