package auth

// ModelAccessTable read seam (R3-1).
//
// The shared model-grant tables moved from ModelAccessTable CRs to the
// service's res.model_access_tables. The public CRUD routes already forward
// to the service under AGENTTEAMS_SERVICE_MODEL_ACCESS_TABLE_CUTOVER; the
// controller still resolves table references indirectly when it previews a
// worker's effective model access, validates Human write payloads and checks
// a caller's grant set on model-changing writes. Those reads must follow the
// same cutover, otherwise they would resolve against an empty/stale CR
// projection and silently fail closed (a table-scoped Human would see an
// empty grant set).
//
// serviceModelAccessTableLookup reads the service's internal
// /internal/v1/model-access-tables/{name} route with the shared internal
// token (the controller -> service internal contract, same as the
// ExternalAgent store). It never falls back to CRs: a transport/5xx failure
// is returned to the caller so the two stores can never both claim authority.
// The CR fallback is selected by the caller only while the cutover flag is
// off (lookup not configured).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

// ErrModelAccessTableNotFound marks a table name the service does not know
// (deleted, or never created). Callers map it to the same "unknown model
// access table" dangling-reference semantics the CR path used.
var ErrModelAccessTableNotFound = errors.New("model access table not found")

// ModelAccessTableSummary is one service-owned table in list form.
type ModelAccessTableSummary struct {
	Name string
	Spec *v1beta1.ModelAccessTableSpec
}

// ModelAccessTableLookup is the read face of the service-owned grant tables.
type ModelAccessTableLookup interface {
	GetModelAccessTableSpec(ctx context.Context, name string) (*v1beta1.ModelAccessTableSpec, error)
	ListModelAccessTableSummaries(ctx context.Context) ([]ModelAccessTableSummary, error)
}

type serviceModelAccessTableLookup struct {
	baseURL string
	token   string
	client  *http.Client
	now     func() time.Time
	seq     atomic.Uint64
}

// NewServiceModelAccessTableLookup builds the service-backed table reader.
// An empty service URL or token leaves a structurally unusable lookup;
// callers configure it only when both are present.
func NewServiceModelAccessTableLookup(serviceURL, token string) ModelAccessTableLookup {
	return &serviceModelAccessTableLookup{
		baseURL: strings.TrimRight(strings.TrimSpace(serviceURL), "/"),
		token:   strings.TrimSpace(token),
		client:  &http.Client{Timeout: 10 * time.Second},
		now:     time.Now,
	}
}

// unavailableModelAccessTableLookup is installed when the cutover is ON but
// the controller has no service URL / internal token to reach the service
// rows. It fails every read instead of letting the handlers silently fall
// back to the ModelAccessTable CRD projection, which would resolve grants
// against a store the cutover no longer maintains. The error text names the
// missing configuration so the failure is actionable.
type unavailableModelAccessTableLookup struct {
	reason string
}

// NewUnavailableModelAccessTableLookup returns a lookup that fails closed
// with reason. Use it when the cutover is enabled but the service endpoint
// is not configured.
func NewUnavailableModelAccessTableLookup(reason string) ModelAccessTableLookup {
	return &unavailableModelAccessTableLookup{reason: reason}
}

func (u *unavailableModelAccessTableLookup) GetModelAccessTableSpec(context.Context, string) (*v1beta1.ModelAccessTableSpec, error) {
	return nil, errors.New(u.reason)
}

func (u *unavailableModelAccessTableLookup) ListModelAccessTableSummaries(context.Context) ([]ModelAccessTableSummary, error) {
	return nil, errors.New(u.reason)
}

func (s *serviceModelAccessTableLookup) requestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("mat-%d-%s", s.seq.Add(1), hex.EncodeToString(b[:]))
}

func (s *serviceModelAccessTableLookup) do(ctx context.Context, name string) (int, []byte, error) {
	if s.baseURL == "" || s.token == "" {
		return 0, nil, fmt.Errorf("model access table service read is not configured (service URL and internal token are required)")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		s.baseURL+"/internal/v1/model-access-tables/"+url.PathEscape(name), nil)
	if err != nil {
		return 0, nil, fmt.Errorf("build model access table request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("X-AT-Timestamp", s.now().UTC().Format(time.RFC3339))
	req.Header.Set("X-AT-Request-Id", s.requestID())
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("model access table service request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("read model access table service response: %w", err)
	}
	return resp.StatusCode, raw, nil
}

// GetModelAccessTableSpec reads one table's spec from the service. A 404 is
// ErrModelAccessTableNotFound; every other non-2xx (including a malformed
// payload) is an error the caller surfaces as a backend failure — never a
// silent "no table" that would fail a valid grant set closed.
func (s *serviceModelAccessTableLookup) GetModelAccessTableSpec(ctx context.Context, name string) (*v1beta1.ModelAccessTableSpec, error) {
	status, raw, err := s.do(ctx, name)
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusOK:
		var rec struct {
			Name      string                      `json:"name"`
			Main      *v1beta1.ModelAccessSurface `json:"main"`
			Spawn     *v1beta1.ModelAccessSurface `json:"spawn"`
			CodingCli []v1beta1.ModelAccessCli    `json:"codingCli"`
		}
		if err := json.Unmarshal(raw, &rec); err != nil {
			return nil, fmt.Errorf("decode model access table service response: %w", err)
		}
		return &v1beta1.ModelAccessTableSpec{Main: rec.Main, Spawn: rec.Spawn, CodingCli: rec.CodingCli}, nil
	case http.StatusNotFound:
		return nil, ErrModelAccessTableNotFound
	default:
		detail := strings.TrimSpace(string(raw))
		if len(detail) > 512 {
			detail = detail[:512]
		}
		return nil, fmt.Errorf("model access table service get %q: HTTP %d: %s", name, status, detail)
	}
}

// ListModelAccessTableSummaries reads all tables from the service internal
// list face. A non-200 is an error (never an empty list): the service is
// authoritative under the read cutover.
func (s *serviceModelAccessTableLookup) ListModelAccessTableSummaries(ctx context.Context) ([]ModelAccessTableSummary, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+"/internal/v1/model-access-tables", nil)
	if err != nil {
		return nil, fmt.Errorf("build model access table list request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("X-AT-Timestamp", s.now().UTC().Format(time.RFC3339))
	req.Header.Set("X-AT-Request-Id", s.requestID())
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("model access table service list request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read model access table list response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("model access table service list: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var body struct {
		Tables []struct {
			Name      string                      `json:"name"`
			Main      *v1beta1.ModelAccessSurface `json:"main"`
			Spawn     *v1beta1.ModelAccessSurface `json:"spawn"`
			CodingCli []v1beta1.ModelAccessCli    `json:"codingCli"`
		} `json:"tables"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("decode model access table list response: %w", err)
	}
	out := make([]ModelAccessTableSummary, 0, len(body.Tables))
	for _, t := range body.Tables {
		out = append(out, ModelAccessTableSummary{
			Name: t.Name,
			Spec: &v1beta1.ModelAccessTableSpec{Main: t.Main, Spawn: t.Spawn, CodingCli: t.CodingCli},
		})
	}
	return out, nil
}
