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

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// StatusHandler handles /healthz, /readyz, /api/v1/status, /api/v1/version.
//
// /healthz is pure liveness (process alive). /readyz reports whether the
// controller can serve traffic: with kine on, that the CR client is built;
// with AGENTTEAMS_KINE=off (P7), that the service answers /readyz. The
// readiness check is injected (see WithReadyCheck) so tests can pin both
// arms without a live apiserver.
//
// /api/v1/status reads counts from the service's
// GET /internal/v1/status/counts when a service URL + internal token are
// configured (WithServiceCounts); otherwise it falls back to CR Lists.
// A configured-but-failing service counts call returns 503 instead of
// silently falling back to CRs, so the two sources never both claim
// authority for the same response.
type StatusHandler struct {
	k8s       client.Client
	namespace string
	kubeMode  string
	version   string

	serviceURL    string
	internalToken string
	httpClient    *http.Client
	readyCheck    func() (bool, string)
	countsSeq     atomic.Uint64
}

func NewStatusHandler(k8s client.Client, namespace, kubeMode, version string) *StatusHandler {
	return &StatusHandler{
		k8s:        k8s,
		namespace:  namespace,
		kubeMode:   kubeMode,
		version:    version,
		httpClient: &http.Client{Timeout: 10 * time.Second},
	}
}

// WithServiceCounts enables the service counts source for
// /api/v1/status. Both values are required; a half-configured source is
// ignored (the CR List path stays).
func (h *StatusHandler) WithServiceCounts(serviceURL, internalToken string) *StatusHandler {
	if strings.TrimSpace(serviceURL) != "" && strings.TrimSpace(internalToken) != "" {
		h.serviceURL = strings.TrimRight(strings.TrimSpace(serviceURL), "/")
		h.internalToken = strings.TrimSpace(internalToken)
	}
	return h
}

// WithReadyCheck installs the /readyz predicate. The predicate reports
// (ready, reason); a nil predicate keeps /readyz equivalent to
// /healthz (pre-P1 behavior).
func (h *StatusHandler) WithReadyCheck(check func() (bool, string)) *StatusHandler {
	h.readyCheck = check
	return h
}

func (h *StatusHandler) Healthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "ok")
}

// Readyz handles GET /readyz.
func (h *StatusHandler) Readyz(w http.ResponseWriter, _ *http.Request) {
	if h.readyCheck == nil {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "ok")
		return
	}
	ready, reason := h.readyCheck()
	if !ready {
		httputil.WriteError(w, http.StatusServiceUnavailable, "not ready: "+reason)
		return
	}
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "ok")
}

type ClusterStatusResponse struct {
	KubeMode     string `json:"kubeMode"`
	TotalWorkers int    `json:"totalWorkers"`
	TotalTeams   int    `json:"totalTeams"`
	TotalHumans  int    `json:"totalHumans"`
}

func (h *StatusHandler) ClusterStatus(w http.ResponseWriter, r *http.Request) {
	if h.serviceURL != "" && h.internalToken != "" {
		counts, err := h.fetchServiceCounts(r.Context())
		if err != nil {
			httputil.WriteError(w, http.StatusServiceUnavailable, "status counts unavailable: "+err.Error())
			return
		}
		httputil.WriteJSON(w, http.StatusOK, ClusterStatusResponse{
			KubeMode:     h.kubeMode,
			TotalWorkers: counts.TotalWorkers,
			TotalTeams:   counts.TotalTeams,
			TotalHumans:  counts.TotalHumans,
		})
		return
	}
	ctx := r.Context()

	var workers v1beta1.WorkerList
	if err := h.k8s.List(ctx, &workers, client.InNamespace(h.namespace)); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to list workers: "+err.Error())
		return
	}

	var teams v1beta1.TeamList
	if err := h.k8s.List(ctx, &teams, client.InNamespace(h.namespace)); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to list teams: "+err.Error())
		return
	}

	var humans v1beta1.HumanList
	if err := h.k8s.List(ctx, &humans, client.InNamespace(h.namespace)); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to list humans: "+err.Error())
		return
	}

	httputil.WriteJSON(w, http.StatusOK, ClusterStatusResponse{
		KubeMode:     h.kubeMode,
		TotalWorkers: len(workers.Items),
		TotalTeams:   len(teams.Items),
		TotalHumans:  len(humans.Items),
	})
}

type serviceCountsResponse struct {
	TotalWorkers int `json:"totalWorkers"`
	TotalTeams   int `json:"totalTeams"`
	TotalHumans  int `json:"totalHumans"`
}

// fetchServiceCounts reads GET /internal/v1/status/counts behind the
// shared internal bearer + replay timestamp + request id, matching the
// other controller -> service internal calls.
func (h *StatusHandler) fetchServiceCounts(ctx context.Context) (*serviceCountsResponse, error) {
	var b [8]byte
	_, _ = rand.Read(b[:])
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.serviceURL+"/internal/v1/status/counts", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+h.internalToken)
	req.Header.Set("X-AT-Timestamp", time.Now().UTC().Format(time.RFC3339))
	req.Header.Set("X-AT-Request-Id", fmt.Sprintf("status-counts-%d-%s", h.countsSeq.Add(1), hex.EncodeToString(b[:])))
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		detail := strings.TrimSpace(string(raw))
		if len(detail) > 256 {
			detail = detail[:256]
		}
		return nil, fmt.Errorf("service status/counts: HTTP %d: %s", resp.StatusCode, detail)
	}
	var counts serviceCountsResponse
	if err := json.Unmarshal(raw, &counts); err != nil {
		return nil, fmt.Errorf("decode service status/counts: %w", err)
	}
	return &counts, nil
}

type VersionResponse struct {
	Controller string `json:"controller"`
	KubeMode   string `json:"kubeMode"`
}

func (h *StatusHandler) Version(w http.ResponseWriter, _ *http.Request) {
	v := h.version
	if v == "" {
		// Handlers built without an explicit version (e.g. test rig
		// ServerDeps) fall back to the historical value.
		v = "dev"
	}
	httputil.WriteJSON(w, http.StatusOK, VersionResponse{
		Controller: v,
		KubeMode:   h.kubeMode,
	})
}
